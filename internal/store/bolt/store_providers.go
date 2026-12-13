package bolt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/akz142857/Halro/internal/domain"
)

func migrateProviderProfileBindings(tx *Tx, step func(string) error) error {
	if err := migrationStep(step, "before_migrate_provider_profile_bindings"); err != nil {
		return err
	}
	providers, deployments := tx.Bucket(bucketProviders), tx.Bucket(bucketDeployments)
	if providers == nil || deployments == nil {
		return errors.New("provider profile binding migration buckets are missing")
	}
	providerByID := make(map[string]domain.ProviderInstance)
	if err := rewriteBucket(providers, func(raw []byte) ([]byte, error) {
		var instance domain.ProviderInstance
		if err := json.Unmarshal(raw, &instance); err != nil {
			return nil, err
		}
		normalizeProviderBindings(&instance)
		providerByID[instance.ID] = instance
		return json.Marshal(instance)
	}); err != nil {
		return fmt.Errorf("migrate provider profile bindings: %w", err)
	}
	if err := rewriteBucket(deployments, func(raw []byte) ([]byte, error) {
		var deployment domain.Deployment
		if err := json.Unmarshal(raw, &deployment); err != nil {
			return nil, err
		}
		if instance, ok := providerByID[deployment.ProviderID]; ok {
			normalizeDeploymentBinding(&deployment, instance)
		}
		return json.Marshal(deployment)
	}); err != nil {
		return fmt.Errorf("migrate deployment profile bindings: %w", err)
	}
	return migrationStep(step, "after_migrate_provider_profile_bindings")
}

func migrateProviderProfiles(tx *Tx, step func(string) error) error {
	if err := migrationStep(step, "before_migrate_provider_profiles"); err != nil {
		return err
	}
	credentials := tx.Bucket(bucketCredentials)
	providers := tx.Bucket(bucketProviders)
	deployments := tx.Bucket(bucketDeployments)
	if credentials == nil || providers == nil || deployments == nil {
		return errors.New("provider profile migration buckets are missing")
	}
	if err := rewriteBucket(credentials, func(raw []byte) ([]byte, error) {
		var credential domain.Credential
		if err := json.Unmarshal(raw, &credential); err != nil {
			return nil, err
		}
		normalizeCredentialProfile(&credential)
		return json.Marshal(credential)
	}); err != nil {
		return fmt.Errorf("migrate credential profiles: %w", err)
	}
	providerByID := make(map[string]domain.ProviderInstance)
	if err := rewriteBucket(providers, func(raw []byte) ([]byte, error) {
		var instance domain.ProviderInstance
		if err := json.Unmarshal(raw, &instance); err != nil {
			return nil, err
		}
		normalizeProviderProfile(&instance, legacyCapabilityEvidence)
		providerByID[instance.ID] = instance
		return json.Marshal(instance)
	}); err != nil {
		return fmt.Errorf("migrate provider profiles: %w", err)
	}
	if err := rewriteBucket(deployments, func(raw []byte) ([]byte, error) {
		var deployment domain.Deployment
		if err := json.Unmarshal(raw, &deployment); err != nil {
			return nil, err
		}
		instance, ok := providerByID[deployment.ProviderID]
		if !ok {
			// Earlier migration fixtures and damaged legacy databases can contain
			// orphan deployments. Profile migration must remain atomic and must not
			// invent an access surface without a provider. Runtime topology checks
			// continue to reject these records if they are used.
			return raw, nil
		}
		normalizeDeploymentProfile(&deployment, instance, legacyCapabilityEvidence)
		return json.Marshal(deployment)
	}); err != nil {
		return fmt.Errorf("migrate deployment profiles: %w", err)
	}
	return migrationStep(step, "after_migrate_provider_profiles")
}

func normalizeCredentialProfile(credential *domain.Credential) {
	profile, ok := domain.DefaultProviderProfile(credential.Type)
	if !ok {
		return
	}
	if credential.AccessSurface == "" {
		credential.AccessSurface = profile.AccessSurface
	}
	if credential.Scheme == "" {
		credential.Scheme = profile.CredentialScheme
	}
}

func normalizeProviderProfile(instance *domain.ProviderInstance, evidence domain.CapabilityEvidence) {
	legacyProfile := instance.AccessSurface == "" && instance.ProfileID == "" && instance.CredentialScheme == ""
	profile, ok := domain.DefaultProviderProfile(instance.Type)
	if !ok {
		return
	}
	if instance.AccessSurface == "" {
		instance.AccessSurface = profile.AccessSurface
	}
	if instance.ProfileID == "" {
		instance.ProfileID = profile.ProfileID
	}
	if instance.CredentialScheme == "" {
		instance.CredentialScheme = profile.CredentialScheme
	}
	if legacyProfile && !instance.Capabilities.Chat && !instance.Capabilities.Embeddings {
		instance.Capabilities = domain.DefaultProviderCapabilities(instance.Type)
	}
	if instance.ProfileID == domain.ProfileBedrockConverseText {
		instance.Capabilities.DeveloperRole = false
	}
	if len(instance.CapabilityEvidence) == 0 {
		instance.CapabilityEvidence = domain.EvidenceForCapabilities(instance.Capabilities, evidence)
	}
	normalizeProviderBindings(instance)
}

func normalizeProviderBindings(instance *domain.ProviderInstance) {
	if len(instance.Bindings) == 0 && instance.ProfileID != "" {
		instance.Bindings = []domain.ProviderProfileBinding{{
			ID: domain.DefaultProviderProfileBindingID(instance.ID, instance.ProfileID), ProviderID: instance.ID,
			ProfileID: instance.ProfileID, AccessSurface: instance.AccessSurface,
			CredentialScheme: instance.CredentialScheme, Capabilities: instance.Capabilities,
			CapabilityEvidence: instance.CapabilityEvidence.Clone(), Enabled: instance.Enabled,
		}}
	}
	if len(instance.Bindings) != 0 {
		instance.Capabilities, instance.CapabilityEvidence = domain.BindingsCapabilitiesSummary(instance.Bindings)
	}
}

func (s *Store) PutCredential(ctx context.Context, credential domain.Credential, expectedRevision uint64, intent *domain.AdminAuditIntent) (domain.Credential, error) {
	normalizeCredentialProfile(&credential)
	if err := credential.Validate(); err != nil {
		return domain.Credential{}, err
	}
	if err := ctx.Err(); err != nil {
		return domain.Credential{}, err
	}
	err := s.updateContext(ctx, func(tx *Tx) error {
		bucket := tx.Bucket(bucketCredentials)
		if err := putVersioned(bucket, credential.ID, expectedRevision, &credential); err != nil {
			return err
		}
		return putAdminAuditIntentTx(tx, intent)
	})
	return credential, err
}

func (s *Store) GetCredential(ctx context.Context, id string) (domain.Credential, error) {
	var credential domain.Credential
	err := s.getJSON(ctx, bucketCredentials, id, &credential)
	return credential, err
}

func (s *Store) ListCredentials(ctx context.Context) ([]domain.Credential, error) {
	var credentials []domain.Credential
	err := s.listJSON(ctx, bucketCredentials, func(raw []byte) error {
		var credential domain.Credential
		if err := json.Unmarshal(raw, &credential); err != nil {
			return err
		}
		credentials = append(credentials, credential)
		return nil
	})
	sort.Slice(credentials, func(i, j int) bool { return credentials[i].ID < credentials[j].ID })
	return credentials, err
}

func (s *Store) DeleteCredential(ctx context.Context, id string, expectedRevision uint64, intent *domain.AdminAuditIntent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" || expectedRevision == 0 {
		return errors.New("credential id and expected revision are required")
	}
	return s.updateContext(ctx, func(tx *Tx) error {
		bucket := tx.Bucket(bucketCredentials)
		raw := bucket.Get([]byte(id))
		if raw == nil {
			return ErrNotFound
		}
		var header struct {
			Revision uint64 `json:"revision"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return err
		}
		if header.Revision != expectedRevision {
			return ErrRevisionConflict
		}
		if err := ensureCredentialUnreferenced(tx, id); err != nil {
			return err
		}
		if err := bucket.Delete([]byte(id)); err != nil {
			return err
		}
		return putAdminAuditIntentTx(tx, intent)
	})
}

func (s *Store) PutProvider(ctx context.Context, provider domain.ProviderInstance, expectedRevision uint64, intent *domain.AdminAuditIntent) (domain.ProviderInstance, error) {
	if err := provider.Validate(); err != nil {
		return domain.ProviderInstance{}, err
	}
	if err := ctx.Err(); err != nil {
		return domain.ProviderInstance{}, err
	}
	err := s.updateContext(ctx, func(tx *Tx) error {
		rawCredential := tx.Bucket(bucketCredentials).Get([]byte(provider.CredentialID))
		if rawCredential == nil {
			return fmt.Errorf("credential %q: %w", provider.CredentialID, ErrNotFound)
		}
		var credential domain.Credential
		if err := json.Unmarshal(rawCredential, &credential); err != nil {
			return fmt.Errorf("decode credential %q: %w", provider.CredentialID, err)
		}
		normalizeCredentialProfile(&credential)
		if err := validateProviderCredentialProfile(provider, credential); err != nil {
			return err
		}
		if provider.EgressProxyID != "" {
			rawProxy := tx.Bucket(bucketProviderEgressProxies).Get([]byte(provider.EgressProxyID))
			if rawProxy == nil {
				return fmt.Errorf("Provider egress proxy %q: %w", provider.EgressProxyID, ErrNotFound)
			}
			var proxy domain.ProviderEgressProxy
			if err := json.Unmarshal(rawProxy, &proxy); err != nil {
				return fmt.Errorf("decode Provider egress proxy %q: %w", provider.EgressProxyID, err)
			}
			if proxy.DeletedAt != nil {
				return fmt.Errorf("Provider egress proxy %q: %w", provider.EgressProxyID, ErrNotFound)
			}
		}
		deployments := tx.Bucket(bucketDeployments)
		if err := deployments.ForEach(func(_, raw []byte) error {
			if raw == nil {
				return nil
			}
			var deployment domain.Deployment
			if err := json.Unmarshal(raw, &deployment); err != nil {
				return err
			}
			if deployment.ProviderID != provider.ID || deployment.DeletedAt != nil {
				return nil
			}
			if err := validateDeploymentProviderProfile(deployment, provider); err != nil {
				return fmt.Errorf("deployment %q would become incompatible: %w", deployment.ID, err)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := putVersioned(tx.Bucket(bucketProviders), provider.ID, expectedRevision, &provider); err != nil {
			return err
		}
		return putAdminAuditIntentTx(tx, intent)
	})
	return provider, err
}

func (s *Store) GetProvider(ctx context.Context, id string) (domain.ProviderInstance, error) {
	var provider domain.ProviderInstance
	err := s.getJSON(ctx, bucketProviders, id, &provider)
	if err == nil {
		normalizeProviderBindings(&provider)
	}
	return provider, err
}

func (s *Store) ListProviders(ctx context.Context) ([]domain.ProviderInstance, error) {
	var providers []domain.ProviderInstance
	err := s.listJSON(ctx, bucketProviders, func(raw []byte) error {
		var provider domain.ProviderInstance
		if err := json.Unmarshal(raw, &provider); err != nil {
			return err
		}
		normalizeProviderBindings(&provider)
		providers = append(providers, provider)
		return nil
	})
	sort.Slice(providers, func(i, j int) bool { return providers[i].ID < providers[j].ID })
	return providers, err
}

func validateProviderCredentialProfile(instance domain.ProviderInstance, credential domain.Credential) error {
	if credential.Type != instance.Type || credential.AccessSurface != instance.AccessSurface ||
		credential.Scheme != instance.CredentialScheme {
		return errors.New("provider credential profile is incompatible")
	}
	return nil
}

func providerCapabilitySubset(candidate, available domain.ProviderCapabilities) bool {
	return domain.ProviderCapabilitiesSubset(candidate, available)
}

func providerCapabilityLimitSubset(candidate, available int64) bool {
	if available == 0 {
		return candidate >= 0
	}
	return candidate > 0 && candidate <= available
}

func (s *Store) PutRoute(ctx context.Context, route domain.Route, expectedRevision uint64, intent *domain.AdminAuditIntent) (domain.Route, error) {
	if err := route.Validate(); err != nil {
		return domain.Route{}, err
	}
	if err := ctx.Err(); err != nil {
		return domain.Route{}, err
	}
	err := s.updateContext(ctx, func(tx *Tx) error {
		rawDeployment := tx.Bucket(bucketDeployments).Get([]byte(route.DeploymentID))
		if rawDeployment == nil {
			return fmt.Errorf("deployment %q: %w", route.DeploymentID, ErrNotFound)
		}
		// A live route may not reference a tombstoned deployment. The route's
		// own tombstone write is exempt: refusing it would make a route whose
		// deployment was removed first permanently undeletable.
		if route.DeletedAt == nil {
			var reference struct {
				DeletedAt *time.Time `json:"deleted_at,omitempty"`
			}
			if err := json.Unmarshal(rawDeployment, &reference); err != nil {
				return err
			}
			if reference.DeletedAt != nil {
				return fmt.Errorf("deployment %q: %w", route.DeploymentID, ErrNotFound)
			}
		}
		if err := putVersioned(tx.Bucket(bucketRoutes), route.ID, expectedRevision, &route); err != nil {
			return err
		}
		return putAdminAuditIntentTx(tx, intent)
	})
	return route, err
}

func (s *Store) GetRoute(ctx context.Context, id string) (domain.Route, error) {
	var route domain.Route
	err := s.getJSON(ctx, bucketRoutes, id, &route)
	return route, err
}

func (s *Store) ListRoutes(ctx context.Context) ([]domain.Route, error) {
	var routes []domain.Route
	err := s.listJSON(ctx, bucketRoutes, func(raw []byte) error {
		var route domain.Route
		if err := json.Unmarshal(raw, &route); err != nil {
			return err
		}
		routes = append(routes, route)
		return nil
	})
	sort.Slice(routes, func(i, j int) bool { return routes[i].ID < routes[j].ID })
	return routes, err
}

func ensureCredentialUnreferenced(tx *Tx, credentialID string) error {
	for _, bucketName := range [][]byte{bucketProviders, bucketAlertWebhooks, bucketProviderEgressProxies} {
		err := tx.Bucket(bucketName).ForEach(func(_, raw []byte) error {
			if raw == nil {
				return nil
			}
			var reference struct {
				CredentialID          string     `json:"credential_id"`
				BasicAuthCredentialID string     `json:"basic_auth_credential_id"`
				DeletedAt             *time.Time `json:"deleted_at,omitempty"`
			}
			if err := json.Unmarshal(raw, &reference); err != nil {
				return err
			}
			if (reference.CredentialID == credentialID || reference.BasicAuthCredentialID == credentialID) && reference.DeletedAt == nil {
				return ErrCredentialInUse
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PutProviderResource(ctx context.Context, resource domain.ProviderResource, expectedRevision uint64) (domain.ProviderResource, error) {
	return s.putProviderResource(ctx, resource, expectedRevision, false, nil)
}

// ReserveProviderFile checks both quotas in the transaction that records the
// upload reservation, including its byte count.
func (s *Store) ReserveProviderFile(ctx context.Context, resource domain.ProviderResource, expectedRevision uint64) (domain.ProviderResource, error) {
	if !resource.UnusedFileReservation() || resource.ObjectBytes < 0 {
		return domain.ProviderResource{}, errors.New("invalid file upload reservation")
	}
	return s.putProviderResource(ctx, resource, expectedRevision, true, nil)
}

// The price pin and dispatch belong to the same attempted call. The
// in_flight mutation forces confirmation of the complete transaction,
// including the pin. Only the owning writable store can do this.
func (s *Store) CanGroupInferenceDispatch() bool {
	s.journalMu.RLock()
	defer s.journalMu.RUnlock()
	return s.journal != nil && !s.replica && !s.publishing
}

// CommitInferenceDispatch publishes the reserved key's dispatch fence and
// the matching price pin in one transaction. Only the gateway holding the
// reservation can advance it. No provider call is allowed on any error.
func (s *Store) CommitInferenceDispatch(ctx context.Context, claim domain.ProviderResource, pin domain.PricePinIntent, sequence uint64, now time.Time) (domain.ProviderResource, error) {
	if err := ctx.Err(); err != nil {
		return domain.ProviderResource{}, err
	}
	if claim.Kind != domain.ResourceInferenceCall || claim.CreationStatus != "reserved" || claim.Revision == 0 ||
		claim.DeploymentID != pin.DeploymentID || claim.IdempotencyKeyHash == ([32]byte{}) || pin.State != domain.PricePinPrepared || sequence == 0 {
		return domain.ProviderResource{}, ErrIdempotencyConflict
	}
	claim.CreationStatus, claim.UpdatedAt = "in_flight", now
	return s.putProviderResource(ctx, claim, claim.Revision, false, func(tx *Tx) error {
		committed, err := commitPricePinTx(tx, pin.AttemptID, pin.SnapshotSHA256, sequence, now, true)
		if err != nil {
			return err
		}
		if committed.DeploymentID != claim.DeploymentID {
			return ErrIdempotencyConflict
		}
		return nil
	})
}

func (s *Store) putProviderResource(ctx context.Context, resource domain.ProviderResource, expectedRevision uint64, enforceFileQuota bool, commitPin func(*Tx) error) (domain.ProviderResource, error) {
	if err := resource.Validate(); err != nil {
		return domain.ProviderResource{}, err
	}
	write := func(fn func(*Tx) error) error {
		return s.updateContext(ctx, fn)
	}
	batched := resource.Kind == domain.ResourceInferenceCall && !s.replica && !s.publishing
	if batched {
		// Independent claims can share one frame. Each dispatch still waits
		// for that frame's quorum using its own caller's context.
		write = func(fn func(*Tx) error) error {
			phase := batchFollowup
			if expectedRevision == 0 {
				phase = batchClaim
			} else if resource.CreationStatus == "completed" {
				phase = batchCompletion
			}
			return s.enqueueBatch(ctx, fn, phase)
		}
	}
	stored := resource
	// In a batch, a lost race on the key or the revision is an expected
	// outcome, not a failure, so it is carried out of the callback rather than
	// returned from it. Returned, it would abort the shared transaction and
	// re-run every sibling claim once per loser (ADR 0012's first precondition)
	// — on exactly the concurrent-duplicate path the batch exists to speed up.
	// All conflict checks precede writes, so a loser leaves the transaction
	// untouched. Outside a batch the error can propagate directly.
	var conflict error
	lostRace := func(err error) error {
		if !batched {
			return err
		}
		conflict = err
		return nil
	}
	err := write(func(tx *Tx) error {
		stored, conflict = resource, nil
		// A new resource may only be created against live owners. Updates are
		// exempt: a batch keeps being polled and settled after its deployment is
		// tombstoned, and refusing the status write would strand the record.
		requireLive := expectedRevision == 0
		var queueLimit int64
		checkOwner := func(bucket []byte, id, kind string) error {
			raw := tx.Bucket(bucket).Get([]byte(id))
			if raw == nil {
				return errors.New("resource " + kind + " does not exist")
			}
			if !requireLive {
				return nil
			}
			var reference struct {
				MaxDeferredQueue int64      `json:"max_deferred_queue"`
				DeletedAt        *time.Time `json:"deleted_at,omitempty"`
			}
			if err := json.Unmarshal(raw, &reference); err != nil {
				return err
			}
			if resource.Kind == domain.ResourceDeferredResponse && bytes.Equal(bucket, bucketProjects) {
				queueLimit = domain.DeferredQueueLimit(reference.MaxDeferredQueue)
			}
			if reference.DeletedAt != nil {
				return errors.New("resource " + kind + " does not exist")
			}
			return nil
		}
		if err := checkOwner(bucketProjects, resource.ProjectID, "project"); err != nil {
			return err
		}
		if err := checkOwner(bucketProviders, resource.ProviderID, "provider"); err != nil {
			return err
		}
		if err := checkOwner(bucketDeployments, resource.DeploymentID, "deployment"); err != nil {
			return err
		}
		bucket := tx.Bucket(bucketProviderResources)
		keyed := resource.IdempotencyKeyHash != ([32]byte{})
		var indexKey []byte
		if keyed {
			indexKey = providerResourceIdemKey(resource.ProjectID, resource.Kind, resource.IdempotencyKeyHash)
		}
		if expectedRevision == 0 && keyed {
			// The index answers "is this key taken" with one Get. It used to be
			// a decode of every record in the bucket, inside this write
			// transaction — affordable while only files and batches carried
			// keys, and no longer so now that a synchronous inference call can.
			if holder := tx.Bucket(bucketProviderResourceIdem).Get(indexKey); holder != nil {
				if bucket.Get(holder) != nil {
					if resource.Kind == domain.ResourceDeferredResponse {
						return errors.Join(ErrAlreadyExists, domain.ErrDeferredDuplicate)
					}
					return lostRace(ErrAlreadyExists)
				}
				// The record the index names is gone, so the key is free. The
				// stale entry is about to be overwritten by this one.
			}
		}
		if queueLimit > 0 && !domain.DeferredTerminal(resource.Status) {
			// Deferred creates have a dedicated writer. No changes have been
			// made yet, so the visible state is the preceding committed ID.
			_, depth, err := s.readDeferred(ctx, tx, int64(tx.ID())-1, resource.ProjectID, false)
			if err != nil {
				return err
			}
			if depth >= queueLimit {
				return domain.ErrDeferredQueueFull
			}
		}
		if enforceFileQuota {
			var usage domain.ProviderFileUsage
			if err := bucket.ForEach(func(_, raw []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				var file domain.ProviderResource
				if err := json.Unmarshal(raw, &file); err != nil {
					return err
				}
				usage.Add(file, resource)
				return nil
			}); err != nil {
				return err
			}
			if err := usage.Check(resource.ObjectBytes); err != nil {
				return err
			}
		}
		if expectedRevision != 0 {
			// Check the revision and the immutable index tuple in one decode.
			// A lifecycle transition must never steal another record's key,
			// clear its own key, or write an unchanged index to every frame.
			raw := bucket.Get([]byte(resource.ID))
			if raw == nil {
				return ErrNotFound
			}
			var existing struct {
				Status             string                      `json:"status"`
				Revision           uint64                      `json:"revision"`
				ProjectID          string                      `json:"project_id"`
				Kind               domain.ProviderResourceKind `json:"kind"`
				IdempotencyKeyHash [32]byte                    `json:"idempotency_key_hash"`
				CreationStatus     string                      `json:"creation_status"`
				ReservedBy         string                      `json:"reserved_by"`
				DeploymentID       string                      `json:"deployment_id"`
				RequestFingerprint [32]byte                    `json:"request_fingerprint"`
			}
			if err := json.Unmarshal(raw, &existing); err != nil {
				return err
			}
			if existing.Revision != expectedRevision {
				return lostRace(ErrRevisionConflict)
			}
			if existing.ProjectID != resource.ProjectID || existing.Kind != resource.Kind || existing.IdempotencyKeyHash != resource.IdempotencyKeyHash {
				return lostRace(ErrIdempotencyConflict)
			}
			// Only creation can add to the queue. An update can move
			// between queued and running or finish a task, never revive it.
			if resource.Kind == domain.ResourceDeferredResponse && domain.DeferredTerminal(existing.Status) && !domain.DeferredTerminal(resource.Status) {
				return ErrRevisionConflict
			}
			if keyed && !bytes.Equal(tx.Bucket(bucketProviderResourceIdem).Get(indexKey), []byte(resource.ID)) {
				return lostRace(ErrIdempotencyConflict)
			}
			stored.Revision = expectedRevision + 1
			encoded, err := json.Marshal(&stored)
			if err != nil {
				return err
			}
			if commitPin != nil {
				if existing.CreationStatus != "reserved" || existing.ReservedBy != resource.ReservedBy || existing.DeploymentID != resource.DeploymentID ||
					existing.RequestFingerprint != resource.RequestFingerprint {
					return lostRace(ErrIdempotencyConflict)
				}
				// All expected conflicts above precede mutations. A failure
				// from here on must roll back both writes, even in a batch.
				if err := commitPin(tx); err != nil {
					return err
				}
			}
			return bucket.Put([]byte(resource.ID), encoded)
		}
		if err := putVersioned(bucket, resource.ID, expectedRevision, &stored); err != nil {
			if errors.Is(err, ErrAlreadyExists) || errors.Is(err, ErrRevisionConflict) {
				return lostRace(err)
			}
			return err
		}
		if !keyed {
			return nil
		}
		return tx.Bucket(bucketProviderResourceIdem).Put(indexKey, []byte(resource.ID))
	})
	if err == nil && conflict != nil {
		return resource, conflict
	}
	return stored, err
}

// providerResourceIdemKey is the index entry for one key's use within one
// Project and one kind. NUL separates the parts because neither a project ID
// nor a resource kind can contain one, so no two different triples can collide
// on the same entry.
func providerResourceIdemKey(projectID string, kind domain.ProviderResourceKind, keyHash [32]byte) []byte {
	key := make([]byte, 0, len(projectID)+len(kind)+len(keyHash)+2)
	key = append(key, projectID...)
	key = append(key, 0)
	key = append(key, kind...)
	key = append(key, 0)
	return append(key, keyHash[:]...)
}

func (s *Store) ProviderResource(ctx context.Context, projectID, id string) (domain.ProviderResource, error) {
	var resource domain.ProviderResource
	if err := s.getJSON(ctx, bucketProviderResources, id, &resource); err != nil {
		return resource, err
	}
	if resource.ProjectID != projectID {
		return domain.ProviderResource{}, ErrNotFound
	}
	return resource, nil
}

// ListProviderResources returns every persisted resource owner mapping. Backup
// uses this while holding the data-directory lock so it can include exactly
// the local objects referenced by the metadata snapshot and reject a missing
// object instead of publishing an incomplete archive.
func (s *Store) ListProviderResources(ctx context.Context) ([]domain.ProviderResource, error) {
	var resources []domain.ProviderResource
	err := s.listJSON(ctx, bucketProviderResources, func(raw []byte) error {
		var resource domain.ProviderResource
		if err := json.Unmarshal(raw, &resource); err != nil {
			return err
		}
		resources = append(resources, resource)
		return nil
	})
	return resources, err
}

// ProviderResourceByIdempotency answers whether a key has been used, and by
// what, in two Gets.
//
// Absence is reported as found=false rather than as an error, because the
// caller's next move depends on telling "this key is free" apart from "the
// store could not say" — and folding them into one error value is how a read
// failure becomes a second billed upstream call.
func (s *Store) ProviderResourceByIdempotency(ctx context.Context, projectID string, kind domain.ProviderResourceKind, keyHash [32]byte) (domain.ProviderResource, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.ProviderResource{}, false, err
	}
	var found domain.ProviderResource
	var exists bool
	err := s.view(func(tx *Tx) error {
		holder := tx.Bucket(bucketProviderResourceIdem).Get(providerResourceIdemKey(projectID, kind, keyHash))
		if holder == nil {
			return nil
		}
		raw := tx.Bucket(bucketProviderResources).Get(holder)
		if raw == nil {
			// The index outlived its record. The key is free; saying so is the
			// same answer a never-used key gets.
			return nil
		}
		var resource domain.ProviderResource
		if err := json.Unmarshal(raw, &resource); err != nil {
			return err
		}
		if resource.ProjectID != projectID || resource.Kind != kind || resource.IdempotencyKeyHash != keyHash {
			return errors.New("provider resource idempotency index names a record it does not match")
		}
		found, exists = resource, true
		return nil
	})
	if err != nil {
		return domain.ProviderResource{}, false, err
	}
	return found, exists, nil
}

func (s *Store) DeleteProviderResource(ctx context.Context, projectID, id string) error {
	return s.deleteProviderResource(ctx, projectID, id, 0)
}

// ReleaseInferenceReservation cannot remove a successor that reclaimed the
// same ID, or a dispatch whose transition committed before confirmation failed.
func (s *Store) ReleaseInferenceReservation(ctx context.Context, projectID, id string, revision uint64) error {
	if revision == 0 {
		return ErrRevisionConflict
	}
	return s.deleteProviderResource(ctx, projectID, id, revision)
}

func (s *Store) deleteProviderResource(ctx context.Context, projectID, id string, revision uint64) error {
	var conflict error
	remove := func(tx *Tx) error {
		conflict = nil
		bucket := tx.Bucket(bucketProviderResources)
		raw := bucket.Get([]byte(id))
		if raw == nil {
			conflict = ErrNotFound
			return nil
		}
		var resource domain.ProviderResource
		if err := json.Unmarshal(raw, &resource); err != nil {
			return err
		}
		if resource.ProjectID != projectID {
			conflict = ErrNotFound
			return nil
		}
		if revision != 0 && (resource.Revision != revision || resource.Kind != domain.ResourceInferenceCall || resource.CreationStatus != "reserved") {
			conflict = ErrRevisionConflict
			return nil
		}
		if resource.IdempotencyKeyHash != ([32]byte{}) {
			indexKey := providerResourceIdemKey(resource.ProjectID, resource.Kind, resource.IdempotencyKeyHash)
			index := tx.Bucket(bucketProviderResourceIdem)
			// Only if it still names this record: a key reclaimed by a later
			// request points at that one, and deleting the entry here would
			// free a key that is in use.
			if holder := index.Get(indexKey); bytes.Equal(holder, []byte(id)) {
				if err := index.Delete(indexKey); err != nil {
					return err
				}
			}
		}
		return bucket.Delete([]byte(id))
	}
	// Only unused inference reservations participate in shared cleanup.
	// Conflicts precede both deletes. Any storage fault rolls back both.
	var err error
	if revision != 0 {
		err = s.cleanupMetadata(ctx, remove)
	} else {
		err = s.updateContext(ctx, remove)
	}
	if err != nil {
		return err
	}
	return conflict
}

// ProviderResourceRef identifies a single persisted ProviderResource record.
type ProviderResourceRef struct {
	ProjectID        string
	ID               string
	ExpectedRevision uint64
}

const providerResourceDeleteChunk = 500

// DeleteProviderResourcesBatch deletes multiple ProviderResource records and
// their matching idempotency index entries in chunked Bolt write transactions,
// avoiding one fsync per expired record during TTL reaping.
func (s *Store) DeleteProviderResourcesBatch(ctx context.Context, refs []ProviderResourceRef) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	deleted := 0
	for start := 0; start < len(refs); start += providerResourceDeleteChunk {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		end := min(start+providerResourceDeleteChunk, len(refs))
		chunk := refs[start:end]
		chunkDeleted := 0
		if err := s.updateContext(ctx, func(tx *Tx) error {
			bucket := tx.Bucket(bucketProviderResources)
			index := tx.Bucket(bucketProviderResourceIdem)
			for _, ref := range chunk {
				raw := bucket.Get([]byte(ref.ID))
				if raw == nil {
					continue
				}
				var resource domain.ProviderResource
				if err := json.Unmarshal(raw, &resource); err != nil {
					return err
				}
				if resource.ProjectID != ref.ProjectID || (ref.ExpectedRevision != 0 && resource.Revision != ref.ExpectedRevision) {
					continue
				}
				if resource.IdempotencyKeyHash != ([32]byte{}) {
					indexKey := providerResourceIdemKey(resource.ProjectID, resource.Kind, resource.IdempotencyKeyHash)
					if holder := index.Get(indexKey); bytes.Equal(holder, []byte(ref.ID)) {
						if err := index.Delete(indexKey); err != nil {
							return err
						}
					}
				}
				if err := bucket.Delete([]byte(ref.ID)); err != nil {
					return err
				}
				chunkDeleted++
			}
			return nil
		}); err != nil {
			return deleted, err
		}
		deleted += chunkDeleted
	}
	return deleted, nil
}

func (s *Store) ExpiredProviderResources(ctx context.Context, now time.Time) ([]domain.ProviderResource, error) {
	var expired []domain.ProviderResource
	err := s.view(func(tx *Tx) error {
		bucket := tx.Bucket(bucketProviderResources)
		cursor := bucket.Cursor()
		for key, raw := cursor.First(); key != nil; key, raw = cursor.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var resource domain.ProviderResource
			if err := json.Unmarshal(raw, &resource); err != nil {
				return err
			}
			if !resource.ExpiresAt.After(now) && resource.ExpiryReapable() {
				expired = append(expired, resource)
			}
		}
		return nil
	})
	return expired, err
}
