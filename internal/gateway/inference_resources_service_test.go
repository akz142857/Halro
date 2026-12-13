package gateway

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/auth"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/redaction"
	"github.com/akz142857/Halro/internal/semantic"
	"github.com/akz142857/Halro/internal/vault"
)

var errInferenceResourcesResourceNotFound = errors.New("inferenceResources resource not found")

type inferenceResourcesMemoryStore struct {
	mu                      sync.Mutex
	resources               map[string]domain.ProviderResource
	failCleanupPendingWrite bool
	failInFlightWrite       bool
	failOutcomeWrite        bool
	failIdempotencyLookup   bool
	failReservationWrite    bool
	failReservationDelete   bool
}

func newInferenceResourcesMemoryStore(resources ...domain.ProviderResource) *inferenceResourcesMemoryStore {
	store := &inferenceResourcesMemoryStore{resources: make(map[string]domain.ProviderResource)}
	for _, resource := range resources {
		store.resources[resource.ID] = resource
	}
	return store
}

func (s *inferenceResourcesMemoryStore) PutProviderResource(_ context.Context, resource domain.ProviderResource, expected uint64) (domain.ProviderResource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putProviderResource(resource, expected)
}

func (s *inferenceResourcesMemoryStore) ReserveProviderFile(_ context.Context, resource domain.ProviderResource, expected uint64) (domain.ProviderResource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var usage domain.ProviderFileUsage
	for _, stored := range s.resources {
		usage.Add(stored, resource)
	}
	if err := usage.Check(resource.ObjectBytes); err != nil {
		return domain.ProviderResource{}, err
	}
	return s.putProviderResource(resource, expected)
}

func (s *inferenceResourcesMemoryStore) putProviderResource(resource domain.ProviderResource, expected uint64) (domain.ProviderResource, error) {
	current, exists := s.resources[resource.ID]
	if s.failCleanupPendingWrite && resource.CleanupStatus == "pending" {
		s.failCleanupPendingWrite = false
		return domain.ProviderResource{}, errors.New("injected cleanup state write failure")
	}
	// Refuses the reservation itself, so the caller's refusal has to be told
	// apart from a key another request genuinely holds.
	if s.failReservationWrite && resource.CreationStatus == creationReserved {
		s.failReservationWrite = false
		return domain.ProviderResource{}, errors.New("injected reservation write failure")
	}
	// Stops a request between reserving the key and calling the provider, which
	// is the window a crash used to make unrecoverable.
	if s.failInFlightWrite && resource.CreationStatus == creationInFlight {
		s.failInFlightWrite = false
		return domain.ProviderResource{}, errors.New("injected in-flight state write failure")
	}
	// Leaves the record exactly as a crash during the provider call would: the
	// outcome was never recorded, so the stored state is still in_flight.
	if s.failOutcomeWrite && (resource.CreationStatus == creationUnknown || resource.CreationStatus == creationRetryableRefused) {
		s.failOutcomeWrite = false
		return domain.ProviderResource{}, errors.New("injected outcome write failure")
	}
	if exists && current.Revision != expected {
		return domain.ProviderResource{}, errors.New("revision conflict")
	}
	if !exists && expected != 0 {
		return domain.ProviderResource{}, errors.New("revision conflict")
	}
	if !exists {
		for _, existing := range s.resources {
			if resource.IdempotencyKeyHash != ([32]byte{}) && existing.ProjectID == resource.ProjectID && existing.Kind == resource.Kind && existing.IdempotencyKeyHash == resource.IdempotencyKeyHash {
				if resource.Kind == domain.ResourceDeferredResponse {
					return domain.ProviderResource{}, domain.ErrDeferredDuplicate
				}
				return domain.ProviderResource{}, errors.New("duplicate idempotency key")
			}
		}
	}
	resource.Revision = expected + 1
	s.resources[resource.ID] = resource
	return resource, nil
}

func (s *inferenceResourcesMemoryStore) ProviderResource(_ context.Context, projectID, id string) (domain.ProviderResource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resource, ok := s.resources[id]
	if !ok || resource.ProjectID != projectID {
		return domain.ProviderResource{}, errInferenceResourcesResourceNotFound
	}
	return resource, nil
}

func (s *inferenceResourcesMemoryStore) DeleteProviderResource(ctx context.Context, projectID, id string) error {
	return s.deleteProviderResource(ctx, projectID, id, 0)
}

// ReleaseInferenceReservation cannot remove a successor that reclaimed the
// same ID, or a dispatch whose transition committed before confirmation failed.
func (s *inferenceResourcesMemoryStore) ReleaseInferenceReservation(ctx context.Context, projectID, id string, revision uint64) error {
	if revision == 0 {
		return errors.New("reservation changed")
	}
	return s.deleteProviderResource(ctx, projectID, id, revision)
}

func (s *inferenceResourcesMemoryStore) deleteProviderResource(ctx context.Context, projectID, id string, revision uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Leaves an unused reservation behind exactly as a crash between reserving
	// the key and answering the caller would.
	if s.failReservationDelete {
		s.failReservationDelete = false
		return errors.New("injected reservation delete failure")
	}
	resource, ok := s.resources[id]
	if !ok || resource.ProjectID != projectID {
		return errInferenceResourcesResourceNotFound
	}
	if revision != 0 && (resource.Revision != revision || resource.Kind != domain.ResourceInferenceCall || resource.CreationStatus != "reserved") {
		return errors.New("reservation changed")
	}
	delete(s.resources, id)
	return nil
}

func (s *inferenceResourcesMemoryStore) ListProviderResources(_ context.Context) ([]domain.ProviderResource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.ProviderResource, 0, len(s.resources))
	for _, resource := range s.resources {
		out = append(out, resource)
	}
	return out, nil
}

func (s *inferenceResourcesMemoryStore) ProviderResourceByIdempotency(_ context.Context, projectID string, kind domain.ProviderResourceKind, hash [32]byte) (domain.ProviderResource, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failIdempotencyLookup {
		return domain.ProviderResource{}, false, errors.New("injected idempotency lookup failure")
	}
	for _, resource := range s.resources {
		if resource.ProjectID == projectID && resource.Kind == kind && resource.IdempotencyKeyHash == hash {
			return resource, true, nil
		}
	}
	return domain.ProviderResource{}, false, nil
}

// Counting through the listing keeps the fake honest about the two answers
// agreeing, which is the property the production store splits apart for cost.
func (s *inferenceResourcesMemoryStore) CountPendingDeferredResponses(ctx context.Context, projectID string) (int64, error) {
	pending, err := s.PendingDeferredResponses(ctx, projectID)
	if err != nil {
		return 0, err
	}
	return int64(len(pending)), nil
}

func (s *inferenceResourcesMemoryStore) PendingDeferredResponses(_ context.Context, projectID string) ([]domain.ProviderResource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pending []domain.ProviderResource
	for _, resource := range s.resources {
		if resource.Kind != domain.ResourceDeferredResponse {
			continue
		}
		if projectID != "" && resource.ProjectID != projectID {
			continue
		}
		if domain.DeferredTerminal(resource.Status) {
			continue
		}
		pending = append(pending, resource)
	}
	slices.SortFunc(pending, func(a, b domain.ProviderResource) int {
		return a.SubmittedAt.Compare(b.SubmittedAt)
	})
	return pending, nil
}

type inferenceResourcesAdapter struct {
	providerType  string
	fileCalls     int
	getFileCalls  int
	deleteCalls   int
	fileErr       error
	getFileErr    error
	deleteErr     error
	file          provider.FileObject
	fileContent   provider.FileContent
	batch         provider.BatchObject
	transcript    provider.TranscriptionResult
	transcribeErr error
	image         provider.ImageResult
}

func (a *inferenceResourcesAdapter) Type() string { return a.providerType }
func (a *inferenceResourcesAdapter) Close()       {}
func (a *inferenceResourcesAdapter) Chat(context.Context, provider.ChatCall) (openaiapi.ChatCompletionResponse, error) {
	return openaiapi.ChatCompletionResponse{}, errors.New("unused")
}
func (a *inferenceResourcesAdapter) ChatStream(context.Context, provider.ChatCall, func(semantic.Event) error) (*openaiapi.Usage, error) {
	return nil, errors.New("unused")
}
func (a *inferenceResourcesAdapter) Embed(context.Context, provider.EmbeddingCall) (openaiapi.EmbeddingResponse, error) {
	return openaiapi.EmbeddingResponse{}, errors.New("unused")
}
func (a *inferenceResourcesAdapter) Moderate(context.Context, provider.ModerationCall) (provider.ModerationResult, error) {
	return provider.ModerationResult{}, nil
}
func (a *inferenceResourcesAdapter) GenerateImage(context.Context, provider.ImageCall) (provider.ImageResult, error) {
	return a.image, nil
}
func (a *inferenceResourcesAdapter) Transcribe(context.Context, provider.TranscriptionCall) (provider.TranscriptionResult, error) {
	return a.transcript, a.transcribeErr
}
func (a *inferenceResourcesAdapter) Synthesize(context.Context, provider.SpeechCall) (provider.SpeechResult, error) {
	return provider.SpeechResult{}, nil
}
func (a *inferenceResourcesAdapter) CreateFile(_ context.Context, call provider.FileCreateCall) (provider.FileObject, error) {
	a.fileCalls++
	if a.fileErr != nil {
		return provider.FileObject{}, a.fileErr
	}
	result := a.file
	if result.ID == "" {
		result = provider.FileObject{ID: "upstream-file", Object: "file", Bytes: int64(len(call.Data)), Filename: call.Filename, Purpose: call.Purpose, Status: "uploaded"}
	}
	return result, nil
}
func (a *inferenceResourcesAdapter) GetFile(context.Context, string, string) (provider.FileObject, error) {
	a.getFileCalls++
	return a.file, a.getFileErr
}
func (a *inferenceResourcesAdapter) DownloadFile(context.Context, string, string) (provider.FileContent, error) {
	return a.fileContent, nil
}
func (a *inferenceResourcesAdapter) DeleteFile(_ context.Context, _, id string) (provider.FileDeleteResult, error) {
	a.deleteCalls++
	if a.deleteErr != nil {
		return provider.FileDeleteResult{}, a.deleteErr
	}
	return provider.FileDeleteResult{ID: id, Object: "file", Deleted: true}, nil
}
func (a *inferenceResourcesAdapter) CreateBatch(context.Context, provider.BatchCreateCall) (provider.BatchObject, error) {
	return provider.BatchObject{}, nil
}
func (a *inferenceResourcesAdapter) GetBatch(context.Context, string, string) (provider.BatchObject, error) {
	return a.batch, nil
}
func (a *inferenceResourcesAdapter) CancelBatch(context.Context, string, string) (provider.BatchObject, error) {
	return provider.BatchObject{}, nil
}

type inferenceResourcesServiceFixture struct {
	service   *Service
	plaintext string
	project   domain.Project
	state     *ledger.State
	log       *ledger.Log
	store     *inferenceResourcesMemoryStore
	objectDir string
	close     func()
}

func newInferenceResourcesServiceFixture(t *testing.T, profileID domain.ProviderProfileID, adapter provider.Adapter, target provider.Target, policies []domain.RedactionPolicy) inferenceResourcesServiceFixture {
	t.Helper()
	project := domain.Project{ID: "inferenceResources-project", Name: "Phase 2", Enabled: true, AllowedModels: []string{target.PublicModel}, DailyBudgetMicrosUSD: 1_000_000, MaxInputTokens: 100_000, MaxOutputTokens: 100_000}
	if len(policies) > 0 {
		project.RedactionPolicyID = policies[0].ID
	}
	plaintext, key, err := auth.GenerateGatewayKey(project.ID, "inferenceResources", nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := auth.NewSnapshot()
	if err := snapshot.Refresh(context.Background(), source{keys: []domain.GatewayKey{key}, projects: []domain.Project{project}}); err != nil {
		t.Fatal(err)
	}
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "inferenceResources-usage.wal"), ledger.NewStatus(), ledger.Options{ChainKey: testChainKey})
	if err != nil {
		t.Fatal(err)
	}
	state := ledger.NewState()
	accounting, err := budget.New(log, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, ok := provider.BuiltinProfile(profileID)
	if !ok {
		t.Fatalf("unknown profile %s", profileID)
	}
	capabilities := domain.DefaultProviderCapabilitiesForProfile(manifest.ProviderType, profileID)
	bridge, err := provider.NewLegacyAdapterBridge(adapter, manifest, domain.EvidenceForCapabilities(capabilities, domain.EvidenceDeclared))
	if err != nil {
		t.Fatal(err)
	}
	target.Adapter = bridge
	target.ProfileID = manifest.ID
	target.AccessSurface = manifest.AccessSurface
	target.Capabilities = provider.Capabilities{
		Chat: capabilities.Chat, Streaming: capabilities.Streaming, Embeddings: capabilities.Embeddings,
		Moderations: capabilities.Moderations, Images: capabilities.Images, Transcriptions: capabilities.Transcriptions,
		Speech: capabilities.Speech, Files: capabilities.Files, Batches: capabilities.Batches,
		Rerank: capabilities.Rerank, AsyncGenerate: capabilities.AsyncGenerate,
	}
	registry := provider.NewRegistry()
	if err := registry.Register(target); err != nil {
		t.Fatal(err)
	}
	redactor, err := redaction.New(policies)
	if err != nil {
		t.Fatal(err)
	}
	store := newInferenceResourcesMemoryStore()
	objectDir := filepath.Join(t.TempDir(), "objects")
	sealer, err := vault.New(bytes.Repeat([]byte{0x2b}, vault.MasterKeySize))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sealer.Close)
	service, err := NewServiceWithOptions(snapshot, registry, accounting, ServiceOptions{Resources: store, ResourceObjectDir: objectDir, ResourceObjectSealer: sealer, Redactor: redactor})
	if err != nil {
		t.Fatal(err)
	}
	return inferenceResourcesServiceFixture{service: service, plaintext: plaintext, project: project, state: state, log: log, store: store, objectDir: objectDir, close: func() { _ = log.Close() }}
}

func inferenceResourcesTargetFor(model string, adapter provider.Adapter) provider.Target {
	return provider.Target{ID: "inferenceResources-target", DeploymentID: "inferenceResources-deployment", ProviderID: "inferenceResources-provider", PublicModel: model, ProviderModel: "provider-model", Region: "us-east-1", Adapter: adapter, FixedRequestMicrosUSD: 250}
}

func TestInferenceResourcesOwnerRegionMismatchFailsClosed(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("media", adapter), nil)
	defer f.close()
	resource := domain.ProviderResource{ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment", ProfileID: domain.ProfileOpenAIMediaResources, PublicModel: "media", Region: "us-east-1"}
	if _, err := f.service.ownedTarget(resource); err != nil {
		t.Fatalf("matching owner did not resolve: %v", err)
	}
	resource.Region = "eu-west-1"
	_, err := f.service.ownedTarget(resource)
	if err == nil {
		t.Fatal("resource bound to a different region resolved to the current deployment")
	}
}

func TestInferenceResourcesAsyncCancelRequiresRecordedOwner(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderBedrock)}
	target := inferenceResourcesTargetFor("video", adapter)
	f := newInferenceResourcesServiceFixture(t, domain.ProfileBedrockAsyncNovaReel, adapter, target, nil)
	defer f.close()
	resource := domain.ProviderResource{ID: "async-owned", Kind: domain.ResourceAsyncInvoke, ProjectID: f.project.ID, ProviderID: "missing-provider", DeploymentID: "missing-deployment", PublicModel: "video", ProfileID: domain.ProfileBedrockAsyncNovaReel, Region: "us-east-1", CreationStatus: "completed", Status: "in_progress", CreatedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Revision: 1}
	f.store.resources[resource.ID] = resource
	_, err := f.service.CancelAsyncInvoke(context.Background(), f.plaintext, resource.ID)
	assertGatewayCode(t, err, "resource_owner_unavailable")
}

// A Phase 2 call the provider never received must commit nothing, the rule the
// chat, stream and embedding paths already follow. Committing the full estimate
// regardless of the error class charged the Project for a refused dial or a
// SafeTransport policy rejection, once per failed call, against work no upstream
// ever did.
func TestInferenceResourcesUnsentFailureIsNotBilled(t *testing.T) {
	adapter := &inferenceResourcesAdapter{
		providerType:  string(domain.ProviderOpenAI),
		transcribeErr: &provider.Error{Class: provider.ErrorConnect, Retryable: true, Message: "dial refused"},
	}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("audio", adapter), nil)
	defer f.close()
	audio := make([]byte, 512)
	copy(audio, []byte("ID3\x04\x00\x00\x00\x00\x00\x15"))
	_, err := f.service.Transcription(context.Background(), f.plaintext, "audio", provider.TranscriptionCall{Filename: "audio.mp3", ContentType: "audio/mpeg", Data: audio})
	if err == nil {
		t.Fatal("a call the provider never received reported success")
	}
	period := time.Now().UTC().Format("2006-01-02")
	balance := f.state.Balance(f.project.ID, period, testTimezoneVersion)
	if balance.CommittedMicrosUSD != 0 || balance.InputTokens != 0 {
		t.Fatalf("an unsent call was billed: %#v", balance)
	}
	if balance.ReservedMicrosUSD != 0 {
		t.Fatalf("the reservation outlived the attempt: %#v", balance)
	}
}

func TestInferenceResourcesTranscriptionAppliesOutboundRedaction(t *testing.T) {
	policy := domain.RedactionPolicy{ID: "inferenceResources-redaction", Name: "outbound", Enabled: true, Mode: "strict", Rules: []domain.RedactionRule{{ID: "email-out", Name: "email", Kind: "builtin", Builtin: "email", Scopes: []string{"outbound"}, Action: "reject", Enabled: true}}}
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI), transcript: provider.TranscriptionResult{ContentType: "application/json", Data: []byte(`{"text":"private@example.com"}`)}}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("audio", adapter), []domain.RedactionPolicy{policy})
	defer f.close()
	audio := make([]byte, 512)
	copy(audio, []byte("ID3\x04\x00\x00\x00\x00\x00\x15"))
	_, err := f.service.Transcription(context.Background(), f.plaintext, "audio", provider.TranscriptionCall{Filename: "audio.mp3", ContentType: "audio/mpeg", Data: audio})
	assertGatewayCode(t, err, "sensitive_data_detected")
}

func TestInferenceResourcesUnknownFileCreationBlocksRetry(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI), fileErr: &provider.Error{Class: provider.ErrorTimeout, Ambiguous: true, Message: "timeout"}}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	call := provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)}
	if _, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "same-key", call); err == nil {
		t.Fatal("ambiguous provider result unexpectedly succeeded")
	}
	if _, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "same-key", call); err == nil {
		t.Fatal("unknown creation was blindly retried")
	} else {
		assertGatewayCode(t, err, "idempotency_outcome_unknown")
	}
	if adapter.fileCalls != 1 {
		t.Fatalf("provider calls=%d, want 1", adapter.fileCalls)
	}
}

func TestInferenceResourcesFileRedactionCannotBeBypassedWithOctetStream(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	_, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "disguised-text", provider.FileCreateCall{
		Filename: "batch.bin", ContentType: "application/octet-stream", Purpose: "batch",
		Data: []byte(`{"secret":"sk-abcdefghijklmnop"}`),
	})
	assertGatewayCode(t, err, "sensitive_data_detected")
	if adapter.fileCalls != 0 {
		t.Fatalf("disguised secret reached provider: calls=%d", adapter.fileCalls)
	}
}

func TestInferenceResourcesResourceMetadataAppliesOutboundRedaction(t *testing.T) {
	policy := domain.RedactionPolicy{ID: "resource-outbound", Name: "outbound", Enabled: true, Mode: "strict", Rules: []domain.RedactionRule{{ID: "email-out", Name: "email", Kind: "builtin", Builtin: "email", Scopes: []string{"outbound"}, Action: "reject", Enabled: true}}}
	adapter := &inferenceResourcesAdapter{
		providerType: string(domain.ProviderOpenAI),
		file:         provider.FileObject{ID: "upstream-file", Object: "file", Filename: "private@example.com", Purpose: "batch", Status: "uploaded"},
		batch:        provider.BatchObject{ID: "upstream-batch", Object: "batch", Status: "in_progress", Metadata: map[string]string{"owner": "private@example.com"}},
	}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("resources", adapter), []domain.RedactionPolicy{policy})
	defer f.close()
	now := time.Now()
	file := domain.ProviderResource{ID: "file-owned", Kind: domain.ResourceFile, ProjectID: f.project.ID, ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment", PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources, Region: "us-east-1", UpstreamID: "upstream-file", CreationStatus: "completed", Status: "uploaded", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1}
	batch := domain.ProviderResource{ID: "batch-owned", Kind: domain.ResourceBatch, ProjectID: f.project.ID, ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment", PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources, Region: "us-east-1", UpstreamID: "upstream-batch", CreationStatus: "completed", Status: "in_progress", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1}
	f.store.resources[file.ID] = file
	f.store.resources[batch.ID] = batch
	if _, err := f.service.GetFile(context.Background(), f.plaintext, file.ID); err == nil {
		t.Fatal("sensitive file metadata was released")
	} else {
		assertGatewayCode(t, err, "sensitive_data_detected")
	}
	if _, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID); err == nil {
		t.Fatal("sensitive batch metadata was released")
	} else {
		assertGatewayCode(t, err, "sensitive_data_detected")
	}
}

func TestInferenceResourcesFileFingerprintConflictAndPrivateObjectLifecycle(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	first, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "stable-key", provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := f.store.ProviderResource(context.Background(), f.project.ID, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.service.resourceObjectDir, resource.ObjectPath)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("object mode=%o, want 600", info.Mode().Perm())
	}
	_, err = f.service.CreateFile(context.Background(), f.plaintext, "files", "stable-key", provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":2}`)})
	assertGatewayCode(t, err, "idempotency_conflict")
	if adapter.fileCalls != 1 {
		t.Fatalf("provider calls=%d, want 1", adapter.fileCalls)
	}
	if _, err := f.service.DeleteFile(context.Background(), f.plaintext, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private object remained after delete: %v", err)
	}
}

func TestInferenceResourcesFixedRequestPriceIsAccounted(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI), image: provider.ImageResult{Data: []provider.ImageData{{URL: "https://example.invalid/image"}}}}
	target := inferenceResourcesTargetFor("image", adapter)
	target.InputMicrosPerMillion = 0
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, target, nil)
	defer f.close()
	if _, err := f.service.Images(context.Background(), f.plaintext, openaiapi.ImageGenerationRequest{Model: "image", Prompt: "owl", N: 1}); err != nil {
		t.Fatal(err)
	}
	balance := f.state.Balance(f.project.ID, time.Now().In(time.UTC).Format("2006-01-02"), testTimezoneVersion)
	if balance.CommittedMicrosUSD != target.FixedRequestMicrosUSD || balance.ReservedMicrosUSD != 0 {
		t.Fatalf("balance=%#v, want committed=%d", balance, target.FixedRequestMicrosUSD)
	}
}

func TestInferenceResourceUnitsUseOrdinaryInputPricing(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		name := "legacy rates"
		if versioned {
			name = "pinned price"
		}
		t.Run(name, func(t *testing.T) {
			adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI), image: provider.ImageResult{Data: []provider.ImageData{{URL: "https://example.invalid/image"}}}}
			target := inferenceResourcesTargetFor("image", adapter)
			target.InputMicrosPerMillion = 17_000_000
			// Mispricing one resource unit as a long write would exceed the
			// fixture's entire project budget.
			target.CacheWriteLongMicrosPerMillion = 2_000_000_000_000
			f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, target, nil)
			defer f.close()
			now := time.Now().UTC()
			if versioned {
				f.service.pricing = &fakePricePinStore{price: domain.DeploymentPriceVersion{
					ID: "priced-image", DeploymentID: target.DeploymentID, Version: 1, Revision: 1,
					EffectiveFrom: now.Add(-time.Minute), CreatedAt: now.Add(-time.Minute), CreatedBy: "test",
					BillingMode: domain.BillingModeMetered, Currency: "USD", FormulaVersion: domain.PriceFormulaUSDTokensV1,
					InputMicrosPerMillion: target.InputMicrosPerMillion, CacheWriteLongMicrosPerMillion: target.CacheWriteLongMicrosPerMillion,
					FixedRequestMicrosUSD: target.FixedRequestMicrosUSD,
					Source: domain.PriceSource{Type: domain.PriceSourceManual, Assurance: domain.PriceAssuranceAsserted,
						Reference: "test", AssertedWithoutArchive: true, ReceivedAt: now.Add(-time.Minute)},
				}}
			}

			ctx := context.Background()
			want := target.FixedRequestMicrosUSD + 17
			target.OrdinaryInputEstimate = true
			quote, _, err := f.service.captureTokenGuardPricingView(ctx, auth.AuthResult{}, []provider.Target{target}, 1, 0, now)
			if err != nil || quote != want {
				t.Fatalf("Token Guard quote=%d, want %d, err=%v", quote, want, err)
			}
			if _, err := f.service.Images(ctx, f.plaintext, openaiapi.ImageGenerationRequest{Model: "image", Prompt: "owl", N: 1}); err != nil {
				t.Fatal(err)
			}
			balance := f.state.Balance(f.project.ID, time.Now().In(time.UTC).Format("2006-01-02"), testTimezoneVersion)
			if balance.CommittedMicrosUSD != want || balance.ReservedMicrosUSD != 0 || balance.InputTokens != 1 {
				t.Fatalf("balance=%#v, want one ordinary input unit billed at %d micros", balance, want)
			}
		})
	}
}

func TestInferenceResourcesFileCleanupFailureKeepsRetryState(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	created, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "cleanup-key", provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.service.resourceObjectDir, resource.ObjectPath)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(path, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.DeleteFile(context.Background(), f.plaintext, created.ID); err == nil {
		t.Fatal("non-empty object path unexpectedly cleaned")
	}
	resource, err = f.store.ProviderResource(context.Background(), f.project.ID, created.ID)
	if err != nil || resource.CleanupStatus != "pending" {
		t.Fatalf("cleanup retry state=%#v err=%v", resource, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.DeleteFile(context.Background(), f.plaintext, created.ID); err != nil {
		t.Fatal(err)
	}
	if adapter.deleteCalls != 1 {
		t.Fatalf("upstream delete calls=%d, want 1", adapter.deleteCalls)
	}
}

func TestInferenceResourcesFileDeleteRecoversAfterCleanupStateWriteFailure(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	created, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "delete-recovery", provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	f.store.failCleanupPendingWrite = true
	if _, err := f.service.DeleteFile(context.Background(), f.plaintext, created.ID); err == nil {
		t.Fatal("injected cleanup state write failure was ignored")
	}
	resource, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID)
	if err != nil || resource.CleanupStatus != "deleting" {
		t.Fatalf("delete recovery state=%#v err=%v", resource, err)
	}
	adapter.getFileErr = &provider.Error{Class: provider.ErrorBadRequest, StatusCode: 404, Message: "not found"}
	if _, err := f.service.DeleteFile(context.Background(), f.plaintext, created.ID); err != nil {
		t.Fatal(err)
	}
	if adapter.deleteCalls != 1 || adapter.getFileCalls != 1 {
		t.Fatalf("delete calls=%d lookup calls=%d, want 1/1", adapter.deleteCalls, adapter.getFileCalls)
	}
	if _, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID); !errors.Is(err, errInferenceResourcesResourceNotFound) {
		t.Fatalf("resource metadata remained after recovery: %v", err)
	}
}

func TestInferenceResourcesExpiredFileCleansPinnedUpstreamBeforeOwnerMapping(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	created, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "ttl-cleanup", provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.service.resourceObjectDir, resource.ObjectPath)
	resource.CreatedAt = time.Now().Add(-2 * time.Hour)
	resource.ExpiresAt = time.Now().Add(-time.Hour)
	resource, err = f.store.PutProviderResource(context.Background(), resource, resource.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.CleanupExpiredProviderResource(context.Background(), resource); err != nil {
		t.Fatal(err)
	}
	if adapter.deleteCalls != 1 {
		t.Fatalf("upstream delete calls=%d, want 1", adapter.deleteCalls)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired local object remained: %v", err)
	}
	if _, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID); !errors.Is(err, errInferenceResourcesResourceNotFound) {
		t.Fatalf("expired owner mapping remained after complete cleanup: %v", err)
	}
}

func assertGatewayCode(t *testing.T, err error, code string) {
	t.Helper()
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) {
		t.Fatalf("error=%v is not a gateway error; want code %q", err, code)
	}
	if gatewayErr.Code != code {
		t.Fatalf("error=%v code=%q, want %q", err, gatewayErr.Code, code)
	}
}

// A reservation is written before the provider is called, so a process that dies
// in between leaves one behind. It used to be indistinguishable from a call that
// might already have reached the provider, so the idempotency key was refused
// for the next seven to thirty days — the caller could neither complete nor
// retry that request. A reservation owned by an instance that is gone never
// reached the provider, and can be taken over.
func TestInferenceResourcesReservationLeftByACrashIsReclaimed(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	call := provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)}

	f.store.failInFlightWrite = true
	if _, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "crash-key", call); err == nil {
		t.Fatal("the interrupted reservation reported success")
	}
	if adapter.fileCalls != 0 {
		t.Fatalf("the provider was called despite the interruption: calls=%d", adapter.fileCalls)
	}

	// The same process still owns that reservation, so a retry here is a
	// concurrent duplicate and must be refused.
	if _, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "crash-key", call); err == nil {
		t.Fatal("a live reservation was taken over by its own process")
	} else {
		assertGatewayCode(t, err, "idempotency_in_progress")
	}

	// Restart: same data directory, new process. The reservation is now owned by
	// nobody and provably never reached the provider.
	f.service.instanceID = "inst_after_restart"
	created, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "crash-key", call)
	if err != nil {
		t.Fatalf("the abandoned reservation was not reclaimed: %v", err)
	}
	if adapter.fileCalls != 1 {
		t.Fatalf("provider calls=%d, want 1", adapter.fileCalls)
	}

	// And it is a normal completed resource afterwards: the same key returns it
	// rather than creating a second one upstream.
	repeated, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "crash-key", call)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.ID != created.ID || adapter.fileCalls != 1 {
		t.Fatalf("repeat created a second upstream resource: id=%s want=%s calls=%d", repeated.ID, created.ID, adapter.fileCalls)
	}
}

// The other half of the same split: once the provider has been called, a crash
// leaves an outcome nobody can determine, and that stays refused.
func TestInferenceResourcesInFlightCrashIsNotReclaimed(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI), fileErr: &provider.Error{Class: provider.ErrorTimeout, Ambiguous: true, Message: "timeout"}}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	call := provider.FileCreateCall{Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`)}

	f.store.failOutcomeWrite = true
	if _, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "ambiguous-key", call); err == nil {
		t.Fatal("an ambiguous provider result reported success")
	}
	f.service.instanceID = "inst_after_restart"
	if _, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "ambiguous-key", call); err == nil {
		t.Fatal("a restart retried a call that may already have reached the provider")
	} else {
		assertGatewayCode(t, err, "idempotency_outcome_unknown")
	}
	if adapter.fileCalls != 1 {
		t.Fatalf("provider calls=%d, want 1", adapter.fileCalls)
	}
}

// A batch names three files, and only one of them was ever translated. The batch
// itself got a Halro identifier while input_file_id, output_file_id and
// error_file_id went back to the caller exactly as the upstream wrote them —
// leaking an upstream identifier through a surface whose manifest promises
// project-scoped opaque ones, and handing the caller identifiers that answer 404
// against Halro's own files endpoint. The documented way to collect a batch's
// results did not work.
func TestBatchNamesItsFilesWithHalroIdentifiers(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("resources", adapter), nil)
	defer f.close()
	now := time.Now()
	batch := domain.ProviderResource{
		ID: "batch-owned", Kind: domain.ResourceBatch, ProjectID: f.project.ID,
		ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
		PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources, Region: "us-east-1",
		UpstreamID: "upstream-batch", InputFileID: "file_halro_input",
		CreationStatus: "completed", Status: "in_progress",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1,
	}
	f.store.resources[batch.ID] = batch
	adapter.batch = provider.BatchObject{
		ID: "upstream-batch", Object: "batch", Status: "completed",
		InputFileID: "file-upstream-input", OutputFileID: "file-upstream-output", ErrorFileID: "file-upstream-errors",
	}

	result, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.ID != batch.ID {
		t.Fatalf("batch id=%q", result.ID)
	}
	if result.InputFileID != "file_halro_input" {
		t.Fatalf("input_file_id=%q, want the identifier the caller supplied", result.InputFileID)
	}
	for name, value := range map[string]string{"output_file_id": result.OutputFileID, "error_file_id": result.ErrorFileID} {
		if value == "" {
			t.Fatalf("%s was dropped", name)
		}
		if strings.HasPrefix(value, "file-upstream") {
			t.Fatalf("%s=%q is the upstream's own identifier", name, value)
		}
		// The translated identifier has to resolve in this project, which is the
		// whole point: an identifier the caller cannot use is no better than the
		// upstream's.
		resolved, ok := f.store.resources[value]
		if !ok || resolved.ProjectID != f.project.ID || resolved.Kind != domain.ResourceFile {
			t.Fatalf("%s=%q does not resolve to a file in this project: %#v", name, value, resolved)
		}
	}

	// A batch is polled. The second look must reuse the identifiers minted by the
	// first, or every poll leaves another record behind for one upstream file.
	before := len(f.store.resources)
	second, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if second.OutputFileID != result.OutputFileID || second.ErrorFileID != result.ErrorFileID {
		t.Fatalf("polling minted new identifiers: %q/%q then %q/%q",
			result.OutputFileID, result.ErrorFileID, second.OutputFileID, second.ErrorFileID)
	}
	if len(f.store.resources) != before {
		t.Fatalf("polling created %d extra resource records", len(f.store.resources)-before)
	}
}

// A batch record written before the file identifiers were recorded carries none
// of them. It answers with the fields absent rather than with the upstream's
// values: not knowing is a worse answer than knowing and a better one than
// being wrong.
func TestBatchWithoutRecordedFilesDoesNotFallBackToUpstreamIdentifiers(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("resources", adapter), nil)
	defer f.close()
	now := time.Now()
	batch := domain.ProviderResource{
		ID: "batch-legacy", Kind: domain.ResourceBatch, ProjectID: f.project.ID,
		ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
		PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources, Region: "us-east-1",
		UpstreamID: "upstream-batch", CreationStatus: "completed", Status: "in_progress",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1,
	}
	f.store.resources[batch.ID] = batch
	adapter.batch = provider.BatchObject{ID: "upstream-batch", Object: "batch", Status: "in_progress", InputFileID: "file-upstream-input"}

	result, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.InputFileID != "" {
		t.Fatalf("input_file_id=%q, want it absent rather than the upstream's", result.InputFileID)
	}
}

// A file Halro holds and the upstream never received has to be answerable
// without asking anyone. Every lifecycle path used to assume the opposite —
// metadata was fetched from the upstream, expiry deleted there first — which
// made the resource unusable rather than merely unusual. ADR 0021 settles that
// an empty UpstreamID is an ordinary state.
//
// The assertion that matters is the call count: not that the answers are right,
// but that no upstream was contacted to produce them.
func TestLocalOnlyFileIsServedAndReapedWithoutTouchingTheUpstream(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("resources", adapter), nil)
	defer f.close()
	now := time.Now()

	contents := []byte("{\"custom_id\":\"a\"}\n")
	objectPath, err := f.service.writeResourceObject("file-local", f.project.ID, objectRoleContent, contents)
	if err != nil {
		t.Fatal(err)
	}
	local := domain.ProviderResource{
		ID: "file-local", Kind: domain.ResourceFile, ProjectID: f.project.ID,
		ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
		PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources, Region: "us-east-1",
		UpstreamID: "", ObjectPath: objectPath, ObjectBytes: int64(len(contents)), ObjectContentType: "application/jsonl",
		ObjectFilename: "batch-input.jsonl", ObjectPurpose: "batch",
		CreationStatus: "completed", Status: "uploaded",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(-time.Minute), Revision: 1,
	}
	f.store.resources[local.ID] = local

	object, err := f.service.GetFile(context.Background(), f.plaintext, local.ID)
	if err != nil {
		t.Fatalf("metadata for a local-only file: %v", err)
	}
	if object.ID != local.ID || object.Filename != "batch-input.jsonl" || object.Purpose != "batch" {
		t.Fatalf("metadata came back wrong: %#v", object)
	}
	// The size a file object reports is the size of the caller's bytes, not of
	// the sealed file holding them. Stat would answer the second question.
	if object.Bytes != int64(len(contents)) {
		t.Fatalf("metadata reported %d bytes, want %d", object.Bytes, len(contents))
	}
	if adapter.getFileCalls != 0 {
		t.Fatalf("the upstream was asked about a file it never received (%d calls)", adapter.getFileCalls)
	}

	content, err := f.service.DownloadFile(context.Background(), f.plaintext, local.ID)
	if err != nil {
		t.Fatalf("content for a local-only file: %v", err)
	}
	if len(content.Data) == 0 {
		t.Fatal("content was empty")
	}

	// Interactive delete gets the same branch the reaper does. Slice 1 gave it to
	// one and not the other, and the gap was invisible because the bridge that
	// wraps every adapter satisfies the interface either way.
	deleted, err := f.service.DeleteFile(context.Background(), f.plaintext, local.ID)
	if err != nil {
		t.Fatalf("interactive delete of a local-only file: %v", err)
	}
	if !deleted.Deleted || deleted.ID != local.ID {
		t.Fatalf("delete result=%#v", deleted)
	}
	if adapter.deleteCalls != 0 {
		t.Fatalf("interactive delete called the upstream for a file it never had (%d calls)", adapter.deleteCalls)
	}
	if _, present := f.store.resources[local.ID]; present {
		t.Fatal("the record survived interactive delete")
	}

	// Re-create both the record and its object, so expiry cleanup is exercised
	// against an object that is actually there. Left as it was, the interactive
	// delete above would have removed it and the assertion below would pass
	// against nothing.
	if _, err := f.service.writeResourceObject("file-local", f.project.ID, objectRoleContent, []byte("{\"custom_id\":\"a\"}\n")); err != nil {
		t.Fatal(err)
	}
	f.store.resources[local.ID] = local
	if err := f.service.CleanupExpiredProviderResource(context.Background(), f.store.resources[local.ID]); err != nil {
		t.Fatalf("expiry cleanup: %v", err)
	}
	if adapter.deleteCalls != 0 {
		t.Fatalf("expiry deleted upstream for a file the upstream never had (%d calls)", adapter.deleteCalls)
	}
	if _, present := f.store.resources[local.ID]; present {
		t.Fatal("the record survived its own cleanup")
	}
	if _, statErr := os.Stat(filepath.Join(f.objectDir, objectPath)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the local object survived cleanup: %v", statErr)
	}
}

// Uploading to a profile whose files primitive is local keeps the bytes and
// tells no upstream. The mode is the profile's declaration — not something read
// off the adapter's shape, which cannot work: every adapter reaches the gateway
// wrapped in a bridge that implements the file interface whatever it wraps.
func TestLocalFilesPrimitiveKeepsTheUploadAndSkipsTheUpstream(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderAnthropic)}
	target := inferenceResourcesTargetFor("batch-route", adapter)
	f := newInferenceResourcesServiceFixture(t, domain.ProfileAnthropicMessages, adapter, target, nil)
	defer f.close()

	created, err := f.service.CreateFile(context.Background(), f.plaintext, "batch-route", "idem-local-1", provider.FileCreateCall{
		Filename: "batch-input.jsonl", ContentType: "application/jsonl", Purpose: "batch",
		Data: []byte("{\"custom_id\":\"a\"}\n"),
	})
	if err != nil {
		t.Fatalf("local upload: %v", err)
	}
	if adapter.fileCalls != 0 {
		t.Fatalf("the upstream was asked to store a file the profile serves locally (%d calls)", adapter.fileCalls)
	}
	if created.ID == "" || created.Filename != "batch-input.jsonl" {
		t.Fatalf("upload result=%#v", created)
	}
	// The creation response carries the creation time. It used to be left at
	// zero on this branch while every later read of the same file reported the
	// real one, so a client that sorts its files by created_at — the reason the
	// northbound shape has the field — put every upload at the epoch.
	if created.CreatedAt <= 0 {
		t.Fatalf("created_at=%d on the creation response", created.CreatedAt)
	}

	record, ok := f.store.resources[created.ID]
	if !ok {
		t.Fatal("the upload left no record")
	}
	if record.UpstreamID != "" {
		t.Fatalf("a local upload recorded an upstream identifier %q", record.UpstreamID)
	}
	if record.ObjectPath == "" {
		t.Fatal("a local upload stored no object")
	}
	if record.CreationStatus != creationCompleted {
		t.Fatalf("creation status=%q", record.CreationStatus)
	}
	// The bytes have to be readable back, since inlining them into a batch is
	// the only reason this upload exists.
	content, err := f.service.DownloadFile(context.Background(), f.plaintext, created.ID)
	if err != nil {
		t.Fatalf("reading a local upload back: %v", err)
	}
	if string(content.Data) != "{\"custom_id\":\"a\"}\n" {
		t.Fatalf("content came back as %q", content.Data)
	}
}

// batchResultsAdapter is an upstream that leaves its finished results somewhere
// Halro has to collect, rather than handing over a file the caller can name.
type batchResultsAdapter struct {
	inferenceResourcesAdapter
	results     []byte
	fetchCalls  int
	seenResults string
}

func (a *batchResultsAdapter) FetchBatchResults(_ context.Context, _, _, resultsURL string) ([]byte, error) {
	a.fetchCalls++
	a.seenResults = resultsURL
	return a.results, nil
}

// Results are model output travelling outbound, and storing them writes a
// response body outside its one-time response path. Redaction has to happen
// before any of it reaches disk: redacting on the way out instead would leave
// the unredacted copy sitting in the object directory.
func TestBatchResultsAreRedactedBeforeTheyAreStored(t *testing.T) {
	policy := domain.RedactionPolicy{
		ID: "batch-outbound", Name: "outbound", Enabled: true, Mode: "strict",
		Rules: []domain.RedactionRule{{ID: "email-out", Name: "email", Kind: "builtin", Builtin: "email", Scopes: []string{"outbound"}, Action: "reject", Enabled: true}},
	}
	adapter := &batchResultsAdapter{
		inferenceResourcesAdapter: inferenceResourcesAdapter{providerType: string(domain.ProviderAnthropic)},
		results:                   []byte(`{"custom_id":"a","response":{"status_code":200,"body":{"choices":[{"message":{"content":"private@example.com"}}]}}}` + "\n"),
	}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileAnthropicMessages, adapter, inferenceResourcesTargetFor("resources", adapter), []domain.RedactionPolicy{policy})
	defer f.close()
	now := time.Now()
	batch := domain.ProviderResource{
		ID: "batch-results", Kind: domain.ResourceBatch, ProjectID: f.project.ID,
		ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
		PublicModel: "resources", ProfileID: domain.ProfileAnthropicMessages, Region: "us-east-1",
		UpstreamID: "msgbatch_1", CreationStatus: "completed", Status: "in_progress",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1,
	}
	f.store.resources[batch.ID] = batch
	adapter.batch = provider.BatchObject{
		ID: "msgbatch_1", Object: "batch", Status: "completed",
		ResultsURL: "https://api.anthropic.com/v1/messages/batches/msgbatch_1/results",
	}

	_, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID)
	if err == nil {
		t.Fatal("results carrying material the policy rejects were stored anyway")
	}
	assertGatewayCode(t, err, "sensitive_data_detected")
	// Nothing may have been written: the point of redacting first is that the
	// rejected bytes never reach the object directory.
	entries, readErr := os.ReadDir(f.objectDir)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("%d object(s) were written before redaction refused them", len(entries))
	}
}

// A batch is polled. Fetching the results again on every poll would re-download
// the whole file and mint a new one each time.
func TestBatchResultsAreFetchedOnceAndThenNamed(t *testing.T) {
	adapter := &batchResultsAdapter{
		inferenceResourcesAdapter: inferenceResourcesAdapter{providerType: string(domain.ProviderAnthropic)},
		results:                   []byte(`{"custom_id":"a","response":{"status_code":200,"body":{"choices":[]}}}` + "\n"),
	}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileAnthropicMessages, adapter, inferenceResourcesTargetFor("resources", adapter), nil)
	defer f.close()
	now := time.Now()
	batch := domain.ProviderResource{
		ID: "batch-once", Kind: domain.ResourceBatch, ProjectID: f.project.ID,
		ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
		PublicModel: "resources", ProfileID: domain.ProfileAnthropicMessages, Region: "us-east-1",
		UpstreamID: "msgbatch_1", CreationStatus: "completed", Status: "in_progress",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1,
	}
	f.store.resources[batch.ID] = batch
	adapter.batch = provider.BatchObject{
		ID: "msgbatch_1", Object: "batch", Status: "completed",
		ResultsURL: "https://api.anthropic.com/v1/messages/batches/msgbatch_1/results",
	}

	first, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.OutputFileID == "" {
		t.Fatal("the collected results were not named")
	}
	// The caller can download what was named — an identifier that resolves to
	// nothing is no better than none.
	content, err := f.service.DownloadFile(context.Background(), f.plaintext, first.OutputFileID)
	if err != nil {
		t.Fatalf("downloading the results: %v", err)
	}
	if len(content.Data) == 0 {
		t.Fatal("the results file was empty")
	}

	second, err := f.service.GetBatch(context.Background(), f.plaintext, batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if second.OutputFileID != first.OutputFileID {
		t.Fatalf("polling named a different file: %q then %q", first.OutputFileID, second.OutputFileID)
	}
	if adapter.fetchCalls != 1 {
		t.Fatalf("results were fetched %d times", adapter.fetchCalls)
	}
}

// The object directory used to hold what the caller uploaded verbatim. These
// two tests are the ones that fail if that ever comes back: the first says the
// bytes are not on disk, the second says the seal is bound to the record rather
// than to the directory.
func TestUploadedObjectIsNotOnDiskInTheClear(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	secret := []byte(`{"prompt":"canary-9f3a-do-not-store-in-the-clear"}` + "\n")
	created, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "seal-key", provider.FileCreateCall{
		Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(f.objectDir, resource.ObjectPath))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("canary-9f3a-do-not-store-in-the-clear")) {
		t.Fatal("the uploaded bytes are readable in the object directory")
	}
	if !vault.SealedEnvelope(raw) {
		t.Fatalf("the object carries no seal envelope: %q", raw[:min(len(raw), 8)])
	}
	if resource.ObjectBytes != int64(len(secret)) {
		t.Fatalf("record says %d bytes, uploaded %d", resource.ObjectBytes, len(secret))
	}
	content, err := f.service.DownloadFile(context.Background(), f.plaintext, created.ID)
	if err != nil {
		t.Fatalf("download of a sealed object: %v", err)
	}
	if !bytes.Equal(content.Data, secret) {
		t.Fatalf("download returned %q, want %q", content.Data, secret)
	}
}

func TestSealedObjectDoesNotOpenUnderAnotherRecord(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	created, err := f.service.CreateFile(context.Background(), f.plaintext, "files", "rebind-key", provider.FileCreateCall{
		Filename: "batch.jsonl", ContentType: "application/json", Purpose: "batch", Data: []byte(`{"x":1}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := f.store.ProviderResource(context.Background(), f.project.ID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, moved := range []struct {
		name     string
		resource domain.ProviderResource
	}{
		{"another resource id", func() domain.ProviderResource { r := resource; r.ID = "file-someone-else"; return r }()},
		{"another project", func() domain.ProviderResource { r := resource; r.ProjectID = "proj-someone-else"; return r }()},
	} {
		if _, err := f.service.readResourceObject(moved.resource); err == nil {
			t.Fatalf("the object opened under %s", moved.name)
		}
	}
}

// all is the whole store, for a test whose subject is what was written rather
// than what one lookup answers.
func (s *inferenceResourcesMemoryStore) all() []domain.ProviderResource {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := make([]domain.ProviderResource, 0, len(s.resources))
	for _, resource := range s.resources {
		records = append(records, resource)
	}
	return records
}

func TestUpstreamBatchFileDownloadAppliesOutboundRedaction(t *testing.T) {
	policy := domain.RedactionPolicy{
		ID: "redaction_batch_out", Name: "Batch Outbound PII", Enabled: true, Mode: "strict",
		Rules: []domain.RedactionRule{
			{
				ID: "phone", Name: "Phone", Kind: "builtin", Builtin: "china_phone",
				Scopes: []string{"outbound"}, Action: "mask", Enabled: true,
			},
			{
				ID: "email", Name: "Email", Kind: "builtin", Builtin: "email",
				Scopes: []string{"outbound"}, Action: "reject", Enabled: true,
			},
		},
	}
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("resources", adapter), []domain.RedactionPolicy{policy})
	defer f.close()
	now := time.Now()
	upstreamFile := domain.ProviderResource{
		ID: "file-batch-out", Kind: domain.ResourceFile, ProjectID: f.project.ID,
		ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
		PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources, Region: "us-east-1",
		UpstreamID: "file-upstream-out-1", CreationStatus: "completed", Status: "processed",
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1,
	}
	f.store.resources[upstreamFile.ID] = upstreamFile

	t.Run("masks project outbound PII and scrubs mandatory secrets in upstream JSONL batch output", func(t *testing.T) {
		adapter.fileContent = provider.FileContent{
			Data:        []byte(`{"custom_id":"r1","response":{"body":{"choices":[{"message":{"content":"call 13900139000 key sk-1234567890abcdef1234567890"}}]}}}` + "\n"),
			ContentType: "application/jsonl",
		}
		got, err := f.service.DownloadFile(context.Background(), f.plaintext, upstreamFile.ID)
		if err != nil {
			t.Fatalf("DownloadFile failed: %v", err)
		}
		if strings.Contains(string(got.Data), "13900139000") || !strings.Contains(string(got.Data), "••••9000") {
			t.Fatalf("upstream batch file download PII was not masked: %s", got.Data)
		}
		if strings.Contains(string(got.Data), "sk-1234567890abcdef1234567890") || !strings.Contains(string(got.Data), "[REDACTED]") {
			t.Fatalf("upstream batch file download secret was not scrubbed: %s", got.Data)
		}
	})

	t.Run("rejects upstream batch output matching outbound reject rule", func(t *testing.T) {
		adapter.fileContent = provider.FileContent{
			Data:        []byte(`{"custom_id":"r2","response":{"body":{"choices":[{"message":{"content":"email alice@example.com"}}]}}}` + "\n"),
			ContentType: "application/jsonl",
		}
		_, err := f.service.DownloadFile(context.Background(), f.plaintext, upstreamFile.ID)
		var gatewayErr *Error
		if !errors.As(err, &gatewayErr) || gatewayErr.Code != "sensitive_data_detected" || gatewayErr.HTTPStatus != 502 {
			t.Fatalf("expected 502 sensitive_data_detected, got err=%v", err)
		}
	})
}

func TestCreateFileEnforcesPerProjectQuota(t *testing.T) {
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderOpenAI)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileOpenAIMediaResources, adapter, inferenceResourcesTargetFor("resources", adapter), nil)
	defer f.close()
	now := time.Now().UTC()
	for i := range domain.MaxProjectFiles {
		id := "file-quota-" + strconv.Itoa(i)
		f.store.resources[id] = domain.ProviderResource{
			ID: id, Kind: domain.ResourceFile, ProjectID: f.project.ID,
			ProviderID: "inferenceResources-provider", DeploymentID: "inferenceResources-deployment",
			PublicModel: "resources", ProfileID: domain.ProfileOpenAIMediaResources,
			CreationStatus: "completed", Status: "processed", ObjectBytes: 128,
			CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour), Revision: 1,
		}
	}
	_, err := f.service.CreateFile(context.Background(), f.plaintext, "resources", "idem-quota-test-1", provider.FileCreateCall{
		Purpose:     "batch",
		Filename:    "extra.jsonl",
		ContentType: "application/jsonl",
		Data:        []byte(`{"custom_id":"q1"}` + "\n"),
	})
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || gatewayErr.HTTPStatus != 429 || gatewayErr.Code != "file_quota_exceeded" {
		t.Fatalf("expected 429 file_quota_exceeded, got err=%v", err)
	}
	if adapter.fileCalls != 0 {
		t.Fatalf("expected upstream not to be called when quota exceeded, got %d calls", adapter.fileCalls)
	}
}

func TestLocalFileAdmissionRefusalReleasesReservation(t *testing.T) {
	ctx := context.Background()
	adapter := &inferenceResourcesAdapter{providerType: string(domain.ProviderAnthropic)}
	f := newInferenceResourcesServiceFixture(t, domain.ProfileAnthropicMessages, adapter, inferenceResourcesTargetFor("files", adapter), nil)
	defer f.close()
	principal, err := f.service.auth.Authenticate(f.plaintext, f.service.now())
	if err != nil {
		t.Fatal(err)
	}
	project := principal.Project
	project.MaxConcurrency = 1
	if err := f.service.auth.Refresh(ctx, source{keys: []domain.GatewayKey{principal.Key}, projects: []domain.Project{project}}); err != nil {
		t.Fatal(err)
	}
	busy, err := f.service.limiter.AcquireExecutionSlot(project, 1, f.service.now())
	if err != nil {
		t.Fatal(err)
	}
	call := provider.FileCreateCall{
		Filename: "batch.jsonl", Purpose: "batch", ContentType: "application/jsonl",
		Data: []byte("{\"custom_id\":\"a\"}\n"),
	}
	_, err = f.service.CreateFile(ctx, f.plaintext, "files", "local-retry-key", call)
	busy.Release()
	assertGatewayCode(t, err, "concurrency_limit_exceeded")
	if len(f.store.resources) != 0 {
		t.Fatal("a refused upload left a file reservation")
	}
	if _, err := f.service.CreateFile(ctx, f.plaintext, "files", "local-retry-key", call); err != nil {
		t.Fatalf("retry with the same key: %v", err)
	}
}
