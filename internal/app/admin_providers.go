package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/provider"
	bedrockprovider "github.com/akz142857/Halro/internal/provider/bedrock"
	bedrockmantleprovider "github.com/akz142857/Halro/internal/provider/bedrockmantle"
	"github.com/akz142857/Halro/internal/safelog"
	"github.com/akz142857/Halro/internal/safetransport"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/go-chi/chi/v5"
)

type credentialInput struct {
	Name                       string                  `json:"name"`
	Type                       domain.ProviderType     `json:"type"`
	BaseURL                    string                  `json:"base_url"`
	AccessSurface              domain.AccessSurface    `json:"access_surface,omitempty"`
	Scheme                     domain.CredentialScheme `json:"scheme,omitempty"`
	Secret                     *string                 `json:"secret,omitempty"`
	AcknowledgedPolicyRevision string                  `json:"acknowledged_policy_revision,omitempty"`
	// Absolute, like the Gateway Key's own expiry: what the request says is what
	// is stored, and an omitted or null value means the secret has no declared
	// end. A rotation that means to keep an expiry sends it again.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type providerInput struct {
	stepUpMaterial
	Name                  string                   `json:"name"`
	Type                  domain.ProviderType      `json:"type"`
	BaseURL               string                   `json:"base_url"`
	APIVersion            string                   `json:"api_version,omitempty"`
	CredentialID          string                   `json:"credential_id"`
	AccessSurface         domain.AccessSurface     `json:"access_surface,omitempty"`
	ProfileID             domain.ProviderProfileID `json:"profile_id,omitempty"`
	CredentialScheme      domain.CredentialScheme  `json:"credential_scheme,omitempty"`
	BedrockProjectID      string                   `json:"bedrock_project_id,omitempty"`
	EgressProxyID         optionalJSONString       `json:"egress_proxy_id"`
	AllowedAnthropicBetas []string                 `json:"allowed_anthropic_betas,omitempty"`
	// One flat set for the whole connection. Which profile ends up serving each
	// capability is the server's answer (domain.AssignConnectionCapabilities),
	// not the caller's: a connection can span profiles — an OpenAI key serves the
	// chat endpoints and the media ones — and when the caller supplied the split
	// itself, the rule for it lived in the console and nowhere else. There is
	// deliberately no bindings field to send alongside this; decodeAdminJSON
	// refuses unknown fields, so a caller still sending one is told rather than
	// having it silently overridden.
	Capabilities               *domain.ProviderCapabilities `json:"capabilities,omitempty"`
	MaxConcurrency             int64                        `json:"max_concurrency"`
	Enabled                    bool                         `json:"enabled"`
	AcknowledgedPolicyRevision string                       `json:"acknowledged_policy_revision,omitempty"`
}

// optionalJSONString preserves the three JSON states the update contract
// needs: omitted keeps the current path, an explicit string chooses a path,
// and null is rejected instead of being confused with either one.
type optionalJSONString struct {
	Present bool
	Value   string
}

func egressMode(proxyID string) string {
	if proxyID == "" {
		return "direct"
	}
	return "proxy"
}

func mergeAuditMetadata(base, extra map[string]string) map[string]string {
	if len(extra) == 0 {
		return base
	}
	if base == nil {
		base = make(map[string]string, len(extra))
	}
	for key, value := range extra {
		base[key] = value
	}
	return base
}

func (v *optionalJSONString) UnmarshalJSON(raw []byte) error {
	v.Present = true
	if string(raw) == "null" {
		return errors.New("egress_proxy_id cannot be null")
	}
	if err := json.Unmarshal(raw, &v.Value); err != nil {
		return errors.New("egress_proxy_id must be a string")
	}
	return nil
}

type routeInput struct {
	PublicModel string `json:"public_model"`
	// Required. A route names a deployment; provider, model and price all come
	// from it. decodeAdminJSON rejects unknown fields, so a client still
	// sending the old provider_id/provider_model shape gets a 400 rather than a
	// route that silently drops them.
	DeploymentID string `json:"deployment_id"`
	Priority     int    `json:"priority"`
	Strategy     string `json:"strategy"`
	Enabled      bool   `json:"enabled"`
}

func (r *Runtime) createAdminCredential(writer http.ResponseWriter, request *http.Request) {
	var input credentialInput
	if err := decodeAdminJSON(request, &input); err != nil || input.Secret == nil {
		adminBadRequestCode(writer, "invalid_request", "invalid request")
		return
	}
	credentialID, err := id.New("cred")
	if err != nil {
		adminStoreError(writer)
		return
	}
	credential, err := r.credentialFromInput(credentialID, input, nil, time.Now().UTC())
	if err != nil {
		adminCredentialInputError(writer, err)
		return
	}
	profile, _ := domain.ResolveCredentialProfile(credential.Type, credential.AccessSurface, credential.Scheme)
	auditMetadata, policyAcknowledgement, acknowledged := requireUsagePolicyAcknowledgement(
		writer, profile.ProfileID, input.BaseURL, input.AcknowledgedPolicyRevision, false,
	)
	if !acknowledged {
		return
	}
	credential.UsagePolicyAcknowledgement = policyAcknowledgement
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	intent, intentErr := r.newAdminAuditIntentWithMetadata(request, "credential.create", "credential", credential.ID, auditMetadata)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	credential, err = r.store.PutCredential(request.Context(), credential, 0, intent)
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(credential.Revision))
	writeJSON(writer, http.StatusCreated, credentialViewFrom(credential))
}

func (r *Runtime) updateAdminCredential(writer http.ResponseWriter, request *http.Request) {
	expected, ok := requireRevision(writer, request)
	if !ok {
		return
	}
	var input struct {
		credentialInput
		stepUpMaterial
	}
	if err := decodeAdminJSON(request, &input); err != nil {
		adminBadRequestCode(writer, "invalid_request", "invalid request")
		return
	}
	// Replacing credential material is the same trust-boundary change as
	// deleting it and creating a new one, which already asks; see
	// requireStepUpMaterial.
	if !r.requireStepUpMaterial(writer, request, input.stepUpMaterial) {
		return
	}
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	current, err := r.store.GetCredential(request.Context(), chi.URLParam(request, "id"))
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	if internalCredentialType(current.Type) {
		adminNotFound(writer)
		return
	}
	if current.Revision != expected {
		adminPreconditionFailed(writer)
		return
	}
	if input.Type != current.Type ||
		input.AccessSurface != "" && input.AccessSurface != current.AccessSurface ||
		input.Scheme != "" && input.Scheme != current.Scheme {
		adminBadRequestCode(writer, "credential_product_immutable", "credential rotation cannot change provider type, product, region, or credential scheme; create a new credential instead")
		return
	}
	if err := validateCredentialRotationRegion(current, input.BaseURL); err != nil {
		adminBadRequestCode(writer, "credential_region_immutable", err.Error())
		return
	}
	credential, err := r.credentialFromInput(current.ID, input.credentialInput, &current, current.CreatedAt)
	if err != nil {
		adminCredentialInputError(writer, err)
		return
	}
	credential.UsagePolicyAcknowledgement = current.UsagePolicyAcknowledgement
	var auditMetadata map[string]string
	if strings.TrimSpace(input.AcknowledgedPolicyRevision) != "" {
		profile, _ := domain.ResolveCredentialProfile(credential.Type, credential.AccessSurface, credential.Scheme)
		var acknowledged bool
		auditMetadata, credential.UsagePolicyAcknowledgement, acknowledged = requireUsagePolicyAcknowledgement(
			writer, profile.ProfileID, input.BaseURL, input.AcknowledgedPolicyRevision, false,
		)
		if !acknowledged {
			return
		}
	}
	if err := r.validateCredentialReferences(request, credential); err != nil {
		// A generic 409 reads as "someone else edited this, refresh" in the
		// console, which is the one thing that will not help here: the rotation
		// would move the credential away from an endpoint a provider still uses.
		var conflict credentialMatchError
		if errors.As(err, &conflict) {
			writeJSON(writer, http.StatusConflict, codedErrorBody(conflict.code, err.Error(), conflict.fields))
			return
		}
		writeJSON(writer, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	intent, intentErr := r.newAdminAuditIntentWithMetadata(request, "credential.rotate", "credential", credential.ID, auditMetadata)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	credential, err = r.store.PutCredential(request.Context(), credential, expected, intent)
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	r.activateTopologyAfterCommit()
	r.clearAllInvocationTargetCatalogs()
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(credential.Revision))
	writeJSON(writer, http.StatusOK, credentialViewFrom(credential))
}

func (r *Runtime) deleteAdminCredential(writer http.ResponseWriter, request *http.Request) {
	expected, ok := requireRevision(writer, request)
	if !ok {
		return
	}
	// Deleting is not undoable and a stolen session should not be enough to do
	// it. The revision precondition is checked first: it costs a header parse,
	// while the step-up costs an Argon2id verification, and a request that
	// cannot succeed anyway should not buy one.
	if !r.requireDestructiveStepUp(writer, request) {
		return
	}
	credentialID := chi.URLParam(request, "id")
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	credential, credentialErr := r.store.GetCredential(request.Context(), credentialID)
	if credentialErr != nil || internalCredentialType(credential.Type) {
		adminNotFound(writer)
		return
	}
	intent, intentErr := r.newAdminAuditIntent(request, "credential.delete", "credential", credentialID)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	if err := r.store.DeleteCredential(request.Context(), credentialID, expected, intent); err != nil {
		if errors.Is(err, boltstore.ErrCredentialInUse) {
			writeJSON(writer, http.StatusConflict, map[string]string{"error": "credential is still referenced"})
			return
		}
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.WriteHeader(http.StatusNoContent)
}

func (r *Runtime) createAdminProvider(writer http.ResponseWriter, request *http.Request) {
	var input providerInput
	if err := decodeAdminJSON(request, &input); err != nil {
		adminBadRequestCode(writer, "invalid_request", "invalid request")
		return
	}
	if input.EgressProxyID.Present && strings.TrimSpace(input.EgressProxyID.Value) != "" &&
		!r.requireStepUpMaterial(writer, request, input.stepUpMaterial) {
		return
	}
	idempotencyKey, ok := adminCreateIdempotencyKey(writer, request)
	if !ok {
		return
	}
	admin := request.Context().Value(adminContextKey{}).(adminRequestContext)
	providerID := adminCreateID("prv", "provider", admin.session.Username, idempotencyKey)
	now := time.Now().UTC()
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	instance, err := r.providerFromInput(request, providerID, input, "", "", nil, nil, now, now)
	if err != nil {
		adminProviderInputError(writer, err)
		return
	}
	auditMetadata, policyAcknowledgement, acknowledged := requireUsagePolicyAcknowledgement(
		writer, instance.ProfileID, instance.BaseURL, input.AcknowledgedPolicyRevision, true,
	)
	if !acknowledged {
		return
	}
	instance.UsagePolicyAcknowledgement = policyAcknowledgement
	if instance.EgressProxyID != "" {
		auditMetadata = mergeAuditMetadata(auditMetadata, map[string]string{
			"egress_mode_before": "none", "egress_mode_after": "proxy", "proxy_id_after": instance.EgressProxyID,
		})
	}
	intent, intentErr := r.newAdminAuditIntentWithMetadata(request, "provider.create", "provider", instance.ID, auditMetadata)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	instance, err = r.store.PutProvider(request.Context(), instance, 0, intent)
	r.activateTopologyAfterWrite(err)
	if err != nil {
		if writeAdminCreateReplay(writer, err, "provider", providerID) {
			return
		}
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(instance.Revision))
	writeJSON(writer, http.StatusCreated, r.providerViewFrom(instance))
}

func (r *Runtime) updateAdminProvider(writer http.ResponseWriter, request *http.Request) {
	expected, ok := requireRevision(writer, request)
	if !ok {
		return
	}
	var input providerInput
	if err := decodeAdminJSON(request, &input); err != nil {
		adminBadRequestCode(writer, "invalid_request", "invalid request")
		return
	}
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	current, err := r.store.GetProvider(request.Context(), chi.URLParam(request, "id"))
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	// A tombstone is not editable. Deployment and Gateway Key updates already
	// answer 404 here; without this, a deleted provider stayed writable and the
	// audit trail recorded successful updates against a removed object.
	if current.DeletedAt != nil {
		adminNotFound(writer)
		return
	}
	if current.Revision != expected {
		adminPreconditionFailed(writer)
		return
	}
	if input.Type != current.Type {
		deployments, listErr := r.store.ListDeployments(request.Context())
		if listErr != nil {
			adminStoreError(writer)
			return
		}
		for _, deployment := range deployments {
			if deployment.ProviderID == current.ID && deployment.DeletedAt == nil {
				adminBadRequestCode(writer, "provider_type_locked_by_deployments", "provider type and profile cannot change while deployments reference it")
				return
			}
		}
	}
	currentEvidence := current.CapabilityEvidence
	if input.Type != current.Type || input.ProfileID != "" && input.ProfileID != current.ProfileID {
		currentEvidence = nil
	}
	desiredEgressProxyID := current.EgressProxyID
	if input.EgressProxyID.Present {
		desiredEgressProxyID = strings.TrimSpace(input.EgressProxyID.Value)
	}
	egressChanged := desiredEgressProxyID != current.EgressProxyID
	if egressChanged {
		deployments, listErr := r.store.ListDeployments(request.Context())
		if listErr != nil {
			adminStoreError(writer)
			return
		}
		for _, deployment := range deployments {
			if deployment.ProviderID == current.ID && deployment.Enabled && deployment.DeletedAt == nil {
				adminBadRequestCode(writer, "provider_egress_change_locked_by_deployments", "disable the provider's active deployments before changing its egress path")
				return
			}
		}
		if !r.requireStepUpMaterial(writer, request, input.stepUpMaterial) {
			return
		}
	}
	instance, err := r.providerFromInput(request, current.ID, input, current.ProfileID, current.EgressProxyID, currentEvidence, current.Bindings, current.CreatedAt, time.Now().UTC())
	if err != nil {
		adminProviderInputError(writer, err)
		return
	}
	if err := r.validateProviderCanDeactivate(request, instance.ID, instance.Enabled); err != nil {
		writeJSON(writer, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err := r.validateBindingsCanDeactivate(request, instance); err != nil {
		writeJSON(writer, http.StatusConflict, map[string]string{
			"error": err.Error(), "code": "binding_referenced_by_deployment",
		})
		return
	}
	instance.DeletedAt = current.DeletedAt
	instance.LastTestStatus = current.LastTestStatus
	instance.LastTestedAt = current.LastTestedAt
	instance.LastTestLatencyMillis = current.LastTestLatencyMillis
	instance.LastTestErrorClass = current.LastTestErrorClass
	instance.LastTestRevision = current.LastTestRevision
	instance.LastTestRuntimeID = current.LastTestRuntimeID
	instance.LastTestEgressMode = current.LastTestEgressMode
	instance.LastTestProxyStage = current.LastTestProxyStage
	instance.LastTestProxyStatus = current.LastTestProxyStatus
	instance.LastTestHealthyTargets = current.LastTestHealthyTargets
	instance.LastTestTotalTargets = current.LastTestTotalTargets
	instance.UsagePolicyAcknowledgement = current.UsagePolicyAcknowledgement
	productBindingChanged := current.CredentialID != instance.CredentialID || current.ProfileID != instance.ProfileID
	var auditMetadata map[string]string
	if productBindingChanged || strings.TrimSpace(input.AcknowledgedPolicyRevision) != "" {
		var acknowledged bool
		auditMetadata, instance.UsagePolicyAcknowledgement, acknowledged = requireUsagePolicyAcknowledgement(
			writer, instance.ProfileID, instance.BaseURL, input.AcknowledgedPolicyRevision, true,
		)
		if !acknowledged {
			return
		}
	} else {
		auditMetadata = nil
	}
	if egressChanged {
		auditMetadata = mergeAuditMetadata(auditMetadata, map[string]string{
			"egress_mode_before": egressMode(current.EgressProxyID),
			"egress_mode_after":  egressMode(instance.EgressProxyID),
			"proxy_id_before":    current.EgressProxyID,
			"proxy_id_after":     instance.EgressProxyID,
		})
	}
	intent, intentErr := r.newAdminAuditIntentWithMetadata(request, "provider.update", "provider", instance.ID, auditMetadata)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	instance, err = r.store.PutProvider(request.Context(), instance, expected, intent)
	if r.activateTopologyAfterWrite(err) {
		r.clearInvocationTargetCatalog(instance.ID)
	}
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(instance.Revision))
	writeJSON(writer, http.StatusOK, r.providerViewFrom(instance))
}

func (r *Runtime) deleteAdminProvider(writer http.ResponseWriter, request *http.Request) {
	expected, ok := requireRevision(writer, request)
	if !ok {
		return
	}
	// Deleting is not undoable and a stolen session should not be enough to do
	// it. The revision precondition is checked first: it costs a header parse,
	// while the step-up costs an Argon2id verification, and a request that
	// cannot succeed anyway should not buy one.
	if !r.requireDestructiveStepUp(writer, request) {
		return
	}
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	instance, err := r.store.GetProvider(request.Context(), chi.URLParam(request, "id"))
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	// Deleting a tombstone again would advance its revision and record a second
	// delete event for an object that is already gone.
	if instance.DeletedAt != nil {
		adminNotFound(writer)
		return
	}
	if instance.Revision != expected {
		adminPreconditionFailed(writer)
		return
	}
	if err := r.validateProviderCanDeactivate(request, instance.ID, false); err != nil {
		writeJSON(writer, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	now := time.Now().UTC()
	instance.Enabled = false
	instance.UpdatedAt = now
	instance.DeletedAt = &now
	intent, intentErr := r.newAdminAuditIntent(request, "provider.delete", "provider", instance.ID)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	instance, err = r.store.PutProvider(request.Context(), instance, expected, intent)
	if r.activateTopologyAfterWrite(err) {
		r.clearInvocationTargetCatalog(instance.ID)
	}
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(instance.Revision))
	writer.WriteHeader(http.StatusNoContent)
}

func (r *Runtime) testAdminProvider(writer http.ResponseWriter, request *http.Request) {
	providerID := chi.URLParam(request, "id")
	instance, err := r.store.GetProvider(request.Context(), providerID)
	if err != nil || instance.DeletedAt != nil {
		adminNotFound(writer)
		return
	}
	if !instance.Enabled {
		adminBadRequestCode(writer, "provider_disabled", "provider is disabled")
		return
	}
	testedEgressRuntimeID := r.providerEgressTestRuntimeID(instance.EgressProxyID)
	if testedEgressRuntimeID == "" {
		adminBadRequestCode(writer, "provider_egress_proxy_not_found", "provider egress proxy is unavailable")
		return
	}
	explicitDeploymentID := strings.TrimSpace(request.URL.Query().Get("deployment_id"))
	var explicitDeployment *domain.Deployment
	bindingID := strings.TrimSpace(request.URL.Query().Get("binding_id"))
	if explicitDeploymentID != "" {
		deployment, deploymentErr := r.store.GetDeployment(request.Context(), explicitDeploymentID)
		if deploymentErr != nil || deployment.DeletedAt != nil || deployment.ProviderID != providerID {
			adminBadRequestCode(writer, "provider_test_deployment_invalid", "deployment does not belong to this provider")
			return
		}
		deploymentBindingID := deployment.BindingID
		if deploymentBindingID == "" {
			deploymentBindingID = matchingBindingID(instance, deployment.ProfileID)
		}
		if deploymentBindingID == "" || bindingID != "" && bindingID != deploymentBindingID {
			adminBadRequestCode(writer, "provider_test_deployment_invalid", "deployment does not belong to the selected provider binding")
			return
		}
		bindingID = deploymentBindingID
		explicitDeployment = &deployment
	}
	bindings := make([]domain.ProviderProfileBinding, 0, len(instance.EffectiveProfileBindings()))
	if bindingID != "" {
		enabledBindings := 0
		for _, candidate := range instance.EffectiveProfileBindings() {
			if candidate.Enabled {
				enabledBindings++
			}
		}
		if enabledBindings > 1 {
			adminBadRequestCode(writer, "provider_test_requires_all_bindings", "a Provider-level test must cover every enabled capability binding")
			return
		}
		selected, selectionErr := enabledProviderBinding(instance, bindingID)
		if selectionErr != nil {
			adminBadRequest(writer, selectionErr.Error())
			return
		}
		bindings = append(bindings, selected)
	} else {
		for _, binding := range instance.EffectiveProfileBindings() {
			if binding.Enabled {
				bindings = append(bindings, binding)
			}
		}
	}
	if len(bindings) == 0 {
		adminBadRequestCode(writer, "provider_binding_unavailable", "provider binding is unavailable")
		return
	}
	deployments, err := r.store.ListDeployments(request.Context())
	if err != nil {
		adminStoreError(writer)
		return
	}
	testedRevision := instance.Revision
	timeout := probeTimeout(r.config)
	testedAt := time.Now().UTC()
	maxLatencyMS := int64(0)
	healthyTargets := 0
	errorClass := provider.ErrorUnknown
	var probeErr error
	var failure probeFailure
	for _, binding := range bindings {
		adapter, ok := r.providers.AdapterForBinding(providerID, binding.ID)
		if !ok && len(instance.Bindings) == 0 {
			adapter, ok = r.providers.AdapterForProvider(providerID)
		}
		if !ok {
			// The symptom is always the same — no adapter — but the causes are
			// not, and they are fixed in different places: a credential, a
			// capability set, an endpoint policy. The load already decided which
			// one it was, so the refusal carries that class rather than making
			// the operator go read the log for it.
			reason := r.providers.UnavailableReason(providerID, binding.ID)
			if reason == "" {
				reason = excludedBindingAdapterMissing
			}
			r.logProbeRefusal(providerID, binding.ID, "provider binding adapter is unavailable")
			adminBadRequestCode(writer, reason, "provider binding adapter is unavailable")
			return
		}
		prober, ok := adapter.(provider.Prober)
		if !ok {
			r.logProbeRefusal(providerID, binding.ID, "provider does not support connection testing")
			adminBadRequestCode(writer, "provider_test_unsupported", "provider does not support connection testing")
			return
		}
		providerModel := providerProbeModel(instance, providerID, binding.ID, deployments, explicitDeployment)
		// A probe that addresses a model has nothing to address until a
		// deployment names one. The adapters used to report that as a malformed
		// model — "invalid Bedrock model id" for an id that was never supplied —
		// which points the operator at a value they never chose instead of at
		// the deployment they have not created.
		if requirer, needs := adapter.(provider.ProbeModelRequirer); providerModel == "" && needs && requirer.ProbeRequiresModel() {
			r.logProbeRefusal(providerID, binding.ID, "connection test has no deployment to probe with")
			adminBadRequestCode(writer, probeRequiresDeployment, "connection test requires an enabled deployment on this binding")
			return
		}
		ctx, cancel := context.WithTimeout(request.Context(), timeout)
		started := time.Now()
		err := prober.Probe(ctx, providerModel)
		latencyMS := time.Since(started).Milliseconds()
		cancel()
		if latencyMS > maxLatencyMS {
			maxLatencyMS = latencyMS
		}
		if err == nil {
			healthyTargets++
			continue
		}
		// Every failing binding is logged, not only the one the response
		// carries: a provider with three bindings that fails on one of them is
		// a different problem from one that fails on all three, and the console
		// only ever shows the first.
		r.logProbeFailure("provider", providerID, binding.ID, describeProbeFailure(err), latencyMS)
		if probeErr == nil {
			probeErr = err
			failure = describeProbeFailure(err)
			errorClass = failure.Class
		}
	}
	status := domain.DeploymentTestHealthy
	if probeErr != nil {
		status = domain.DeploymentTestUnhealthy
	}
	testedAt = time.Now().UTC()
	r.adminTopologyMu.Lock()
	current, storeErr := r.store.GetProvider(request.Context(), providerID)
	if storeErr != nil || current.DeletedAt != nil {
		r.adminTopologyMu.Unlock()
		adminNotFound(writer)
		return
	}
	if current.Revision != testedRevision {
		r.adminTopologyMu.Unlock()
		writeJSON(writer, http.StatusConflict, map[string]string{"error": "provider changed during validation; test the current revision again"})
		return
	}
	if current.EgressProxyID != instance.EgressProxyID || r.providerEgressTestRuntimeID(current.EgressProxyID) != testedEgressRuntimeID {
		r.adminTopologyMu.Unlock()
		writeJSON(writer, http.StatusConflict, map[string]string{"error": "provider egress changed during validation; test the current outbound path again"})
		return
	}
	current.LastTestStatus = status
	current.LastTestedAt = &testedAt
	current.LastTestLatencyMillis = maxLatencyMS
	current.LastTestRevision = current.Revision + 1
	current.LastTestRuntimeID = ""
	current.LastTestEgressMode = egressMode(current.EgressProxyID)
	current.LastTestProxyStage = ""
	current.LastTestProxyStatus = 0
	if current.EgressProxyID != "" {
		current.LastTestRuntimeID = testedEgressRuntimeID
	}
	current.LastTestErrorClass = ""
	current.LastTestHealthyTargets = healthyTargets
	current.LastTestTotalTargets = len(bindings)
	if probeErr != nil {
		current.LastTestErrorClass = persistedProbeClass(failure)
		current.LastTestProxyStage = failure.ProxyStage
		current.LastTestProxyStatus = failure.ProxyStatus
	}
	current.UpdatedAt = testedAt
	action := "provider.test.success"
	if probeErr != nil {
		action = "provider.test.failure"
	}
	intent, intentErr := r.newAdminAuditIntent(request, action, "provider", providerID)
	if intentErr != nil {
		r.adminTopologyMu.Unlock()
		adminStoreError(writer)
		return
	}
	current, storeErr = r.store.PutProvider(request.Context(), current, testedRevision, intent)
	r.adminTopologyMu.Unlock()
	if storeErr != nil {
		r.logProbeResultWriteFailure("provider", providerID, storeErr)
		adminMutationError(writer, storeErr)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	result := map[string]any{
		"status": status, "latency_ms": maxLatencyMS, "tested_at": testedAt, "revision": current.Revision,
		"healthy_targets": healthyTargets, "total_targets": len(bindings), "runtime_id": current.LastTestRuntimeID,
		"egress_mode": current.LastTestEgressMode,
	}
	writer.Header().Set("ETag", revisionETag(current.Revision))
	if probeErr != nil {
		result["error_class"] = errorClass
		failure.addTo(result)
		writeJSON(writer, http.StatusBadGateway, result)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}

// probeFailure is what a failed connection test can say about itself. The
// stored record keeps the class plus the bounded proxy stage/status diagnostics,
// but no endpoint, address, reason phrase, request ID, or upstream body. The
// richer fields below otherwise travel only in the response and safe log.
type probeFailure struct {
	Class       provider.ErrorClass
	Status      int
	Code        string
	RequestID   string
	Reason      string
	ProxyStage  string
	ProxyStatus int
	// Type names the Go type of a failure that arrived unclassified, and is
	// empty for every classified one. It exists because the absence of an
	// upstream status means two different things on those two paths, and
	// probeFailureAttributes has to tell them apart.
	Type string
}

// maxProbeReasonLength bounds the upstream sentence. Provider error bodies are
// already read under a limit, but the reason reaches a table cell that does not
// want four kilobytes of it.
const maxProbeReasonLength = 300

// persistedProbeClass is the class a failed connection test stores.
//
// The record keeps a class and nothing else — no upstream status, no sentence —
// so the class is the whole account of the failure once the page is reloaded.
// That made Halro's own refusals unreadable: a probe the gateway rejected
// before sending anything carries class bad_request, which is the same value an
// upstream 4xx carries, and the console then reported "the upstream rejected
// this probe" for a request the upstream never saw.
//
// A bad_request with no upstream status is a refusal Halro made itself: the
// classes for a request that did leave (connect, timeout) say so on their own,
// and an upstream refusal always brings a status back with it.
func persistedProbeClass(failure probeFailure) string {
	if failure.Class == provider.ErrorBadRequest && failure.Status == 0 {
		return localProbeRefusalClass
	}
	return string(failure.Class)
}

// localProbeRefusalClass is stored, never produced by a provider. The console
// already had wording for it — it derives the same distinction from a live
// response, where the upstream status is still there to read — so a stored
// value reads back as the same sentence rather than needing a second key.
const localProbeRefusalClass = "bad_request_local"

func describeProbeFailure(err error) probeFailure {
	failure := probeFailure{Class: provider.ErrorUnknown}
	if err == nil {
		return failure
	}
	// The upstream sentence is forwarded to the console, and an operator who
	// pasted a key into a base URL or a project field gets it echoed back inside
	// the provider's own error. Redacting here covers the response; the log gets
	// this text only when Halro wrote it (see logProbeFailure).
	failure.Reason = truncateProbeReason(safelog.Redact(probeReason(err)))
	var proxyFailure *safetransport.ProxyError
	if errors.As(err, &proxyFailure) {
		failure.ProxyStage = string(proxyFailure.Stage)
		failure.ProxyStatus = proxyFailure.StatusCode
		// ProxyError text includes the configured proxy ID. The Admin response
		// has dedicated bounded mode/stage/status fields, so do not duplicate
		// topology in the free-form detail field.
		failure.Reason = ""
	}
	var classified *provider.Error
	if errors.As(err, &classified) {
		failure.Class = classified.Class
		failure.Status = classified.StatusCode
		failure.Code = provider.SafeProviderIdentifier(classified.ProviderCode)
		failure.RequestID = provider.SafeProviderIdentifier(classified.ProviderRequestID)
		return failure
	}
	// Nothing classified this, so nothing established which side of the
	// boundary wrote the sentence it carries. The type is recorded instead, and
	// the log reads it in place of the text.
	failure.Type = fmt.Sprintf("%T", err)
	return failure
}

// probeIdentifier bounds and narrows an identifier the upstream chose. Anything
// outside the shape real provider codes and request IDs take is dropped rather
// than trimmed, because a value that is not one of those is not an identifier
// and has no business in a log attribute.

// probeReason unwraps the cause a provider error carries. provider.Error.Error
// returns its own headline and stops there, so a transport refusal arrived as
// the bare sentence "provider probe failed" — which is the one case where the
// operator most needs the layer underneath, because it names the address or the
// allowlist entry that refused the dial.
func probeReason(err error) string {
	var classified *provider.Error
	if !errors.As(err, &classified) || classified.Cause == nil {
		return err.Error()
	}
	cause := classified.Cause.Error()
	if classified.Message == "" || strings.Contains(cause, classified.Message) {
		return cause
	}
	return classified.Message + ": " + cause
}

func truncateProbeReason(reason string) string {
	trimmed := strings.TrimSpace(reason)
	if len(trimmed) <= maxProbeReasonLength {
		return trimmed
	}
	return strings.ToValidUTF8(trimmed[:maxProbeReasonLength], "") + "…"
}

// addTo carries the failure into a test response. Absent fields are omitted
// rather than sent empty, so the console can tell "the provider said nothing"
// from "the provider said this".
func (f probeFailure) addTo(result map[string]any) {
	if f.ProxyStage != "" {
		result["proxy_stage"] = f.ProxyStage
	}
	if f.ProxyStatus > 0 {
		result["proxy_status"] = f.ProxyStatus
	}
	if f.Status > 0 {
		result["provider_status"] = f.Status
	}
	if f.Code != "" {
		result["provider_code"] = f.Code
	}
	if f.RequestID != "" {
		result["provider_request_id"] = f.RequestID
	}
	if f.Reason != "" {
		result["error_detail"] = f.Reason
	}
}

// logProbeRefusal records a connection test Halro turned down before probing
// anything. These paths answer 400 and return, so they used to leave no trace at
// all on the server: the operator saw a red result in the console, went to the
// log for the reason, and found the log silent — which reads as "the test never
// ran" rather than "the test was refused, here is why".
func (r *Runtime) logProbeRefusal(providerID, bindingID, reason string) {
	r.logger.Warn("provider connection test refused", "provider_id", providerID, "binding_id", bindingID, "reason", reason)
}

// logProbeResultWriteFailure records a connection test that ran and then could
// not be recorded. This is the one failure in the test path that says nothing
// about the upstream at all — the probe already answered — and it used to leave
// no server-side trace whatsoever: the console showed a refusal, the log showed
// a successful test or nothing, and the two disagreed with no way to tell which
// was describing what. A stale record the store now refuses is the case this was
// added for, and reading the store's own sentence is the whole diagnosis.
//
// The error comes from Halro's validation and storage layer, never from a
// provider response, so unlike a probe failure it carries no upstream body.
func (r *Runtime) logProbeResultWriteFailure(kind, id string, err error) {
	r.logger.Warn(kind+" connection test result could not be recorded",
		kind+"_id", id, "reason", truncateProbeReason(safelog.Redact(err.Error())))
}

// logProbeFailure records a connection test the operator ran and the upstream
// refused. Without it the only trace of a failed test is an audit action name,
// which says a test failed and never why. What may be said about the failure
// itself is probeFailureAttributes' decision, not this function's.
func (r *Runtime) logProbeFailure(kind, id, bindingID string, failure probeFailure, latencyMS int64) {
	attributes := []any{kind + "_id", id, "latency_ms", latencyMS}
	if bindingID != "" {
		attributes = append(attributes, "binding_id", bindingID)
	}
	r.logger.Warn(kind+" connection test failed", append(attributes, probeFailureAttributes(failure)...)...)
}

// probeFailureAttributes is everything about a failed probe that may be written
// to the process log, and it is deliberately the only place that decides so —
// every probe, manual or periodic, logs through here.
//
// What it leaves out is the upstream's own sentence. That text is a provider
// response body, which this repo does not persist anywhere outside its one-time
// response — the operator who ran a test still reads it in the reply, and the
// console reads it redacted through probeFailure.Reason, both of which live for
// one request rather than on disk. A pattern denylist is not a basis for writing
// an upstream body to a log file: it knows the credential formats it was told
// about, and the one thing an upstream is most likely to echo is the key it just
// refused.
//
// Reason is admitted only when no response came back at all. With no status
// there was no upstream body to quote, so the sentence is one Halro wrote — a
// dial failure, a refusal to probe — and withholding it would leave the line
// with nothing but a class.
//
// That inference needs a classified error to stand on. An unclassified one
// never went through the classification that decides what may be said about it,
// so it is either Halro's own error or an adapter that did not honour the
// contract, and from here the two are indistinguishable — one of them can be
// holding a response body. Its Go type goes in and its text stays out: a type
// name is produced by the code rather than by an upstream, and it answers what
// this line is actually asked, which is what produced a failure nothing
// classified.
func probeFailureAttributes(failure probeFailure) []any {
	attributes := []any{"error_class", string(failure.Class)}
	if failure.ProxyStage != "" {
		attributes = append(attributes, "egress_mode", "proxy", "proxy_stage", failure.ProxyStage)
	}
	if failure.ProxyStatus > 0 {
		attributes = append(attributes, "proxy_status", failure.ProxyStatus)
	}
	if failure.Status > 0 {
		attributes = append(attributes, "provider_status", failure.Status)
	}
	if failure.Code != "" {
		attributes = append(attributes, "provider_code", failure.Code)
	}
	if failure.RequestID != "" {
		attributes = append(attributes, "provider_request_id", failure.RequestID)
	}
	if failure.Type != "" {
		return append(attributes, "error_type", failure.Type)
	}
	if failure.Reason != "" && failure.Status == 0 {
		attributes = append(attributes, "reason", failure.Reason)
	}
	return attributes
}

func providerProbeModel(instance domain.ProviderInstance, providerID, bindingID string, deployments []domain.Deployment, explicit *domain.Deployment) string {
	if explicit != nil {
		deploymentBindingID := explicit.BindingID
		if deploymentBindingID == "" {
			deploymentBindingID = matchingBindingID(instance, explicit.ProfileID)
		}
		if explicit.ProviderID == providerID && deploymentBindingID == bindingID && explicit.DeletedAt == nil {
			return explicit.ProviderModel
		}
		return ""
	}
	for _, deployment := range deployments {
		deploymentBindingID := deployment.BindingID
		if deploymentBindingID == "" {
			deploymentBindingID = matchingBindingID(instance, deployment.ProfileID)
		}
		if deployment.ProviderID == providerID && deploymentBindingID == bindingID && deployment.Enabled && deployment.DeletedAt == nil {
			return deployment.ProviderModel
		}
	}
	return ""
}

func enabledProviderBinding(instance domain.ProviderInstance, bindingID string) (domain.ProviderProfileBinding, error) {
	var selected domain.ProviderProfileBinding
	for _, binding := range instance.EffectiveProfileBindings() {
		if !binding.Enabled || bindingID != "" && binding.ID != bindingID {
			continue
		}
		if selected.ID != "" {
			return domain.ProviderProfileBinding{}, errors.New("provider has multiple enabled bindings; binding_id is required")
		}
		selected = binding
	}
	if selected.ID == "" {
		return domain.ProviderProfileBinding{}, errors.New("provider binding is unavailable")
	}
	return selected, nil
}

func (r *Runtime) testAdminRoute(writer http.ResponseWriter, request *http.Request) {
	route, err := r.store.GetRoute(request.Context(), chi.URLParam(request, "id"))
	if err != nil || route.DeletedAt != nil {
		adminNotFound(writer)
		return
	}
	if !route.Enabled {
		adminBadRequestCode(writer, "route_disabled", "route is disabled")
		return
	}
	deployment, deploymentErr := r.store.GetDeployment(request.Context(), route.DeploymentID)
	if deploymentErr != nil || deployment.DeletedAt != nil || !deployment.Enabled {
		adminBadRequestCode(writer, "route_deployment_unavailable", "route deployment is unavailable")
		return
	}
	providerID := deployment.ProviderID
	providerModel := deployment.ProviderModel
	capabilities := deployment.Capabilities
	instance, err := r.store.GetProvider(request.Context(), providerID)
	if err != nil || instance.DeletedAt != nil || !instance.Enabled {
		adminBadRequestCode(writer, "route_provider_unavailable", "route provider is unavailable")
		return
	}
	testedProviderRevision := instance.Revision
	testedEgressRuntimeID := r.providerEgressTestRuntimeID(instance.EgressProxyID)
	if testedEgressRuntimeID == "" {
		adminBadRequestCode(writer, "provider_egress_proxy_not_found", "provider egress proxy is unavailable")
		return
	}
	adapter, ok := adapterForDeployment(r.providers, instance, deployment)
	if !ok {
		adminBadRequestCode(writer, "route_provider_adapter_unavailable", "route provider adapter is unavailable")
		return
	}
	prober, ok := adapter.(provider.Prober)
	if !ok {
		adminBadRequestCode(writer, "provider_test_unsupported", "provider does not support connection testing")
		return
	}
	testedRevision := route.Revision
	timeout := probeTimeout(r.config)
	ctx, cancel := context.WithTimeout(request.Context(), timeout)
	started := time.Now()
	probeErr := prober.Probe(ctx, providerModel)
	latencyMS := time.Since(started).Milliseconds()
	cancel()
	testedAt := time.Now().UTC()
	errorClass := provider.ErrorUnknown
	var failure probeFailure
	status := domain.DeploymentTestHealthy
	if probeErr != nil {
		status = domain.DeploymentTestUnhealthy
		failure = describeProbeFailure(probeErr)
		errorClass = failure.Class
		r.logProbeFailure("route", route.ID, "", failure, latencyMS)
	}
	r.adminTopologyMu.Lock()
	current, storeErr := r.store.GetRoute(request.Context(), route.ID)
	if storeErr != nil || current.DeletedAt != nil {
		r.adminTopologyMu.Unlock()
		adminNotFound(writer)
		return
	}
	if current.Revision != testedRevision {
		r.adminTopologyMu.Unlock()
		writeJSON(writer, http.StatusConflict, map[string]string{"error": "route changed during validation; test the current revision again"})
		return
	}
	currentDeployment, deploymentErr := r.store.GetDeployment(request.Context(), current.DeploymentID)
	currentProvider, providerErr := r.store.GetProvider(request.Context(), currentDeployment.ProviderID)
	if deploymentErr != nil || currentDeployment.Revision != deployment.Revision || providerErr != nil ||
		currentProvider.Revision != testedProviderRevision || r.providerEgressTestRuntimeID(currentProvider.EgressProxyID) != testedEgressRuntimeID {
		r.adminTopologyMu.Unlock()
		writeJSON(writer, http.StatusConflict, map[string]string{"error": "route outbound path changed during validation; test it again"})
		return
	}
	current.LastTestStatus = status
	current.LastTestedAt = &testedAt
	current.LastTestLatencyMillis = latencyMS
	current.LastTestRevision = current.Revision + 1
	current.LastTestRuntimeID = testedEgressRuntimeID
	current.LastTestErrorClass = ""
	if probeErr != nil {
		current.LastTestErrorClass = persistedProbeClass(failure)
	}
	current.UpdatedAt = testedAt
	action := "route.test.success"
	if probeErr != nil {
		action = "route.test.failure"
	}
	intent, intentErr := r.newAdminAuditIntent(request, action, "route", route.ID)
	if intentErr != nil {
		r.adminTopologyMu.Unlock()
		adminStoreError(writer)
		return
	}
	current, storeErr = r.store.PutRoute(request.Context(), current, testedRevision, intent)
	r.adminTopologyMu.Unlock()
	if storeErr != nil {
		r.logProbeResultWriteFailure("route", route.ID, storeErr)
		adminMutationError(writer, storeErr)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	result := map[string]any{
		"status": status, "latency_ms": latencyMS, "tested_at": testedAt, "revision": current.Revision,
	}
	writer.Header().Set("ETag", revisionETag(current.Revision))
	if probeErr != nil {
		result["error_class"] = errorClass
		failure.addTo(result)
		writeJSON(writer, http.StatusBadGateway, result)
		return
	}
	result["capabilities"] = capabilities
	writeJSON(writer, http.StatusOK, result)
}

func (r *Runtime) createAdminRoute(writer http.ResponseWriter, request *http.Request) {
	var input routeInput
	if err := decodeAdminJSON(request, &input); err != nil {
		adminBadRequestCode(writer, "invalid_request", "invalid request")
		return
	}
	idempotencyKey, ok := adminCreateIdempotencyKey(writer, request)
	if !ok {
		return
	}
	admin := request.Context().Value(adminContextKey{}).(adminRequestContext)
	routeID := adminCreateID("rte", "route", admin.session.Username, idempotencyKey)
	now := time.Now().UTC()
	route := input.route(routeID, now, now)
	if err := route.Validate(); err != nil {
		adminBadRequest(writer, err.Error())
		return
	}
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	if err := r.validateAdminRoute(request, route, ""); err != nil {
		adminRouteValidationError(writer, err)
		return
	}
	intent, intentErr := r.newAdminAuditIntent(request, "route.create", "route", route.ID)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	route, err := r.store.PutRoute(request.Context(), route, 0, intent)
	r.activateTopologyAfterWrite(err)
	if err != nil {
		if writeAdminCreateReplay(writer, err, "route", routeID) {
			return
		}
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(route.Revision))
	writeJSON(writer, http.StatusCreated, route)
}

func (r *Runtime) updateAdminRoute(writer http.ResponseWriter, request *http.Request) {
	expected, ok := requireRevision(writer, request)
	if !ok {
		return
	}
	var input routeInput
	if err := decodeAdminJSON(request, &input); err != nil {
		adminBadRequestCode(writer, "invalid_request", "invalid request")
		return
	}
	// Topology before projects, everywhere both are held, so the two coordinators
	// cannot deadlock. Projects are held because renaming a route's alias orphans
	// the old one exactly as deleting the route would.
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	r.adminProjectMu.Lock()
	defer r.adminProjectMu.Unlock()
	current, err := r.store.GetRoute(request.Context(), chi.URLParam(request, "id"))
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	// A tombstone is not editable; see the provider update handler.
	if current.DeletedAt != nil {
		adminNotFound(writer)
		return
	}
	if current.Revision != expected {
		adminPreconditionFailed(writer)
		return
	}
	route := input.route(current.ID, current.CreatedAt, time.Now().UTC())
	route.DeletedAt = current.DeletedAt
	route.LastTestStatus = current.LastTestStatus
	route.LastTestedAt = current.LastTestedAt
	route.LastTestLatencyMillis = current.LastTestLatencyMillis
	route.LastTestErrorClass = current.LastTestErrorClass
	route.LastTestRevision = current.LastTestRevision
	route.LastTestRuntimeID = current.LastTestRuntimeID
	if err := route.Validate(); err != nil {
		adminBadRequest(writer, err.Error())
		return
	}
	if err := r.validateAdminRoute(request, route, current.ID); err != nil {
		adminRouteValidationError(writer, err)
		return
	}
	if err := r.validateAliasKeepsServingProjects(request, current, route.PublicModel); err != nil {
		writeJSON(writer, http.StatusConflict, map[string]string{
			"error": err.Error(), "code": "route_referenced_by_project",
		})
		return
	}
	intent, intentErr := r.newAdminAuditIntent(request, "route.update", "route", route.ID)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	route, err = r.store.PutRoute(request.Context(), route, expected, intent)
	r.activateTopologyAfterWrite(err)
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(route.Revision))
	writeJSON(writer, http.StatusOK, route)
}

func (r *Runtime) deleteAdminRoute(writer http.ResponseWriter, request *http.Request) {
	expected, ok := requireRevision(writer, request)
	if !ok {
		return
	}
	// Deleting is not undoable and a stolen session should not be enough to do
	// it. The revision precondition is checked first: it costs a header parse,
	// while the step-up costs an Argon2id verification, and a request that
	// cannot succeed anyway should not buy one.
	if !r.requireDestructiveStepUp(writer, request) {
		return
	}
	// Topology before projects, the one order both coordinators are taken in.
	r.adminTopologyMu.Lock()
	defer r.adminTopologyMu.Unlock()
	r.adminProjectMu.Lock()
	defer r.adminProjectMu.Unlock()
	route, err := r.store.GetRoute(request.Context(), chi.URLParam(request, "id"))
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	// Deleting a tombstone again would advance its revision and record a second
	// delete event for an object that is already gone.
	if route.DeletedAt != nil {
		adminNotFound(writer)
		return
	}
	if route.Revision != expected {
		adminPreconditionFailed(writer)
		return
	}
	if err := r.validateAliasKeepsServingProjects(request, route, ""); err != nil {
		writeJSON(writer, http.StatusConflict, map[string]string{
			"error": err.Error(), "code": "route_referenced_by_project",
		})
		return
	}
	now := time.Now().UTC()
	route.Enabled = false
	route.UpdatedAt = now
	route.DeletedAt = &now
	intent, intentErr := r.newAdminAuditIntent(request, "route.delete", "route", route.ID)
	if intentErr != nil {
		adminStoreError(writer)
		return
	}
	route, err = r.store.PutRoute(request.Context(), route, expected, intent)
	r.activateTopologyAfterWrite(err)
	if err != nil {
		adminMutationError(writer, err)
		return
	}
	r.completeAdminMutation(writer, request, *intent)
	writer.Header().Set("ETag", revisionETag(route.Revision))
	writer.WriteHeader(http.StatusNoContent)
}

func (r *Runtime) credentialFromInput(
	id string,
	input credentialInput,
	current *domain.Credential,
	createdAt time.Time,
) (domain.Credential, error) {
	if strings.TrimSpace(input.Name) == "" {
		return domain.Credential{}, errors.New("credential name is required")
	}
	if !implementedProviderType(input.Type) {
		return domain.Credential{}, errors.New("provider type is not implemented")
	}
	policy := providerEndpointPolicy(r.config)
	endpoint, err := safetransport.ValidateURL(input.BaseURL, policy)
	if err != nil {
		return domain.Credential{}, err
	}
	audience, err := safetransport.AudienceWithPolicy(input.BaseURL, string(input.Type), policy)
	if err != nil {
		return domain.Credential{}, err
	}
	surface, scheme := input.AccessSurface, input.Scheme
	if current != nil && surface == "" && scheme == "" {
		surface, scheme = current.AccessSurface, current.Scheme
	}
	profile, err := resolveCredentialIdentity(input.Type, surface, scheme)
	if err != nil {
		return domain.Credential{}, err
	}
	// Refused here rather than only hidden from the served matrix: the console is
	// one caller of this API, and a surface this build does not offer must not be
	// reachable by the others either. A rotation of a credential stored before the
	// profile was withheld lands here too, which is intended — it can be deleted,
	// not carried forward.
	if domain.IsWithheldProfile(profile.ProfileID) {
		return domain.Credential{}, fmt.Errorf("credential access surface %q is not supported by this build", profile.AccessSurface)
	}
	// The operator's own gate, refused separately so the sentence can say which
	// of the two it is — "this build does not offer it" and "you have not turned
	// it on" send the reader to different places.
	if !offeredProfile(r.config.ProviderSubscriptions, profile.ProfileID) {
		return domain.Credential{}, subscriptionDisabledError(profile.AccessSurface)
	}
	if err := validateCredentialProductRegion(profile.AccessSurface, input.Type, input.BaseURL); err != nil {
		return domain.Credential{}, err
	}
	if profile.AccessSurface == domain.SurfaceBedrockMantle {
		if err := bedrockmantleprovider.ValidateEndpoint(endpoint); err != nil {
			return domain.Credential{}, err
		}
	}
	var plaintext []byte
	if input.Secret != nil {
		plaintext = []byte(*input.Secret)
		if len(plaintext) == 0 || len(plaintext) > 16<<10 {
			clear(plaintext)
			return domain.Credential{}, errors.New("provider secret must contain 1 to 16384 bytes")
		}
	} else {
		if current == nil {
			return domain.Credential{}, errors.New("provider secret is required")
		}
		// Never silently re-bind a write-only credential to a different
		// endpoint or provider audience without the operator re-entering the
		// secret (matching prepareAlertWebhook's audience-binding invariant).
		if audience != current.Audience || input.Type != current.Type {
			return domain.Credential{}, errors.New("changing the credential endpoint requires the secret to be entered again")
		}
		plaintext, err = r.vault.DecryptCredential(
			current.ID, string(current.Type), current.Audience, current.Ciphertext,
		)
		if err != nil {
			return domain.Credential{}, errors.New("stored credential could not be decrypted")
		}
	}
	defer clear(plaintext)
	materialExpiry, err := validateCredentialMaterial(profile.CredentialScheme, endpoint, plaintext)
	if err != nil {
		return domain.Credential{}, err
	}
	ciphertext, err := r.vault.EncryptCredential(id, string(input.Type), audience, plaintext)
	if err != nil {
		return domain.Credential{}, err
	}
	now := time.Now().UTC()
	keyVersion := uint16(1)
	if current != nil {
		if current.KeyVersion == ^uint16(0) {
			return domain.Credential{}, errors.New("credential key version is exhausted")
		}
		keyVersion = current.KeyVersion + 1
	}
	var expiresAt *time.Time
	if input.ExpiresAt != nil {
		if input.ExpiresAt.IsZero() {
			return domain.Credential{}, errors.New("credential expiry must be a real instant or absent")
		}
		normalized := input.ExpiresAt.UTC()
		expiresAt = &normalized
	}
	if materialExpiry != nil {
		if expiresAt != nil && !expiresAt.Equal(*materialExpiry) {
			return domain.Credential{}, errors.New("credential expiry conflicts with the expires_at in the secret document")
		}
		expiresAt = materialExpiry
	}
	credential := domain.Credential{
		ID: id, Name: input.Name, Type: input.Type, AccessSurface: profile.AccessSurface,
		Scheme: profile.CredentialScheme, Audience: audience,
		Ciphertext: ciphertext, KeyVersion: keyVersion, ExpiresAt: expiresAt,
		CreatedAt: createdAt, UpdatedAt: now,
	}
	return credential, credential.Validate()
}

func validateCredentialProductRegion(surface domain.AccessSurface, providerType domain.ProviderType, endpoint string) error {
	if endpointSurface, known := domain.SurfaceForEndpoint(providerType, endpoint); known && endpointSurface != surface {
		return fmt.Errorf("credential access surface %q does not publish endpoint for surface %q", surface, endpointSurface)
	}
	identity, ok := domain.IdentityForSurface(surface)
	if !ok || identity.RegionScope != domain.RegionScopeFixed {
		return nil
	}
	region, known := domain.RegionForProviderEndpoint(providerType, endpoint)
	if !known || region == identity.Region {
		return nil
	}
	return fmt.Errorf("credential access surface %q is for region %q but the endpoint belongs to region %q", surface, identity.Region, region)
}

// validateCredentialRotationRegion prevents a by-endpoint credential ID from
// crossing the upstream account and balance boundary. A custom proxy has no
// provable region, so moving between a recognised host and an unrecognised one
// also fails closed. Two unrecognised endpoints may be the same enterprise
// proxy only; changing an unknown host requires a new credential because Halro
// cannot prove that both proxies terminate at the same regional account.
func validateCredentialRotationRegion(current domain.Credential, nextEndpoint string) error {
	identity, ok := domain.IdentityForSurface(current.AccessSurface)
	if !ok || identity.RegionScope != domain.RegionScopeByEndpoint {
		return nil
	}
	currentRegion, currentKnown := domain.RegionForEndpoint(
		current.AccessSurface, credentialOrigin(current.Audience, current.Type),
	)
	nextRegion, nextKnown := domain.RegionForEndpoint(current.AccessSurface, nextEndpoint)
	if currentKnown && nextKnown && currentRegion == nextRegion {
		return nil
	}
	if !currentKnown && !nextKnown && credentialOrigin(current.Audience, current.Type) == nextEndpoint {
		return nil
	}
	return errors.New("credential rotation cannot change or unverify the account region; create a new credential instead")
}

// resolveCredentialIdentity turns a request's product identity into the exact
// profile a credential will be sealed to.
//
// A credential stores which product it belongs to, as an (access surface,
// credential scheme) pair, and a request may leave that unstated. What to do
// then is not one answer:
//
//   - One identity for the type: there is nothing to choose, so it is resolved.
//     This is every provider but one, and demanding that a caller spell out
//     "openai-api" plus "bearer.static" would be ceremony with no decision
//     behind it.
//   - Two or more: it is refused, naming them. The alternative is what this
//     build did until now — fall back to the provider type's default profile —
//     and that is how every BigModel credential came to be sealed to the
//     mainland surface no matter which host it was bound to, including the ones
//     pointing at api.z.ai. A global key stored as a mainland one is not a
//     display problem: it carries the mainland profile's capability set, which
//     declares embeddings the global endpoint does not serve.
//
// Refusing rather than guessing is the whole fix. `halro doctor` reports the
// credentials the guess already produced; see checkDoctorCredentialProducts.
func resolveCredentialIdentity(
	providerType domain.ProviderType,
	surface domain.AccessSurface,
	scheme domain.CredentialScheme,
) (domain.ProviderProfileDefaults, error) {
	if surface == "" && scheme == "" {
		identities := domain.CredentialIdentities(providerType)
		if len(identities) > 1 {
			choices := make([]string, 0, len(identities))
			for _, identity := range identities {
				choice := string(identity.Offering)
				if identity.Region != domain.RegionNone {
					choice += "/" + string(identity.Region)
				}
				choices = append(choices, fmt.Sprintf("%s (access_surface=%q scheme=%q)",
					choice, identity.AccessSurface, identity.CredentialScheme))
			}
			return domain.ProviderProfileDefaults{}, fmt.Errorf(
				"provider type %q offers more than one product, so a credential must say which one:"+
					" send access_surface and scheme for one of %s",
				providerType, strings.Join(choices, ", "))
		}
	}
	profile, ok := domain.ResolveCredentialProfile(providerType, surface, scheme)
	if !ok {
		return domain.ProviderProfileDefaults{}, fmt.Errorf(
			"credential access surface %q or scheme %q is incompatible with provider type %q",
			surface, scheme, providerType)
	}
	return profile, nil
}

// usageWarningAuditMetadata binds an operator's acknowledgement to the exact
// product interface the credential or connection will use. The permanent IDs,
// regional source URL, and Halro policy revision make the acknowledgement
// reviewable even after the upstream changes the document at that URL.
// Returning the requirement separately keeps metered products out of the audit
// metadata instead of recording an acknowledgement nobody made or needed.
func requireUsagePolicyAcknowledgement(
	writer http.ResponseWriter,
	profileID domain.ProviderProfileID,
	endpoint string,
	acknowledgedRevision string,
	includeProfile bool,
) (map[string]string, *domain.UsagePolicyAcknowledgement, bool) {
	requirement, required := domain.UsagePolicyRequirementForProfile(profileID, endpoint)
	if !required {
		return nil, nil, true
	}
	current := requirement.PolicyRevision
	fields := map[string]string{
		"code":                       "usage_policy_acknowledgement_required",
		"error":                      "the selected provider product usage restrictions must be acknowledged",
		"current_policy_revision":    current,
		"documentation_url":          requirement.DocumentationURL,
		"region_id":                  string(requirement.AccountRegion),
		"product_identity_assurance": string(requirement.ProductIdentityAssurance),
	}
	acknowledgedRevision = strings.TrimSpace(acknowledgedRevision)
	if acknowledgedRevision == "" {
		writeJSON(writer, http.StatusUnprocessableEntity, fields)
		return nil, nil, false
	}
	if acknowledgedRevision != current {
		fields["code"] = "usage_policy_revision_mismatch"
		fields["error"] = "the selected provider product usage policy has changed"
		writeJSON(writer, http.StatusConflict, fields)
		return nil, nil, false
	}
	acknowledgement, _ := domain.UsagePolicyAcknowledgementForProfileAtEndpoint(profileID, endpoint, acknowledgedRevision)
	return usagePolicyAuditMetadata(requirement, profileID, includeProfile), acknowledgement, true
}

func usagePolicyAuditMetadata(requirement domain.UsagePolicyRequirement, profileID domain.ProviderProfileID, includeProfile bool) map[string]string {
	metadata := map[string]string{
		"offering_id":                string(requirement.OfferingID),
		"access_surface":             string(requirement.AccessSurface),
		"account_region_id":          string(requirement.AccountRegion),
		"usage_policy_documentation": requirement.DocumentationURL,
		"usage_policy_revision":      requirement.PolicyRevision,
		"usage_warning_acknowledged": "true",
		"product_identity_assurance": string(requirement.ProductIdentityAssurance),
	}
	if includeProfile {
		metadata["profile_id"] = string(profileID)
	}
	return metadata
}

// validateCredentialMaterial runs the credential through the same constructor
// the registry load will run, at the one moment the operator can still fix the
// value.
//
// Two schemes have anything to say about their material, and they say different
// kinds of thing.
//
// An AWS document declares its own region, and the signer pins the host to that
// region; a credential bound to us-east-2 while its JSON says us-east-1 used to
// save cleanly and then be dropped at load, so the console reported "provider
// binding adapter is unavailable" on a record that looked fine and named nothing
// to change. That is a malformed value.
//
// The Anthropic Console key is the other kind: the value is well formed, and it
// is the wrong product. See refuseClaudeSubscriptionToken.
//
// Every other static-header scheme carries an opaque token whose only
// requirement — non-empty — the caller has already checked, and this function
// deliberately does not grow a general "your key looks wrong" rule for them.
//
// The errors are safe to return to the admin: they name the field or the
// disagreement, never the key material and never the host.
func validateCredentialMaterial(scheme domain.CredentialScheme, endpoint *url.URL, plaintext []byte) (*time.Time, error) {
	switch scheme {
	case domain.CredentialAWSSigV4Explicit:
		authorizer, err := bedrockprovider.NewAuthorizer(endpoint, plaintext, nil)
		if err != nil {
			return nil, err
		}
		authorizer.Close()
		return nil, nil
	case domain.CredentialAnthropicAPIKey:
		return nil, refuseClaudeSubscriptionToken(plaintext)
	case domain.CredentialAnthropicOAuth:
		parsed, err := parseClaudeSubscriptionCredential(plaintext)
		if err != nil {
			return nil, err
		}
		expiresAt, err := parsed.expiry()
		if err != nil || expiresAt.IsZero() {
			return nil, err
		}
		return &expiresAt, nil
	default:
		return nil, nil
	}
}

// Claude Code's OAuth tokens and an Anthropic Console API key are both
// `sk-ant-` secrets that an operator can paste into the same field, and only one
// of them may be here: Anthropic's terms forbid a third-party service collecting
// or storing a Claude.ai credential at all, so a subscription token in 服务商密钥
// is not a configuration Halro may hold. Recorded in full at the Offering table
// in internal/domain/provider_offering.go.
//
// Without this, the save succeeds and the boundary arrives on the first real
// request as `401 API key is invalid.` — measured 2026-09-22, not assumed, in
// docs/verification/anthropic-claude-subscription-evidence.md. That sentence is
// true and useless: it sends the reader to check for a typo, rotate the key or
// suspect Halro, and none of those is the problem.
//
// The same measurement is why this refusal is unconditional. The upstream served
// that credential 200 when it was presented the other way, so the boundary is
// contractual and not enforced on every path; a guard that waited for the
// upstream to say no would never fire on the shape that works.
//
// Narrow on purpose, in three ways. It matches only the two OAuth prefixes, so
// nothing that could be a Console key is ever refused; it stops before the
// version digits, because `oat01` is a format revision and pinning it is the
// exact-equality mistake this repository keeps re-learning; and it lives under
// CredentialAnthropicAPIKey alone, which is the Anthropic Console surface and
// nothing else — Bedrock Mantle's Anthropic profile carries an AWS key, and
// Kimi's and MiniMax's Anthropic faces have schemes of their own.
//
// Recognition is not a security control and this does not pretend otherwise: a
// prefix Anthropic changes tomorrow would simply fall through to today's
// behaviour. The shapes were read first-hand from a live Claude Code credential
// on 2026-09-22 — an access token `sk-ant-oat01-…` and a refresh token
// `sk-ant-ort01-…`, 108 characters each.
func refuseClaudeSubscriptionToken(plaintext []byte) error {
	for _, prefix := range [...]string{"sk-ant-oat", "sk-ant-ort"} {
		if !bytes.HasPrefix(plaintext, []byte(prefix)) {
			continue
		}
		return claudeCredentialProductError{code: "anthropic_subscription_token_refused", err: errors.New(
			"this is a Claude subscription token, not an Anthropic Console API key: " +
				"the two are different products on the same host and this one would not " +
				"be accepted here. Create the credential on the Claude subscription " +
				"product instead, or paste a Console API key",
		)}
	}
	return nil
}

// bedrockProjectIDError marks the one provider refusal an operator is most
// likely to hit and least able to act on from a generic message: a value that
// is not a Bedrock Project ID. Typed rather than matched on message text, so
// the console can say what to do about it in the reader's own language.
type bedrockProjectIDError struct{ err error }

func (e bedrockProjectIDError) Error() string { return e.err.Error() }
func (e bedrockProjectIDError) Unwrap() error { return e.err }

// credentialMatchError marks the refusals that follow from which credential the
// operator picked rather than from a malformed field. A credential is sealed
// against one provider type and one base URL, so "does not match" has several
// distinct causes with different fixes, and a single message covering all of
// them tells the reader nothing about which value to change. Each cause carries
// its own code and the two values that disagreed.
type credentialMatchError struct {
	code   string
	fields map[string]string
	err    error
}

func (e credentialMatchError) Error() string { return e.err.Error() }
func (e credentialMatchError) Unwrap() error { return e.err }

// capabilityAssignmentError marks a capability set no connection of this shape
// can carry. It names the capabilities rather than only the fact, because the
// operator's next action is to untick one of them — and it carries them as keys
// so the console can print them in the reader's language instead of echoing
// `provider_executed_tools` at them.
type capabilityAssignmentError struct {
	code         string
	capabilities []string
	err          error
}

func (e capabilityAssignmentError) Error() string { return e.err.Error() }
func (e capabilityAssignmentError) Unwrap() error { return e.err }

type egressProxyInputError struct{ id string }

func (e egressProxyInputError) Error() string {
	return fmt.Sprintf("Provider egress proxy %q is not available in this Runtime", e.id)
}

// adminCredentialInputError answers a rejected credential payload. Same division
// as adminProviderInputError: a refusal the operator can act on from the
// sentence alone stays code-less, and the one that needs a translated answer
// carries a stable code.
func adminCredentialInputError(writer http.ResponseWriter, err error) {
	var product claudeCredentialProductError
	if errors.As(err, &product) {
		adminBadRequestCode(writer, product.code, err.Error())
		return
	}
	adminBadRequest(writer, err.Error())
}

// adminProviderInputError answers a rejected provider payload. Most refusals
// are self-explanatory in context and stay code-less; the ones that are not
// carry a stable code so the console can localise them.
func adminProviderInputError(writer http.ResponseWriter, err error) {
	var proxy egressProxyInputError
	if errors.As(err, &proxy) {
		adminBadRequestCode(writer, "provider_egress_proxy_not_found", err.Error())
		return
	}
	var projectID bedrockProjectIDError
	if errors.As(err, &projectID) {
		adminBadRequestCode(writer, "bedrock_project_id_invalid", err.Error())
		return
	}
	var credentialMatch credentialMatchError
	if errors.As(err, &credentialMatch) {
		adminBadRequestFields(writer, credentialMatch.code, err.Error(), credentialMatch.fields)
		return
	}
	var capabilities capabilityAssignmentError
	if errors.As(err, &capabilities) {
		adminBadRequestFields(writer, capabilities.code, err.Error(), map[string]string{
			"capabilities": strings.Join(capabilities.capabilities, ","),
		})
		return
	}
	adminBadRequest(writer, err.Error())
}

func (r *Runtime) providerConnectionFromInput(
	request *http.Request,
	id string,
	input providerInput,
	currentProfile domain.ProviderProfileID,
	currentEgressProxyID string,
	createdAt time.Time,
	updatedAt time.Time,
) (domain.ProviderInstance, error) {
	if !implementedProviderType(input.Type) {
		return domain.ProviderInstance{}, errors.New("provider type is not implemented")
	}
	policy := providerEndpointPolicy(r.config)
	endpoint, err := safetransport.ValidateURL(input.BaseURL, policy)
	if err != nil {
		return domain.ProviderInstance{}, err
	}
	credential, err := r.store.GetCredential(request.Context(), input.CredentialID)
	if err != nil {
		return domain.ProviderInstance{}, errors.New("credential was not found")
	}
	audience, err := safetransport.AudienceWithPolicy(input.BaseURL, string(input.Type), policy)
	if err != nil {
		return domain.ProviderInstance{}, err
	}
	if credential.Type != input.Type {
		return domain.ProviderInstance{}, credentialMatchError{
			code: "credential_type_mismatch",
			fields: map[string]string{
				"credential_provider_type": string(credential.Type),
				"provider_type":            string(input.Type),
			},
			err: fmt.Errorf(
				"credential is for provider type %s, this provider is %s",
				credential.Type, input.Type,
			),
		}
	}
	// The audience seals the credential to the base URL it was encrypted for, so
	// a base URL edit after the credential was saved lands here rather than at
	// the upstream. Both origins go back as data: which one to change is the
	// operator's call, and they can only make it if they can see both.
	if credential.Audience != audience {
		return domain.ProviderInstance{}, credentialMatchError{
			code: "credential_base_url_mismatch",
			fields: map[string]string{
				"credential_base_url": credentialOrigin(credential.Audience, credential.Type),
				"provider_base_url":   credentialOrigin(audience, input.Type),
			},
			err: fmt.Errorf(
				"credential is bound to %s, this provider's base URL is %s",
				credentialOrigin(credential.Audience, credential.Type),
				credentialOrigin(audience, input.Type),
			),
		}
	}
	requestedProfile := input.ProfileID
	if requestedProfile == "" {
		requestedProfile = currentProfile
	}
	profile, ok := domain.ResolveProviderProfile(input.Type, requestedProfile)
	if !ok {
		return domain.ProviderInstance{}, errors.New("provider profile is not implemented")
	}
	if domain.IsWithheldProfile(profile.ProfileID) {
		return domain.ProviderInstance{}, errors.New("the selected capability implementation is not supported by this build")
	}
	if !offeredProfile(r.config.ProviderSubscriptions, profile.ProfileID) {
		return domain.ProviderInstance{}, subscriptionDisabledError(profile.AccessSurface)
	}
	if input.AccessSurface != "" && input.AccessSurface != profile.AccessSurface ||
		input.ProfileID != "" && input.ProfileID != profile.ProfileID ||
		input.CredentialScheme != "" && input.CredentialScheme != profile.CredentialScheme {
		return domain.ProviderInstance{}, errors.New("provider access surface, profile, or credential scheme is incompatible")
	}
	if credential.AccessSurface != profile.AccessSurface || credential.Scheme != profile.CredentialScheme {
		return domain.ProviderInstance{}, credentialMatchError{
			code: "credential_surface_mismatch",
			fields: map[string]string{
				"credential_access_surface": string(credential.AccessSurface),
				"provider_access_surface":   string(profile.AccessSurface),
			},
			err: fmt.Errorf(
				"credential is for access surface %s, this provider uses %s",
				credential.AccessSurface, profile.AccessSurface,
			),
		}
	}
	credentialEndpoint := credentialOrigin(credential.Audience, credential.Type)
	if !credential.UsagePolicyAcknowledgement.CurrentForProfileAtEndpoint(profile.ProfileID, credentialEndpoint) {
		if requirement, required := domain.UsagePolicyRequirementForProfile(profile.ProfileID, credentialEndpoint); required {
			return domain.ProviderInstance{}, credentialMatchError{
				code: "credential_usage_policy_acknowledgement_required",
				fields: map[string]string{
					"current_policy_revision": requirement.PolicyRevision,
					"documentation_url":       requirement.DocumentationURL,
				},
				err: errors.New("credential has not acknowledged the current usage policy revision"),
			}
		}
	}
	if err := validateCredentialProductRegion(credential.AccessSurface, credential.Type,
		credentialOrigin(credential.Audience, credential.Type)); err != nil {
		return domain.ProviderInstance{}, credentialMatchError{
			code:   "credential_region_mismatch",
			fields: map[string]string{"credential_access_surface": string(credential.AccessSurface)},
			err:    err,
		}
	}
	if profile.AccessSurface == domain.SurfaceBedrockMantle {
		if err := bedrockmantleprovider.ValidateEndpoint(endpoint); err != nil {
			return domain.ProviderInstance{}, err
		}
	}
	// `default` is the ID AWS lists for the account default project, and sending
	// it as a header is indistinguishable from sending none; normalising here
	// means one stored spelling for "the default" rather than two.
	bedrockProjectID := domain.NormalizeBedrockProjectID(input.BedrockProjectID)
	if err := domain.ValidateBedrockProjectID(bedrockProjectID); err != nil {
		return domain.ProviderInstance{}, bedrockProjectIDError{err}
	}
	if bedrockProjectID != "" && profile.AccessSurface != domain.SurfaceBedrockMantle {
		return domain.ProviderInstance{}, bedrockProjectIDError{
			errors.New("bedrock project id is only valid on the Bedrock Mantle access surface"),
		}
	}
	allowedBetas := domain.NormalizeAnthropicBetaTokens(input.AllowedAnthropicBetas)
	if err := domain.ValidateAnthropicBetaTokens(allowedBetas); err != nil {
		return domain.ProviderInstance{}, err
	}
	// Checked against the profile that would send them rather than against the
	// surface. The surface was too wide: Bedrock Mantle carries OpenAI chat and
	// responses profiles alongside its Anthropic one, so a connection anchored on
	// one of those used to store beta tokens it would never send. The console
	// already asked the narrower question — it is what ProfileSendsAnthropicBetas
	// answers — and having the two disagree is what put the rule in two places.
	if len(allowedBetas) > 0 && !domain.ProfileSendsAnthropicBetas(profile.ProfileID) {
		return domain.ProviderInstance{}, errors.New(
			"anthropic beta tokens are only valid on a connection whose implementation sends the anthropic-beta header")
	}
	egressProxyID := currentEgressProxyID
	if input.EgressProxyID.Present {
		egressProxyID = strings.TrimSpace(input.EgressProxyID.Value)
	}
	registry := r.providerEgress.Current()
	if _, available := registry.connector(egressProxyID); !available {
		return domain.ProviderInstance{}, egressProxyInputError{id: egressProxyID}
	}
	instance := domain.ProviderInstance{
		ID: id, Name: input.Name, Type: input.Type, BaseURL: input.BaseURL,
		APIVersion:            strings.TrimSpace(input.APIVersion),
		CredentialID:          input.CredentialID,
		AccessSurface:         profile.AccessSurface,
		ProfileID:             profile.ProfileID,
		CredentialScheme:      profile.CredentialScheme,
		BedrockProjectID:      bedrockProjectID,
		EgressProxyID:         egressProxyID,
		AllowedAnthropicBetas: allowedBetas,
		AllowedHosts:          []string{strings.ToLower(endpoint.Hostname())},
		MaxConcurrency:        input.MaxConcurrency,
		Enabled:               input.Enabled, CreatedAt: createdAt, UpdatedAt: updatedAt,
	}
	return instance, nil
}

func (r *Runtime) providerFromInput(
	request *http.Request,
	id string,
	input providerInput,
	currentProfile domain.ProviderProfileID,
	currentEgressProxyID string,
	currentEvidence domain.CapabilityEvidenceSet,
	currentBindings []domain.ProviderProfileBinding,
	createdAt time.Time,
	updatedAt time.Time,
) (domain.ProviderInstance, error) {
	instance, err := r.providerConnectionFromInput(request, id, input, currentProfile, currentEgressProxyID, createdAt, updatedAt)
	if err != nil {
		return domain.ProviderInstance{}, err
	}

	// One flat set in, one binding per profile that will serve part of it out.
	// The caller says what the connection should do; which profile does it is
	// read from the matrix, so the console, a script, and a restore all get the
	// same answer to a question none of them has to know how to ask.
	//
	// Omitting the field means "leave this alone", never "reset it". On an update
	// it resolves to what the connection already serves, so a rename-only PUT
	// keeps every binding and every narrowing the operator applied; resolving to
	// the profile's defaults instead dropped an OpenAI connection's media binding
	// and re-widened its chat capabilities, with a 200 and nothing said. Only a
	// create, which has nothing to preserve, starts from the defaults of the
	// profile the request named.
	requested := domain.DefaultProviderCapabilitiesForProfile(input.Type, instance.ProfileID)
	if len(currentBindings) > 0 {
		requested, _ = domain.BindingsCapabilitiesSummary(currentBindings)
	}
	if input.Capabilities != nil {
		requested = *input.Capabilities
	}
	assignment := domain.AssignConnectionCapabilities(input.Type, instance.ProfileID, requested)
	// Refused, not filtered. Intersecting the request with what the connection
	// can serve is the natural implementation and the wrong one: it stores a
	// connection that does less than was asked for, and nothing tells the caller
	// which capability went missing.
	if len(assignment.Unservable) > 0 {
		return domain.ProviderInstance{}, capabilityAssignmentError{
			code:         "capabilities_unservable",
			capabilities: assignment.Unservable,
			err: fmt.Errorf("this connection cannot serve %s",
				strings.Join(assignment.Unservable, ", ")),
		}
	}
	// Several profiles on this connection could serve it and the operator did not
	// say which. Choosing by table order would bind the connection to a protocol
	// nobody picked, so the request is refused and names the capability.
	if len(assignment.Ambiguous) > 0 {
		return domain.ProviderInstance{}, capabilityAssignmentError{
			code:         "capabilities_ambiguous",
			capabilities: assignment.Ambiguous,
			err: fmt.Errorf("more than one capability implementation on this connection can serve %s",
				strings.Join(assignment.Ambiguous, ", ")),
		}
	}
	// A token limit only exists where a profile declares one. Asking this
	// connection to hold one it has nowhere to put is refused rather than
	// dropped: the alternative stores a connection the caller believes is
	// bounded and nothing on it is. Model token specifications belong to the
	// Deployment, which declares them per model.
	if len(assignment.Unboundable) > 0 {
		return domain.ProviderInstance{}, capabilityAssignmentError{
			code:         "capabilities_limit_unavailable",
			capabilities: assignment.Unboundable,
			err: fmt.Errorf("no capability implementation on this connection bounds %s",
				strings.Join(assignment.Unboundable, ", ")),
		}
	}
	// Asked for a larger bound than the profile that would hold it allows. Its
	// own refusal, because the fix is a smaller number rather than a dropped
	// field, and "cannot serve maximum context tokens" describes neither.
	if len(assignment.Exceeded) > 0 {
		return domain.ProviderInstance{}, capabilityAssignmentError{
			code:         "capabilities_limit_too_large",
			capabilities: assignment.Exceeded,
			err: fmt.Errorf("this connection cannot bound %s that high",
				strings.Join(assignment.Exceeded, ", ")),
		}
	}
	if len(assignment.Assignments) == 0 {
		return domain.ProviderInstance{}, errors.New("provider must declare at least one operation capability")
	}
	// The caller named an implementation and none of the enabled capabilities
	// land on it. Refused rather than quietly re-pointed: the connection's
	// profile projection is taken from the first binding below, so accepting it
	// would answer 201 with a profile_id the caller did not ask for — the same
	// silent substitution the ambiguity check above exists to prevent.
	if input.ProfileID != "" && !slices.ContainsFunc(assignment.Assignments,
		func(a domain.ProfileCapabilityAssignment) bool { return a.ProfileID == input.ProfileID }) {
		return domain.ProviderInstance{}, errors.New("the selected capability implementation serves none of the enabled capabilities")
	}
	instance.Bindings = make([]domain.ProviderProfileBinding, 0, len(assignment.Assignments))
	for _, assigned := range assignment.Assignments {
		bound, ok := domain.ResolveProviderProfile(input.Type, assigned.ProfileID)
		if !ok {
			return domain.ProviderInstance{}, errors.New("provider binding profile is not implemented")
		}
		if domain.IsWithheldProfile(assigned.ProfileID) {
			return domain.ProviderInstance{}, errors.New("a selected capability implementation is not supported by this build")
		}
		if !offeredProfile(r.config.ProviderSubscriptions, assigned.ProfileID) {
			return domain.ProviderInstance{}, subscriptionDisabledError(bound.AccessSurface)
		}
		binding := domain.ProviderProfileBinding{
			ID:               domain.DefaultProviderProfileBindingID(id, assigned.ProfileID),
			ProviderID:       id,
			ProfileID:        assigned.ProfileID,
			AccessSurface:    bound.AccessSurface,
			CredentialScheme: bound.CredentialScheme,
			Capabilities:     assigned.Capabilities,
			// A binding exists because it carries capabilities, so it is enabled
			// even when the connection is not. Tying it to the connection's own flag
			// would empty the stored capability summary the moment an operator
			// disables a connection — and the form reads that summary back, so
			// re-enabling would come up with nothing ticked.
			Enabled: true,
		}
		if binding.CredentialScheme != instance.CredentialScheme || binding.AccessSurface != instance.AccessSurface {
			return domain.ProviderInstance{}, errors.New("provider binding credential profile does not match connection")
		}
		// A bound the operator already narrowed survives an edit that says nothing
		// about it. The console sends zero for both limits — it has no field for
		// them — so without this, disabling and re-enabling a connection widened a
		// Titan Embed binding from a chosen 4096 back to the profile's full 8192,
		// removing a routing guard nobody asked to remove.
		binding.Capabilities.MaxContextTokens = retainedLimit(
			requested.MaxContextTokens, binding.Capabilities.MaxContextTokens,
			storedBindingLimits(currentBindings, binding.ID, assigned.ProfileID).MaxContextTokens)
		binding.Capabilities.MaxOutputTokens = retainedLimit(
			requested.MaxOutputTokens, binding.Capabilities.MaxOutputTokens,
			storedBindingLimits(currentBindings, binding.ID, assigned.ProfileID).MaxOutputTokens)
		binding.CapabilityEvidence = preserveCapabilityEvidence(
			binding.Capabilities, previousBindingEvidence(currentBindings, binding.ID, assigned.ProfileID, currentEvidence),
		)
		instance.Bindings = append(instance.Bindings, binding)
	}
	primary := instance.Bindings[0]
	instance.ProfileID, instance.AccessSurface, instance.CredentialScheme = primary.ProfileID, primary.AccessSurface, primary.CredentialScheme
	instance.Capabilities, instance.CapabilityEvidence = domain.BindingsCapabilitiesSummary(instance.Bindings)
	return instance, instance.Validate()
}

// retainedLimit keeps a narrower bound the connection already carried when the
// request does not speak about it. A request that names a value wins, and a
// binding that did not exist before keeps what the assignment gave it.
func retainedLimit(requested, assigned, stored int64) int64 {
	if requested > 0 || stored <= 0 {
		return assigned
	}
	if assigned > 0 && stored > assigned {
		return assigned
	}
	return stored
}

// storedBindingLimits is what this binding carried before the edit, if it
// existed. A binding being added now has nothing to retain.
func storedBindingLimits(
	current []domain.ProviderProfileBinding,
	bindingID string,
	profileID domain.ProviderProfileID,
) domain.ProviderCapabilities {
	for _, binding := range current {
		if binding.ID == bindingID && binding.ProfileID == profileID {
			return binding.Capabilities
		}
	}
	return domain.ProviderCapabilities{}
}

// previousBindingEvidence finds what was already known about this binding's
// capabilities, so a detection result survives an unrelated edit.
//
// The fallback to the connection's own evidence covers the record written before
// bindings existed, whose evidence lives on the instance: without it, editing
// such a connection would demote every verified capability back to declared.
func previousBindingEvidence(
	current []domain.ProviderProfileBinding,
	bindingID string,
	profileID domain.ProviderProfileID,
	instanceEvidence domain.CapabilityEvidenceSet,
) domain.CapabilityEvidenceSet {
	for _, binding := range current {
		if binding.ID == bindingID && binding.ProfileID == profileID {
			return binding.CapabilityEvidence
		}
	}
	if len(current) == 0 {
		return instanceEvidence
	}
	return nil
}

func preserveCapabilityEvidence(capabilities domain.ProviderCapabilities, current domain.CapabilityEvidenceSet) domain.CapabilityEvidenceSet {
	evidence := domain.EvidenceForCapabilities(capabilities, domain.EvidenceDeclared)
	for name, value := range evidence {
		if value == domain.EvidenceUnsupported {
			continue
		}
		if previous := current[name]; previous != "" && previous != domain.EvidenceUnsupported {
			evidence[name] = previous
		}
	}
	return evidence
}

func (input routeInput) route(id string, createdAt, updatedAt time.Time) domain.Route {
	return domain.Route{
		ID: id, PublicModel: input.PublicModel, DeploymentID: input.DeploymentID,
		Priority: input.Priority,
		Strategy: input.Strategy, Enabled: input.Enabled, CreatedAt: createdAt, UpdatedAt: updatedAt,
	}
}

type routeTargetError struct {
	code, message string
}

func (e routeTargetError) Error() string { return e.message }

func adminRouteValidationError(writer http.ResponseWriter, err error) {
	var target routeTargetError
	if errors.As(err, &target) {
		adminBadRequestCode(writer, target.code, target.message)
		return
	}
	adminBadRequest(writer, err.Error())
}

func (r *Runtime) validateAdminRoute(request *http.Request, candidate domain.Route, replacingID string) error {
	deployment, err := r.store.GetDeployment(request.Context(), candidate.DeploymentID)
	if err != nil && !errors.Is(err, boltstore.ErrNotFound) {
		return routeTargetError{"route_deployment_unavailable", "route deployment is unavailable"}
	}
	if err != nil || deployment.DeletedAt != nil {
		return routeTargetError{"route_deployment_missing", "route deployment no longer exists; select another deployment"}
	}
	if candidate.Enabled && !deployment.Enabled {
		return routeTargetError{"route_deployment_disabled", "test and enable the deployment before enabling this route"}
	}
	instance, err := r.store.GetProvider(request.Context(), deployment.ProviderID)
	if err != nil && !errors.Is(err, boltstore.ErrNotFound) {
		return routeTargetError{"route_provider_unavailable", "route deployment provider is unavailable"}
	}
	if err != nil || instance.DeletedAt != nil {
		return routeTargetError{"route_provider_missing", "route provider no longer exists; select another deployment"}
	}
	if candidate.Enabled && !instance.Enabled {
		return routeTargetError{"route_provider_disabled", "enable the provider connection before enabling this route"}
	}
	if err := bedrockprovider.ValidateProfileModel(instance.ProfileID, deployment.ProviderModel); err != nil {
		return err
	}
	routes, err := r.store.ListRoutes(request.Context())
	if err != nil {
		return errors.New("routes are unavailable")
	}
	for _, route := range routes {
		if route.ID == replacingID || route.DeletedAt != nil || !route.Enabled ||
			!candidate.Enabled || route.PublicModel != candidate.PublicModel {
			continue
		}
		if err := validateEnabledRoutePeer(candidate, route); err != nil {
			return err
		}
	}
	return nil
}

// Routes in the same enabled alias group share a strategy. A repeated
// deployment would retry the same target under a distinct circuit breaker.
func validateEnabledRoutePeer(candidate, peer domain.Route) error {
	if peer.DeploymentID == candidate.DeploymentID {
		return errors.New("another enabled route already points this public model at the same deployment")
	}
	strategy := func(route domain.Route) string {
		if route.Strategy == "" {
			return "ordered"
		}
		return route.Strategy
	}
	if strategy(candidate) != strategy(peer) {
		return errors.New("all enabled routes for a public model must use the same strategy")
	}
	return nil
}

func (r *Runtime) validateCredentialReferences(
	request *http.Request,
	credential domain.Credential,
) error {
	instances, err := r.store.ListProviders(request.Context())
	if err != nil {
		return errors.New("providers are unavailable")
	}
	for _, instance := range instances {
		if instance.CredentialID != credential.ID || instance.DeletedAt != nil {
			continue
		}
		audience, err := safetransport.AudienceWithPolicy(instance.BaseURL, string(instance.Type), providerEndpointPolicy(r.config))
		// A rotation can move the credential along two axes, and naming the wrong
		// one is worse than naming neither: a type change reports two identical
		// endpoints and sends the operator to correct a base URL that is already
		// right.
		if instance.Type != credential.Type {
			return credentialMatchError{
				code: "credential_type_in_use",
				fields: map[string]string{
					"credential_provider_type": string(credential.Type),
					"provider_provider_type":   string(instance.Type),
					"provider_name":            instance.Name,
				},
				err: fmt.Errorf(
					"provider %q uses this credential as provider type %s, which this rotation would change to %s",
					instance.Name, instance.Type, credential.Type,
				),
			}
		}
		if err != nil || audience != credential.Audience {
			return credentialMatchError{
				code: "credential_endpoint_in_use",
				fields: map[string]string{
					"credential_base_url": credentialOrigin(credential.Audience, credential.Type),
					"provider_base_url":   credentialOrigin(audience, instance.Type),
					"provider_name":       instance.Name,
				},
				err: fmt.Errorf(
					"provider %q uses this credential at %s, which this rotation would move to %s",
					instance.Name, credentialOrigin(audience, instance.Type),
					credentialOrigin(credential.Audience, credential.Type),
				),
			}
		}
		// The third axis. A credential is sealed against one access surface and
		// one scheme as much as against a type and an endpoint, and the registry
		// refuses to load at all when a binding disagrees with the credential it
		// was issued for — not by withholding that provider, but by failing the
		// whole load. Checking only type and audience here let a rotation move a
		// credential onto a surface no binding uses and take the data plane down
		// with it, so the surface is compared against every binding that would
		// have to accept the rotated credential.
		for _, binding := range providerCredentialProfiles(instance) {
			if binding.AccessSurface == credential.AccessSurface && binding.CredentialScheme == credential.Scheme {
				continue
			}
			return credentialMatchError{
				code: "credential_surface_in_use",
				fields: map[string]string{
					"credential_access_surface": string(credential.AccessSurface),
					"provider_access_surface":   string(binding.AccessSurface),
					"provider_name":             instance.Name,
				},
				err: fmt.Errorf(
					"provider %q uses this credential on access surface %s, which this rotation would change to %s",
					instance.Name, binding.AccessSurface, credential.AccessSurface,
				),
			}
		}
	}
	return nil
}

// providerCredentialProfiles answers the (surface, scheme) pairs a connection
// would present the credential with. Bindings are the authority — the
// instance's own fields are a projection of the first one — but a record
// written before bindings existed has none, and its projection is then the only
// declaration there is.
func providerCredentialProfiles(instance domain.ProviderInstance) []domain.ProviderProfileBinding {
	if len(instance.Bindings) > 0 {
		return instance.Bindings
	}
	return []domain.ProviderProfileBinding{{
		AccessSurface:    instance.AccessSurface,
		CredentialScheme: instance.CredentialScheme,
	}}
}

func (r *Runtime) validateProviderCanDeactivate(
	request *http.Request,
	providerID string,
	willBeEnabled bool,
) error {
	if willBeEnabled {
		return nil
	}
	deployments, err := r.store.ListDeployments(request.Context())
	if err != nil {
		return errors.New("deployments are unavailable")
	}
	for _, deployment := range deployments {
		if deployment.ProviderID == providerID && deployment.Enabled && deployment.DeletedAt == nil {
			return errors.New("disable or delete the provider's active deployments first")
		}
	}
	return nil
}

// validateAliasKeepsServingProjects refuses a route mutation that would leave a
// live Project allowing a public model alias nothing serves.
//
// Project writes already reject an unknown alias, on the stated grounds that an
// alias with no route only fails at request time and does so silently. The
// reverse direction had no such check, so referential integrity held in one
// direction only: deleting the last route for an alias — or renaming it, which
// removes the old alias just as effectively — left the Project authorizing
// something that could only ever answer 404. Worse, the Project then could not be
// saved at all, because its own validator rejects the alias it already holds, so
// an unrelated edit to its budget or CIDRs was blocked until someone noticed why.
//
// replacementAlias is what the route will serve after the mutation, empty for a
// delete. The rule reads the same way as validateProjectReferences: a route
// exists if it is not a tombstone, disabled or not, because a disabled route is
// a deliberate maintenance state the console shows as unavailable.
//
// The caller must hold adminProjectMu as well as adminTopologyMu. Checking
// without it would only narrow the race the review described: Project validation
// sees the route, the route is deleted concurrently, the Project commits.
func (r *Runtime) validateAliasKeepsServingProjects(
	request *http.Request,
	route domain.Route,
	replacementAlias string,
) error {
	if route.PublicModel == replacementAlias {
		return nil
	}
	routes, err := r.store.ListRoutes(request.Context())
	if err != nil {
		return errors.New("routes are unavailable")
	}
	for _, other := range routes {
		if other.ID == route.ID || other.DeletedAt != nil {
			continue
		}
		if other.PublicModel == route.PublicModel {
			// The alias keeps a route, so this is a capacity change.
			return nil
		}
	}
	projects, err := r.store.ListProjects(request.Context())
	if err != nil {
		return errors.New("projects are unavailable")
	}
	for _, project := range projects {
		if project.DeletedAt != nil {
			continue
		}
		if slices.Contains(project.AllowedModels, route.PublicModel) {
			return fmt.Errorf(
				"this is the last route for model alias %q; remove it from project %q's allowed models first",
				route.PublicModel, project.Name,
			)
		}
	}
	return nil
}

// validateBindingsCanDeactivate is the same rule one level down, and it was the
// level that had no rule at all.
//
// Provider and Deployment both refuse to leave service while something
// downstream still names them. A Profile Binding did not: because bindings are
// replaced wholesale on update and each one's Enabled comes straight from the
// request, switching off — or simply omitting — a binding that an enabled
// deployment is bound to was accepted. The Provider record stayed valid, since
// domain validation only requires *some* enabled binding, so the write
// committed and left a deployment pointing at a binding that produces no
// adapter.
//
// The registry no longer treats that as fatal, so it can no longer brick the
// data directory. This is still the right answer for a deliberate edit: the
// operator gets told which deployment is in the way instead of watching an
// alias quietly stop answering.
func (r *Runtime) validateBindingsCanDeactivate(
	request *http.Request,
	instance domain.ProviderInstance,
) error {
	deployments, err := r.store.ListDeployments(request.Context())
	if err != nil {
		return errors.New("deployments are unavailable")
	}
	enabled := make(map[string]bool)
	for _, binding := range instance.EffectiveProfileBindings() {
		if binding.Enabled {
			enabled[binding.ID] = true
		}
	}
	for _, deployment := range deployments {
		if deployment.ProviderID != instance.ID || !deployment.Enabled || deployment.DeletedAt != nil {
			continue
		}
		// Resolved exactly the way the registry resolves it, so the check and the
		// thing it is protecting cannot disagree about which binding a deployment
		// runs on.
		bindingID := deployment.BindingID
		if bindingID == "" {
			bindingID = matchingBindingID(instance, deployment.ProfileID)
		}
		if !enabled[bindingID] {
			return fmt.Errorf(
				"model deployment %q runs on this capability interface; disable or delete it before switching the interface off",
				deployment.Name,
			)
		}
	}
	return nil
}

// credentialOrigin recovers the base URL an audience seals a credential to. The
// audience is that origin with the provider type appended, and the type is what
// the reader already knows; the origin is the part they can act on.
func credentialOrigin(audience string, providerType domain.ProviderType) string {
	return strings.TrimSuffix(audience, ":"+string(providerType))
}

// implementedProviderType asks the profile table, which is the same source the
// console's metadata endpoint enumerates. Keeping a switch here meant the two
// could disagree, and they did.
func implementedProviderType(value domain.ProviderType) bool {
	return domain.IsRegisteredProviderType(value)
}

func credentialViewFrom(item domain.Credential) credentialView {
	origin := credentialOrigin(item.Audience, item.Type)
	identity, _ := domain.IdentityForSurface(item.AccessSurface)
	profile, _ := domain.ResolveCredentialProfile(item.Type, item.AccessSurface, item.Scheme)
	// A fixed-region surface is its own answer; a by-endpoint one is read from
	// the endpoint the credential is sealed to, and an endpoint the upstream does
	// not publish leaves it empty rather than guessed.
	region, _ := domain.RegionForEndpoint(item.AccessSurface, origin)
	return credentialView{
		ID: item.ID, Name: item.Name, Type: item.Type,
		AccessSurface: item.AccessSurface, Scheme: item.Scheme,
		BoundBaseURL:     origin,
		OfferingID:       identity.Offering,
		RegionID:         region,
		SecretConfigured: len(item.Ciphertext) > 0, KeyVersion: item.KeyVersion,
		ExpiresAt:                  item.ExpiresAt,
		UsagePolicyAcknowledgement: item.UsagePolicyAcknowledgement,
		UsagePolicyCurrent:         item.UsagePolicyAcknowledgement.CurrentForProfileAtEndpoint(profile.ProfileID, origin),
		Revision:                   item.Revision,
	}
}

func adminConfigurationError(writer http.ResponseWriter, err error) {
	writeJSON(writer, http.StatusConflict, map[string]string{
		"error": "configuration could not be activated",
	})
}
