package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/akz142857/Halro/internal/compatibility"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/modelcatalog"
	"github.com/akz142857/Halro/internal/provider"
	bedrockprovider "github.com/akz142857/Halro/internal/provider/bedrock"
	"github.com/akz142857/Halro/internal/safetransport"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/vault"
)

// providerEndpointPolicy is the one place the provider-endpoint rules are
// derived from configuration.
//
// It exists because they used to be spelled out at each call site, and one of
// the two calls every site makes — ValidateURL and then AudienceWithPolicy —
// was given a policy while the other silently got the strictest one. The
// configured opt-in was therefore cancelled everywhere it was read. Deriving
// both from the same value makes that failure shape unavailable.
//
// AllowedHosts is left to the caller: it is per-provider, not global.
func providerEndpointPolicy(cfg config.Config) safetransport.Policy {
	return safetransport.Policy{
		RequireHTTPS: true,
		AllowPrivate: cfg.Security.AllowPrivateProviderEndpoints,
	}
}

func (r *Runtime) reloadProviderRegistry(ctx context.Context) error {
	finalize, err := r.prepareProviderRegistryActivation(ctx, r.effectiveModelCatalog(), r.modelCatalogUnavailable())
	if err != nil {
		return err
	}
	finalize(true)
	return nil
}

// activationTimeout bounds the work that carries a durable Admin mutation into
// the running snapshots. It is there to stop a wedged store read from holding an
// Admin request open indefinitely — not to let the client's patience decide
// whether a revocation takes effect.
const activationTimeout = 30 * time.Second

// activationContext returns the context that carries an already-committed
// mutation into the live snapshots.
//
// Deliberately not the Admin request's. Activation only begins once the write is
// durable, so a client that disconnects — or a proxy that gives up, or a request
// deadline that expires — used to abort the rebuild and leave the persisted
// state and the serving state disagreeing, with the data plane on the stale
// side: a revoked Gateway Key still authenticating, a deleted Route still
// routing, until some later mutation happened to succeed or the process
// restarted. Because the store refuses reads on a canceled context, cancelling
// at any point after the commit was enough; it was not a narrow race.
//
// Still bounded, and it dies with the runtime rather than outliving it.
func (r *Runtime) activationContext() (context.Context, context.CancelFunc) {
	parent := r.backgroundCtx
	if parent == nil {
		// Open assigns backgroundCtx late; a mutation cannot arrive before then,
		// but activation must not depend on that ordering to be uncancellable.
		parent = context.Background()
	}
	return context.WithTimeout(parent, activationTimeout)
}

// activateTopology rebuilds the routing registry after a durable Provider,
// Deployment, Route, Credential or price mutation. It takes no context on
// purpose: the only context that belongs here is one the Admin client cannot
// cancel, so the call sites are not offered the choice.
func (r *Runtime) activateTopology() error {
	ctx, cancel := r.activationContext()
	defer cancel()
	if err := r.reloadProviderRegistry(ctx); err != nil {
		r.logger.Error("routing registry activation failed after a durable mutation", "error", err)
		r.activation.markStale(activationDomainTopology, "routing registry: "+err.Error(), time.Now().UTC())
		return err
	}
	r.activation.markCurrent(activationDomainTopology)
	return nil
}

// activateTopologyAfterCommit carries an already-committed topology mutation
// into the live registry.
//
// The error is deliberately not returned as a failed Admin request. Under the commit
// protocol the store commit is the commit point, so a failed activation means
// the mutation happened and is not yet in force — reporting it as a failed
// request would describe a change that did take effect as one that did not.
// The runtime is marked stale instead, which refuses data-plane traffic until
// the snapshots catch up, and the recovery loop retries. The boolean lets a
// response describe that committed-but-pending state without changing the
// mutation's HTTP success semantics.
func (r *Runtime) activateTopologyAfterCommit() bool {
	return r.activateTopology() == nil
}

// A failed replication wait leaves the local commit in force. Activate it
// with the runtime's context so a canceled request cannot leave stale routes.
func (r *Runtime) activateTopologyAfterWrite(err error) bool {
	var unconfirmed *boltstore.MetadataConfirmationError
	if err != nil && !errors.As(err, &unconfirmed) {
		return false
	}
	r.activateTopologyAfterCommit()
	return true
}

// prepareModelCatalogActivation serializes a signed-catalog commit with every
// Provider, Deployment, and Route mutation. The lock is acquired before the
// candidate registry reads the store and is held until the Manager commits or
// aborts it, so a stale candidate cannot resurrect topology an Admin mutation
// already removed.
func (r *Runtime) prepareModelCatalogActivation(candidate *modelcatalog.Catalog) (func(bool), error) {
	r.adminTopologyMu.Lock()
	finalize, err := r.prepareProviderRegistryActivation(r.backgroundCtx, candidate, false)
	if err != nil {
		r.adminTopologyMu.Unlock()
		return nil, err
	}
	var once sync.Once
	return func(activate bool) {
		once.Do(func() {
			defer r.adminTopologyMu.Unlock()
			finalize(activate)
		})
	}, nil
}

// reconcileProviderRegistryWithCatalogState applies a degraded/unavailable
// catalog transition under the same topology coordinator as successful signed
// activation. It is called after the Manager has moved its resolution-effective
// catalog to the bundled fallback.
func (r *Runtime) reconcileProviderRegistryWithCatalogState(ctx context.Context) error {
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	return r.reloadProviderRegistry(ctx)
}

// reasonsUnasked asks the catalogue whether this target returns reasoning on a
// request that never asked for it.
//
// Read here rather than taken from the deployment's stored capability snapshot,
// because it is neither a capability nor an operator declaration: it is what the
// upstream does, the snapshot exists to pin what an operator agreed to, and a
// fact that can only remove a route should not wait for every deployment to be
// re-saved before it applies.
//
// A model the catalogue does not cover answers false. That is the only workable
// direction — routing away everything unknown would refuse every
// operator-declared deployment — and it is why the guard that pairs this with
// what each endpoint can render is a build-time one over the catalogue rather
// than a runtime assertion.
func reasonsUnasked(catalog *modelcatalog.Catalog, instance domain.ProviderInstance, deployment domain.Deployment) bool {
	if instance.Type == domain.ProviderVolcengine {
		model := deployment.ProviderModel
		if deployment.ModelCapabilitySnapshot.CanonicalModelRef != "" {
			model = deployment.ModelCapabilitySnapshot.CanonicalModelRef
		}
		return compatibility.VolcengineReasonsUnasked(model)
	}
	if catalog == nil {
		return false
	}
	entry, _ := catalog.Lookup(modelcatalog.Key{
		ProviderType: instance.Type,
		Profile:      deployment.ProfileID,
		TargetKind:   deployment.TargetKind,
		Model:        deployment.ProviderModel,
		Region:       deployment.Region,
	})
	return entry.ReasonsUnasked
}

func (r *Runtime) prepareProviderRegistryActivation(ctx context.Context, catalog *modelcatalog.Catalog, unavailable bool) (func(bool), error) {
	nextEgress, err := newProviderEgressRegistry(ctx, r.store, r.vault)
	if err != nil {
		return nil, err
	}
	next, report, err := loadProviderRegistryWithCatalogAndEgress(ctx, r.config, r.store, r.vault, catalog, unavailable, nextEgress)
	if err != nil {
		nextEgress.Close()
		return nil, err
	}
	return func(activate bool) {
		if !activate {
			next.Close()
			nextEgress.Close()
			return
		}
		logCapabilityWithholdings(r.logger, report)
		r.auditCapabilityWithholdings(ctx, report)
		r.publishRouteWithholdings(report)
		retired := r.providers.Replace(next)
		// Before the new topology serves anything: a credential the operator has
		// replaced is not suspended any more, and saying so here is what makes
		// that the whole of the fix. Left to the request path, the clear would
		// wait for traffic the suspension itself discouraged.
		if r.routes != nil {
			r.routes.ForgetOutdatedCredentials(report.CredentialRevisions)
		}
		retiredEgress := r.providerEgress.Replace(nextEgress)
		if retiredEgress == nil || retiredEgress.runtimeID != nextEgress.runtimeID {
			if auditErr := r.auditProviderEgressRegistry(nextEgress); auditErr != nil {
				r.logger.Error("Provider egress registry activation audit failed", "error", auditErr)
			}
		}
		if len(retired) == 0 {
			retiredEgress.Close()
			return
		}
		grace := max(
			r.config.Gateway.RouteTotalTimeout.Value(),
			r.config.Gateway.StreamMaxDuration.Value(),
			r.config.Admin.ModelCapabilityDetection.TotalTimeout.Value(),
		) + time.Second
		r.backgroundWait.Add(1)
		go func() {
			defer r.backgroundWait.Done()
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.backgroundCtx.Done():
			}
			for _, adapter := range retired {
				adapter.Close()
			}
			retiredEgress.Close()
		}()
	}, nil
}

// capabilityWithholding records a route kept out of the routing candidates
// because its deployment's capability snapshot no longer describes something
// this build and the catalog still support.
//
// It is returned rather than logged in place so the caller decides what to do
// with it — start-up logs it, a hot reload logs and audits it — and so a test
// can assert the load succeeded *and* withheld the right route.
type capabilityWithholding struct {
	RouteID           string
	DeploymentID      string
	State             domain.CapabilityReviewState
	Reason            string
	NoLongerSupported []string
}

// Why a route could not become a Target. Distinct from a capability
// withholding: drift is an expected state an operator resolves by reviewing the
// deployment's claim, while these mean the records the route points at cannot
// produce a Target at all.
const (
	withheldDeploymentUnavailable = "deployment_unavailable"
	withheldBindingUnavailable    = "binding_unavailable"
	withheldProviderModelRejected = "provider_model_rejected"
	withheldPriceUnreadable       = "price_unreadable"
	withheldTargetRejected        = "target_rejected"
	withheldRegionMismatched      = "region_mismatched"
	withheldCapabilitiesInvalid   = "capabilities_invalid"
)

// Why a Provider, or one of its bindings, was left out of the load. Scoped wider
// than a route withholding: nothing on this provider or binding can serve.
//
// These are the failures an operator or an upgrade causes — a tightened endpoint
// policy, a profile this build narrowed, an adapter that will not construct.
// Integrity and vault-trust failures are not here: a credential that disagrees
// with its own audience, or will not decrypt under it, still refuses the whole
// load, because that is corrupt security state rather than a configuration the
// operator can be told about and left running.
const (
	excludedEndpointRejected           = "endpoint_rejected"
	excludedBindingProfileIncompatible = "binding_profile_incompatible"
	// Distinct from incompatible on purpose: nothing is wrong with this binding,
	// the operator has the product switched off. Saying "incompatible" would send
	// them to inspect a connection that is exactly as they left it.
	excludedBindingSubscriptionDisabled = "binding_subscription_disabled"
	excludedAdapterUnavailable          = "adapter_unavailable"
	excludedCapabilityCeilingExceeded   = "capability_ceiling_exceeded"
	excludedUsagePolicyRequired         = "usage_policy_acknowledgement_required"
	excludedUsagePolicyRevisionChanged  = "usage_policy_revision_mismatch"
	excludedEgressProxyUnavailable      = "egress_proxy_unavailable"
	// Not a load-time reason: what a probe reports when no adapter exists and
	// the active load's exclusions do not account for it — a registry replaced
	// between the lookup and the read, or a binding this build never loaded.
	excludedBindingAdapterMissing = "binding_adapter_missing"
	// Also not a load-time reason: the binding loaded, and the connection test
	// has no model to probe with because nothing is deployed on it yet.
	probeRequiresDeployment = "probe_requires_deployment"
)

// referenceWithholding records a route kept out of the routing candidates
// because what it references cannot produce a Target: the Deployment is gone or
// switched off, the Provider Binding produced no adapter, or the upstream model
// is not one its profile accepts.
//
// These used to fail the entire load. That made one dangling reference strictly
// worse than a whole provider being switched off: disabling a Provider or
// Deployment merely drops its routes, while a route left pointing at a disabled
// *Binding* refused to build any registry at all — so the process could not
// start, and no unrelated route could be edited. Withholding follows what drift
// already does, and for the same reason: one broken record must not take down
// every working one, and must never make the binary unable to open a data
// directory it has already written.
//
// The route is fail-closed either way. What changes is the blast radius.
type referenceWithholding struct {
	RouteID      string
	DeploymentID string
	ProviderID   string
	BindingID    string
	Reason       string
}

// providerExclusion records a Provider — or one binding of one — that could not
// be loaded. BindingID is empty when the problem is provider-wide.
//
// Like a reference withholding, these used to fail the entire load, with the
// same consequence: a state the operator could not edit their way out of and a
// binary that would not open a directory it wrote. The reachable one is
// endpoint_rejected, because an endpoint that was legal when the provider was
// created stops being legal the moment allow_private_provider_endpoints is
// tightened — and tightening a security setting must not be what prevents
// start-up. Excluding the provider keeps every other provider serving and keeps
// this one fail-closed.
type providerExclusion struct {
	ProviderID string
	BindingID  string
	// Reason is a class, never the underlying error: endpoint and credential
	// failures carry hostnames and key material, and this record is durable.
	Reason string
}

// loadReport carries what a registry load excluded and why. The kinds stay
// separate because they mean different things to an operator and are audited
// differently: drift is reviewed, a dangling reference is repaired, and an
// excluded provider is usually a credential or a policy the operator changed.
type loadReport struct {
	Drifted  []capabilityWithholding
	Dangling []referenceWithholding
	Excluded []providerExclusion
	// CredentialRevisions is every credential the new topology can reach, and
	// which revision it is on. The admission gate reads it to drop suspensions
	// an operator has already answered by replacing the secret.
	CredentialRevisions map[string]uint64
}

// logCapabilityWithholdings names the routes that are up but not routing. IDs
// only: a capability set is configuration, not a secret, but there is nothing
// here that needs more than the identifier an operator would look up.
func logCapabilityWithholdings(logger *slog.Logger, report loadReport) {
	if logger == nil {
		return
	}
	for _, item := range report.Drifted {
		logger.Warn("route withheld from routing candidates",
			"route", item.RouteID, "deployment", item.DeploymentID,
			"capability_review_state", string(item.State))
	}
	// Louder than drift: drift is a state the design expects a binary upgrade to
	// produce, while a dangling reference means the stored topology disagrees
	// with itself and an operator has to repair it.
	for _, item := range report.Dangling {
		logger.Error("route withheld: reference cannot produce a routing target",
			"route", item.RouteID, "deployment", item.DeploymentID,
			"provider", item.ProviderID, "binding", item.BindingID,
			"reason", item.Reason)
	}
	for _, item := range report.Excluded {
		logger.Error("provider excluded from routing candidates",
			"provider", item.ProviderID, "binding", item.BindingID,
			"reason", item.Reason)
	}
}

// Why the Admin API says a route is not routing. The two kinds stay apart for
// the same reason the load report keeps them apart: drift is reviewed on the
// deployment, a dangling reference is repaired on the topology.
const (
	routeWithheldReference       = "reference"
	routeWithheldCapabilityDrift = "capability_drift"
)

// routeWithholding is what the routes list says about a route that is Enabled
// in the store and absent from the live registry. Without it the console showed
// such a route as Enabled — the one state it is not: it is up, it is not
// serving, and nothing in the console said so.
//
// Reason classes only, never the underlying error. These come from the load
// report, which is already restricted to classes for the same reason: the
// errors behind them carry hostnames and credential material.
type routeWithholding struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// routeWithholdingState holds what the live registry refused, keyed by route ID.
// The lock and the map travel together in one field so the Runtime gains one
// entry rather than two.
//
// The map is replaced wholesale on every activation and never mutated after it
// is published, so a reader may keep the reference it was handed.
type routeWithholdingState struct {
	mu    sync.RWMutex
	items map[string]routeWithholding
}

// publishRouteWithholdings records what the registry that is now live withheld.
// It is called where the withholdings are logged and audited, so the three
// views cannot disagree about which registry they describe.
func (r *Runtime) publishRouteWithholdings(report loadReport) {
	items := make(map[string]routeWithholding, len(report.Drifted)+len(report.Dangling))
	for _, item := range report.Drifted {
		reason := item.Reason
		if reason == "" {
			// A drift with no narrower reason is still a review state, and the
			// state is what the operator acts on.
			reason = string(item.State)
		}
		items[item.RouteID] = routeWithholding{Kind: routeWithheldCapabilityDrift, Reason: reason}
	}
	// After drift: a route can only be withheld once per load, but if both ever
	// named it, the reference failure is the one that has to be repaired first.
	for _, item := range report.Dangling {
		items[item.RouteID] = routeWithholding{Kind: routeWithheldReference, Reason: item.Reason}
	}
	r.routeWithheld.mu.Lock()
	defer r.routeWithheld.mu.Unlock()
	r.routeWithheld.items = items
}

// routeWithholdings returns the withholdings of the live registry. Describing
// the last activated registry rather than the store is the point: the store
// says the route is enabled, and this says whether that enablement reached
// routing.
func (r *Runtime) routeWithholdings() map[string]routeWithholding {
	r.routeWithheld.mu.RLock()
	defer r.routeWithheld.mu.RUnlock()
	return r.routeWithheld.items
}

func loadProviderRegistry(
	ctx context.Context,
	cfg config.Config,
	store *boltstore.Store,
	secretVault *vault.Vault,
) (*provider.Registry, loadReport, error) {
	return loadProviderRegistryWithCatalog(ctx, cfg, store, secretVault, modelcatalog.Builtin(), false)
}

func loadProviderRegistryWithCatalog(
	ctx context.Context,
	cfg config.Config,
	store *boltstore.Store,
	secretVault *vault.Vault,
	catalog *modelcatalog.Catalog,
	catalogUnavailable bool,
) (*provider.Registry, loadReport, error) {
	return loadProviderRegistryWithCatalogAndEgress(ctx, cfg, store, secretVault, catalog, catalogUnavailable, nil)
}

func loadProviderRegistryWithCatalogAndEgress(
	ctx context.Context,
	cfg config.Config,
	store *boltstore.Store,
	secretVault *vault.Vault,
	catalog *modelcatalog.Catalog,
	catalogUnavailable bool,
	egress *providerEgressRegistry,
) (*provider.Registry, loadReport, error) {
	var report loadReport
	instances, err := store.ListProviders(ctx)
	if err != nil {
		return nil, report, fmt.Errorf("list providers: %w", err)
	}
	routes, err := store.ListRoutes(ctx)
	if err != nil {
		return nil, report, fmt.Errorf("list routes: %w", err)
	}
	deployments, err := store.ListDeployments(ctx)
	if err != nil {
		return nil, report, fmt.Errorf("list deployments: %w", err)
	}
	deploymentByID := make(map[string]domain.Deployment, len(deployments))
	for _, deployment := range deployments {
		deploymentByID[deployment.ID] = deployment
	}
	instanceByID := make(map[string]domain.ProviderInstance, len(instances))
	for _, instance := range instances {
		instanceByID[instance.ID] = instance
	}
	registry := provider.NewRegistry()
	pricingSelectedAt := time.Now().UTC()
	adapters := make(map[string]provider.Adapter)
	providerBindingIDs := make(map[string][]string)
	providerLimits := make(map[string]int64)
	// The revision each provider's credential carried when this registry was
	// built. Read in the instance loop below, where the record is already loaded,
	// and stamped onto every target the provider serves.
	credentialRevisions := make(map[string]uint64)
	// The same figures keyed by credential rather than by provider, for the gate:
	// a suspension is recorded against a credential, and this is what tells it
	// which ones the operator has moved past.
	revisionsByCredential := make(map[string]uint64)
	// Integrity and vault-trust failures still refuse the load, and the adapters
	// built so far are closed rather than leaked. This is the narrow answer to
	// "should any load failure stop the process": yes — the ones that say the
	// stored state has been tampered with or that the vault cannot be trusted.
	// Everything else excludes what it affects and keeps serving the rest.
	refuse := func(err error) (*provider.Registry, loadReport, error) {
		for _, adapter := range adapters {
			adapter.Close()
		}
		return nil, loadReport{}, err
	}
	// Both recorders write the same fact twice on purpose: once into the report,
	// which is logged and audited, and once onto the registry being built, where
	// a probe that finds no adapter can read it back. The registry copy is what
	// lets the console name the cause in the row rather than in a log file.
	excludeProvider := func(instance domain.ProviderInstance, reason string) {
		report.Excluded = append(report.Excluded, providerExclusion{ProviderID: instance.ID, Reason: reason})
		registry.RecordUnavailable(instance.ID, "", reason)
	}
	excludeBinding := func(instance domain.ProviderInstance, bindingID, reason string) {
		report.Excluded = append(report.Excluded, providerExclusion{
			ProviderID: instance.ID, BindingID: bindingID, Reason: reason,
		})
		registry.RecordUnavailable(instance.ID, bindingID, reason)
	}
	for _, instance := range instances {
		if !instance.Enabled || instance.DeletedAt != nil {
			continue
		}
		if _, available := egress.connector(instance.EgressProxyID); !available {
			excludeProvider(instance, excludedEgressProxyUnavailable)
			continue
		}
		credential, err := store.GetCredential(ctx, instance.CredentialID)
		if err != nil {
			return refuse(fmt.Errorf("provider %q credential: %w", instance.ID, err))
		}
		if credential.Type != instance.Type {
			return refuse(fmt.Errorf("provider %q credential type mismatch", instance.ID))
		}
		policy := providerEndpointPolicy(cfg)
		policy.AllowedHosts = instance.AllowedHosts
		endpoint, err := safetransport.ValidateURL(instance.BaseURL, policy)
		if err != nil {
			// The reachable one: an endpoint legal when the provider was created
			// can become illegal when the operator tightens
			// allow_private_provider_endpoints. Tightening a security setting must
			// not be what stops the process from starting.
			excludeProvider(instance, excludedEndpointRejected)
			continue
		}
		audience, err := safetransport.AudienceWithPolicy(instance.BaseURL, string(instance.Type), policy)
		if err != nil {
			excludeProvider(instance, excludedEndpointRejected)
			continue
		}
		if credential.Audience != audience {
			return refuse(fmt.Errorf("provider %q credential audience mismatch", instance.ID))
		}
		providerLimits[instance.ID] = instance.MaxConcurrency
		credentialRevisions[instance.ID] = credential.Revision
		revisionsByCredential[credential.ID] = credential.Revision
		for _, binding := range instance.EffectiveProfileBindings() {
			if !binding.Enabled {
				continue
			}
			if reason := usagePolicyExclusionReason(binding.ProfileID, credentialOrigin(credential.Audience, credential.Type), credential.UsagePolicyAcknowledgement); reason != "" {
				excludeBinding(instance, binding.ID, reason)
				continue
			}
			if reason := usagePolicyExclusionReason(binding.ProfileID, instance.BaseURL, instance.UsagePolicyAcknowledgement); reason != "" {
				excludeBinding(instance, binding.ID, reason)
				continue
			}
			if domain.IsWithheldProfile(binding.ProfileID) {
				excludeBinding(instance, binding.ID, excludedBindingProfileIncompatible)
				continue
			}
			// A load, not a write: the record still loads and stays deletable,
			// and only its ability to serve is withdrawn.
			if !offeredProfile(cfg.ProviderSubscriptions, binding.ProfileID) {
				excludeBinding(instance, binding.ID, excludedBindingSubscriptionDisabled)
				continue
			}
			manifest, ok := provider.BuiltinProfile(binding.ProfileID)
			if !ok || manifest.ProviderType != instance.Type || manifest.AccessSurface != binding.AccessSurface || manifest.CredentialScheme != binding.CredentialScheme {
				excludeBinding(instance, binding.ID, excludedBindingProfileIncompatible)
				continue
			}
			// A stored binding that claims more than its profile allows is
			// withheld here rather than clamped. Clamping would keep serving a
			// record whose declared capabilities and actual behaviour disagree,
			// and the disagreement is exactly what capability evidence is
			// supposed to make impossible. Withholding is also why this is not
			// fatal: the write paths reject the state, so reaching it means a
			// record predating the check, and one such record must not stop the
			// process from loading every other provider.
			if !domain.ProviderCapabilitiesSubset(binding.Capabilities, domain.MaxProviderCapabilitiesForProfile(instance.Type, binding.ProfileID)) {
				excludeBinding(instance, binding.ID, excludedCapabilityCeilingExceeded)
				continue
			}
			if credential.AccessSurface != binding.AccessSurface || credential.Scheme != binding.CredentialScheme {
				return refuse(fmt.Errorf("provider %q binding %q credential profile mismatch", instance.ID, binding.ID))
			}
			plaintext, decryptErr := secretVault.DecryptCredential(credential.ID, string(credential.Type), credential.Audience, credential.Ciphertext)
			if decryptErr != nil {
				// Fatal on purpose. A credential that will not decrypt under its own
				// audience means either the master key or the record is wrong, and
				// neither is a state to keep serving other providers through.
				return refuse(fmt.Errorf("provider %q binding %q decrypt credential: %w", instance.ID, binding.ID, decryptErr))
			}
			adapter, adapterErr := newProviderBindingAdapterWithEgress(cfg, instance, binding, endpoint, policy, egress, plaintext)
			clear(plaintext)
			if adapterErr != nil {
				excludeBinding(instance, binding.ID, excludedAdapterUnavailable)
				continue
			}
			profiled, bridgeErr := provider.NewLegacyAdapterBridge(adapter, manifest, binding.CapabilityEvidence)
			if bridgeErr != nil {
				adapter.Close()
				excludeBinding(instance, binding.ID, excludedAdapterUnavailable)
				continue
			}
			adapters[binding.ID] = profiled
			providerBindingIDs[instance.ID] = append(providerBindingIDs[instance.ID], binding.ID)
			if err := registry.RegisterBindingAdapter(instance.ID, binding.ID, profiled); err != nil {
				profiled.Close()
				delete(adapters, binding.ID)
				excludeBinding(instance, binding.ID, excludedAdapterUnavailable)
				continue
			}
		}
	}
	for _, route := range routes {
		if !route.Enabled || route.DeletedAt != nil {
			continue
		}
		var rates domain.PriceTier
		deploymentID := route.DeploymentID
		bindingID := ""
		deploymentLimit := int64(0)
		var capabilities provider.Capabilities
		var providerID, providerModel string
		{
			deployment, exists := deploymentByID[deploymentID]
			if exists && !deployment.Capabilities.AnyOperation() {
				// Every supported write path refuses a deployment with no
				// operation capability, so a record like this was written around
				// the store. deploymentCapabilities would read the empty set as
				// "unspecified" and adopt the adapter's full set — the fail-open
				// direction — so the route is withheld instead, the same answer
				// the ceiling check gives a binding that claims too much.
				report.Dangling = append(report.Dangling, referenceWithholding{
					RouteID: route.ID, DeploymentID: deploymentID,
					ProviderID: deployment.ProviderID, BindingID: deployment.BindingID,
					Reason: withheldCapabilitiesInvalid,
				})
				continue
			}
			if !exists || !deployment.Enabled || deployment.DeletedAt != nil {
				// Withheld rather than fatal. The Admin API refuses to disable or
				// delete a deployment that an enabled route still names, so this
				// is a state normal operation cannot reach — but "cannot reach"
				// is not "impossible", and the cost of being wrong here was a
				// data directory the binary refuses to open.
				report.Dangling = append(report.Dangling, referenceWithholding{
					RouteID: route.ID, DeploymentID: deploymentID,
					ProviderID: deployment.ProviderID, BindingID: deployment.BindingID,
					Reason: withheldDeploymentUnavailable,
				})
				continue
			}
			// Drift is resolved here rather than on the request path, so a
			// profile this build narrowed is a state an operator can see instead
			// of production traffic failing one request at a time.
			//
			// The drifted deployment is withheld from the candidates; it does not
			// stop the load. Refusing to build the registry would turn one stale
			// snapshot into a process that cannot start, taking down every other
			// route with it — the opposite of what fail-closed is meant to buy.
			// reviewForDeployment rather than an inline lookup, so this path and
			// the Admin/doctor one read a missing provider the same way. They
			// used to disagree: this skipped the check and admitted, that
			// answered drifted.
			//
			// No reachable state distinguishes them today — ListProviders
			// returns tombstones too, so instanceByID holds every provider
			// record that exists, and a deployment can only miss one by
			// referencing an ID with no record at all, which the store refuses.
			// It is shared rather than duplicated because the alternative is two
			// spellings of one rule, which is what a later change gets wrong.
			// The Admin API refuses a Mantle deployment whose region disagrees
			// with its provider endpoint, but a restore replaces the whole data
			// directory rather than replaying that path, and an operator can
			// move a provider's endpoint under a deployment that already
			// exists. Answered here for the same reason the capability ceiling
			// is: withhold the one route, keep loading the rest. A Bedrock
			// project is region-scoped, so this deployment's catalog key and
			// capability evidence describe a region no request can reach.
			if instance, known := instanceByID[deployment.ProviderID]; known &&
				instance.AccessSurface == domain.SurfaceBedrockMantle &&
				deployment.Region != "" && deployment.Region != providerRegion(instance) {
				report.Dangling = append(report.Dangling, referenceWithholding{
					RouteID: route.ID, DeploymentID: deployment.ID,
					ProviderID: deployment.ProviderID, BindingID: deployment.BindingID,
					Reason: withheldRegionMismatched,
				})
				continue
			}
			review := reviewForDeploymentWithCatalogState(instanceByID, deployment, catalog, catalogUnavailable)
			if !capabilityReviewAdmitsTraffic(review.State) {
				report.Drifted = append(report.Drifted, capabilityWithholding{
					RouteID: route.ID, DeploymentID: deployment.ID, State: review.State,
					Reason: review.Reason, NoLongerSupported: slices.Clone(review.NoLongerSupported),
				})
				continue
			}
			providerID = deployment.ProviderID
			bindingID = deployment.BindingID
			if bindingID == "" {
				bindingID = matchingBindingID(instanceByID[providerID], deployment.ProfileID)
			}
			providerModel = deployment.ProviderModel
			price, priceErr := store.SelectDeploymentPriceVersion(ctx, deployment.ID, pricingSelectedAt)
			if priceErr != nil && !errors.Is(priceErr, domain.ErrPriceUnavailable) {
				// A price that cannot be read is this deployment's problem, not the
				// registry's. ErrPriceUnavailable is the ordinary "no current price"
				// case and is tolerated with a zero projection; anything else is a
				// store-level failure for this one record.
				report.Dangling = append(report.Dangling, referenceWithholding{
					RouteID: route.ID, DeploymentID: deployment.ID,
					ProviderID: deployment.ProviderID, BindingID: deployment.BindingID,
					Reason: withheldPriceUnreadable,
				})
				continue
			}
			if priceErr == nil {
				rates = price.BaseTier()
			}
			deploymentLimit = deployment.MaxConcurrency
			capabilities = deploymentCapabilities(deployment, adapters[bindingID])
		}
		adapter := adapters[bindingID]
		if adapter == nil {
			// This is the reachable one, and the reason this whole path stopped
			// being fatal. A Profile Binding can be switched off or dropped from
			// a Provider's binding list while a deployment and route still name
			// it; before, that made the registry unbuildable, so the mutation
			// persisted, activation failed, every later topology edit failed, and
			// the process could not restart.
			report.Dangling = append(report.Dangling, referenceWithholding{
				RouteID: route.ID, DeploymentID: deploymentID,
				ProviderID: providerID, BindingID: bindingID,
				Reason: withheldBindingUnavailable,
			})
			continue
		}
		if profiled, ok := adapter.(provider.ProfiledAdapter); ok {
			if err := bedrockprovider.ValidateProfileModel(profiled.Profile().ID, providerModel); err != nil {
				report.Dangling = append(report.Dangling, referenceWithholding{
					RouteID: route.ID, DeploymentID: deploymentID,
					ProviderID: providerID, BindingID: bindingID,
					Reason: withheldProviderModelRejected,
				})
				continue
			}
		}
		accountRegion, _ := domain.RegionForEndpoint(
			deploymentByID[deploymentID].AccessSurface,
			instanceByID[providerID].BaseURL,
		)
		if err := registry.Register(provider.Target{
			ID:                             route.ID,
			DeploymentID:                   deploymentID,
			ProviderID:                     providerID,
			BindingID:                      bindingID,
			PublicModel:                    route.PublicModel,
			ProviderModel:                  providerModel,
			CanonicalModelRef:              deploymentByID[deploymentID].ModelCapabilitySnapshot.CanonicalModelRef,
			AccessSurface:                  deploymentByID[deploymentID].AccessSurface,
			ProfileID:                      deploymentByID[deploymentID].ProfileID,
			AccountRegionID:                accountRegion,
			CredentialID:                   instanceByID[providerID].CredentialID,
			CredentialRevision:             credentialRevisions[providerID],
			Region:                         deploymentByID[deploymentID].Region,
			Adapter:                        adapter,
			InputMicrosPerMillion:          rates.InputMicrosPerMillion,
			CachedInputMicrosPerMillion:    rates.CachedInputMicrosPerMillion,
			CacheWriteMicrosPerMillion:     rates.CacheWriteMicrosPerMillion,
			CacheWriteLongMicrosPerMillion: rates.CacheWriteLongMicrosPerMillion,
			CacheWriteRateEvidence:         rates.CacheWriteRateEvidence,
			OutputMicrosPerMillion:         rates.OutputMicrosPerMillion,
			FixedRequestMicrosUSD:          rates.FixedRequestMicrosUSD,
			Priority:                       route.Priority,
			Strategy:                       route.Strategy,
			Capabilities:                   capabilities,
			CapabilityEvidence:             deploymentByID[deploymentID].CapabilityEvidence.Clone(),
			ReasonsUnasked:                 reasonsUnasked(catalog, instanceByID[providerID], deploymentByID[deploymentID]),
			AllowedAnthropicBetas:          append([]string(nil), instanceByID[providerID].AllowedAnthropicBetas...),
			MaxConcurrency:                 providerLimits[providerID],
			DeploymentConcurrency:          deploymentLimit,
		}); err != nil {
			report.Dangling = append(report.Dangling, referenceWithholding{
				RouteID: route.ID, DeploymentID: deploymentID,
				ProviderID: providerID, BindingID: bindingID,
				Reason: withheldTargetRejected,
			})
			continue
		}
	}
	report.CredentialRevisions = revisionsByCredential
	return registry, report, nil
}

func usagePolicyExclusionReason(profileID domain.ProviderProfileID, endpoint string, acknowledgement *domain.UsagePolicyAcknowledgement) string {
	_, required := domain.UsagePolicyRequirementForProfile(profileID, endpoint)
	if !required {
		return ""
	}
	if acknowledgement == nil {
		return excludedUsagePolicyRequired
	}
	if !acknowledgement.CurrentForProfileAtEndpoint(profileID, endpoint) {
		return excludedUsagePolicyRevisionChanged
	}
	return ""
}

func newProviderBindingAdapter(cfg config.Config, instance domain.ProviderInstance, binding domain.ProviderProfileBinding, endpoint *url.URL, policy safetransport.Policy, plaintext []byte) (provider.Adapter, error) {
	return newProviderBindingAdapterWithEgress(cfg, instance, binding, endpoint, policy, nil, plaintext)
}

func newProviderBindingAdapterWithEgress(cfg config.Config, instance domain.ProviderInstance, binding domain.ProviderProfileBinding, endpoint *url.URL, policy safetransport.Policy, egress *providerEgressRegistry, plaintext []byte) (provider.Adapter, error) {
	client, err := newBindingClientWithEgress(cfg, binding, endpoint, policy, egress, instance.EgressProxyID)
	if err != nil {
		return nil, err
	}
	return newProviderBindingAdapterWithClient(instance, binding, endpoint, plaintext, client)
}

// newBindingClient builds the one transport a Profile Binding may use, and is
// the only place a binding's client is built.
//
// The Bedrock control-plane host is derived here rather than by the caller on
// purpose. A Bedrock Runtime connection reads its model list from the regional
// control plane, which is a different host from the one the operator approved;
// the allowlist comes from the provider record, which holds the runtime host
// alone, so discovery signed a correct request against a host its own client
// would not dial — not a bypass, but fail-closed far enough that model listing
// came back empty forever with nothing to explain why. Deriving it inside the
// constructor means there is no separate step for a future caller to forget.
//
// The added host is derived from the approved one and from nothing else — a
// PrivateLink or agent-runtime endpoint derives none — so this widens the policy
// by exactly the host the adapter's own signer is already pinned to.
func newBindingClient(cfg config.Config, binding domain.ProviderProfileBinding, endpoint *url.URL, policy safetransport.Policy) (*http.Client, error) {
	return newBindingClientWithEgress(cfg, binding, endpoint, policy, nil, "")
}

func newBindingClientWithEgress(cfg config.Config, binding domain.ProviderProfileBinding, endpoint *url.URL, policy safetransport.Policy, egress *providerEgressRegistry, proxyID string) (*http.Client, error) {
	if binding.AccessSurface == domain.SurfaceBedrockRuntime && endpoint != nil {
		if controlPlaneHost, _, ok := bedrockprovider.ControlPlaneHostFor(endpoint.Hostname()); ok &&
			!slices.Contains(policy.AllowedHosts, controlPlaneHost) {
			policy.AllowedHosts = append(slices.Clone(policy.AllowedHosts), controlPlaneHost)
		}
	}
	dialer, available := egress.connector(proxyID)
	if !available {
		return nil, fmt.Errorf("Provider egress proxy %q is unavailable", proxyID)
	}
	return safetransport.NewClient(safetransport.Options{
		Policy: policy, ConnectTimeout: cfg.Gateway.AttemptConnectTimeout.Value(),
		ResponseHeaderTimeout: cfg.Gateway.AttemptResponseHeaderTimeout.Value(),
		Dialer:                dialer,
	})
}

// newProviderBindingAdapterWithClient is the wiring itself, separated from the
// transport it runs on.
//
// The split exists so this mapping — which profile gets which credential
// header, which path, and which Bedrock Project — can be exercised against a
// fake transport. Without it the composition is only reachable through a real
// dialer to a pinned public host, which meant the wiring was the one part of
// the Mantle work no test could see: removing the project from all three
// branches broke nothing.
func newProviderBindingAdapterWithClient(instance domain.ProviderInstance, binding domain.ProviderProfileBinding, endpoint *url.URL, plaintext []byte, client *http.Client) (provider.Adapter, error) {
	return buildProviderAdapter(adapterBuildContext{
		Instance: instance, Binding: binding, Endpoint: endpoint, Plaintext: plaintext, Client: client,
	})
}

// mantleOperationPathPrefix returns the route a Bedrock Mantle profile
// addresses. The empty string is the default /v1 route the adapters already
// join onto the base URL; "openai/v1" is the second route, reachable no other
// way. Measured against a real account on 2026-08-21 — see
// docs/verification/provider-real-matrix.md.
func mantleOperationPathPrefix(profileID domain.ProviderProfileID) string {
	switch profileID {
	case domain.ProfileBedrockMantleOpenAIChat, domain.ProfileBedrockMantleOpenAIResponses:
		return "openai/v1"
	default:
		return ""
	}
}

func matchingBindingID(instance domain.ProviderInstance, profileID domain.ProviderProfileID) string {
	matched := ""
	for _, binding := range instance.EffectiveProfileBindings() {
		if !binding.Enabled || binding.ProfileID != profileID {
			continue
		}
		if matched != "" {
			return ""
		}
		matched = binding.ID
	}
	return matched
}

func adapterForDeployment(registry *provider.Registry, instance domain.ProviderInstance, deployment domain.Deployment) (provider.Adapter, bool) {
	bindingID := deployment.BindingID
	if bindingID == "" {
		bindingID = matchingBindingID(instance, deployment.ProfileID)
	}
	if adapter, ok := registry.AdapterForBinding(instance.ID, bindingID); ok {
		return adapter, true
	}
	// Compatibility for extension registries that still expose exactly one
	// Provider-keyed adapter. AdapterForProvider fails closed when ambiguous.
	return registry.AdapterForProvider(instance.ID)
}

func deploymentCapabilities(deployment domain.Deployment, adapter provider.Adapter) provider.Capabilities {
	available := adapterCapabilitiesFor(adapter)
	declared := deployment.Capabilities
	if !declared.AnyOperation() {
		return available
	}
	return provider.Capabilities{
		Chat:        available.Chat && declared.Chat,
		Streaming:   available.Streaming && declared.Streaming,
		Embeddings:  available.Embeddings && declared.Embeddings,
		Moderations: available.Moderations && declared.Moderations, Images: available.Images && declared.Images, Transcriptions: available.Transcriptions && declared.Transcriptions, Speech: available.Speech && declared.Speech, Files: available.Files && declared.Files, Batches: available.Batches && declared.Batches, Rerank: available.Rerank && declared.Rerank, AsyncGenerate: available.AsyncGenerate && declared.AsyncGenerate,
		Tools:                 available.Tools && declared.Tools,
		Vision:                available.Vision && declared.Vision,
		FetchedImage:          available.FetchedImage && declared.FetchedImage,
		JSONObject:            available.JSONObject && declared.JSONObject,
		StructuredOutputs:     available.StructuredOutputs && declared.StructuredOutputs,
		DeveloperRole:         available.DeveloperRole && declared.DeveloperRole,
		Reasoning:             available.Reasoning && declared.Reasoning,
		StreamUsage:           available.StreamUsage && declared.StreamUsage,
		ProviderExecutedTools: available.ProviderExecutedTools && declared.ProviderExecutedTools,
		// The deployment is the only owner of runtime token guards. Provider and
		// catalogue values are metadata about an upstream that may change before
		// Halro's bundled catalogue does; using their minimum here made a stored
		// zero or larger operator value behave as an unrelated hidden limit.
		MaxContextTokens: declared.MaxContextTokens,
		MaxOutputTokens:  declared.MaxOutputTokens,
	}
}

func adapterCapabilitiesFor(adapter provider.Adapter) provider.Capabilities {
	if reporter, ok := adapter.(provider.CapabilityReporter); ok {
		return reporter.Capabilities()
	}
	// Custom adapters used by embedders and tests predate capability reporting.
	return provider.Capabilities{Chat: true, Streaming: true, Embeddings: true}
}
