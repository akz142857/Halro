package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/auth"
	openaiwire "github.com/akz142857/Halro/internal/compatibility/openai"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/requestmeta"
	"github.com/akz142857/Halro/internal/routegate"
)

func keyed(key string) context.Context {
	return requestmeta.WithIdempotencyKey(context.Background(), key)
}

// The behaviour the key is for: a caller that retries blindly after a timeout
// must not be given a second billed call upstream.
func TestARepeatedKeyDoesNotReachTheUpstreamTwice(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("retry-after-timeout")

	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	if f.adapter.calls != 1 {
		t.Fatalf("the first call made %d upstream calls, want 1", f.adapter.calls)
	}

	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 409 || refusal.Code != "idempotency_completed" {
		t.Fatalf("err = %v, want 409 idempotency_completed", err)
	}
	if f.adapter.calls != 1 {
		t.Fatalf("the repeat reached the upstream: %d calls", f.adapter.calls)
	}
}

// The answer is not stored, so the repeat is refused rather than replayed. That
// is the decision this change is built on, and the refusal is where it is
// visible — so it is asserted rather than left to the manifest.
func TestACompletedKeyIsRefusedRatherThanReplayed(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("no-replay")
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_completed" {
		t.Fatalf("err = %v", err)
	}
	// Nothing about the first answer is echoed back.
	for _, record := range f.store.all() {
		if record.Kind != domain.ResourceInferenceCall {
			continue
		}
		if record.ObjectPath != "" || record.InputObjectPath != "" {
			t.Fatalf("an idempotency record acquired an object: %+v", record)
		}
	}
}

// A key reused for a different request is a caller bug, and answering it as a
// repeat would serve them the wrong conclusion about a request they did send.
func TestTheSameKeyWithADifferentRequestIsRefused(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("same-key-other-body")
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	other := chatRequest()
	other.Messages[0].Content = json.RawMessage(`"a different question entirely"`)
	_, err := f.service.Chat(ctx, f.plaintext, other)
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 409 || refusal.Code != "idempotency_conflict" {
		t.Fatalf("err = %v, want 409 idempotency_conflict", err)
	}
}

// A failure still reached the upstream, so the key is spent: a retry after one
// is the second call it exists to prevent.
func TestAFailedRequestStillSpendsItsKey(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("failed-but-sent")
	f.adapter.err = &provider.Error{Class: provider.ErrorProvider5xx, Ambiguous: true, StatusCode: 500, Message: "upstream failed"}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the failure did not reach the caller")
	}
	f.adapter.err = nil
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 409 {
		t.Fatalf("err = %v, want the key to be spent", err)
	}
}

func TestDefinitiveRateLimitKeepsTheFingerprintAndAllowsOneRetry(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("temporary-refusal")
	f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: 7 * time.Second}
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != http.StatusTooManyRequests || refusal.RetryAfter != 7*time.Second {
		t.Fatalf("initial error = %v, want seven-second 429", err)
	}
	initial := f.store.all()
	if len(initial) != 1 || initial[0].CreationStatus != creationRetryableRefused {
		t.Fatal("explicit refusals must leave one reusable reservation")
	}
	f.adapter.err = nil
	now = now.Add(3 * time.Second)
	_, err = f.service.Chat(ctx, f.plaintext, chatRequest())
	if !errors.As(err, &refusal) || refusal.HTTPStatus != http.StatusTooManyRequests || refusal.RetryAfter != 4*time.Second || f.adapter.calls != 1 {
		t.Fatalf("retry before recovery = %v, want remaining four seconds and no dispatch", err)
	}
	now = now.Add(4 * time.Second)
	other := chatRequest()
	other.Messages[0].Content = json.RawMessage(`"different request"`)
	_, err = f.service.Chat(ctx, f.plaintext, other)
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_conflict" || f.adapter.calls != 1 {
		t.Fatalf("different body = %v, want conflict before dispatch", err)
	}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatalf("same key after recovery: %v", err)
	}
	_, err = f.service.Chat(ctx, f.plaintext, chatRequest())
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_completed" || f.adapter.calls != 2 {
		t.Fatalf("repeat after success = %v, want completed without dispatch", err)
	}
	completed := f.store.all()
	if len(completed) != 1 || completed[0].ID != initial[0].ID || !completed[0].CreatedAt.Equal(initial[0].CreatedAt) {
		t.Fatal("reclaim changed the durable claim identity")
	}
	if want := now.Add(inferenceIdempotencyTTL); !completed[0].ExpiresAt.Equal(want) {
		t.Fatalf("reclaimed expiry = %v, want a full lifetime from the retry (%v)", completed[0].ExpiresAt, want)
	}
}

func TestRateLimitOutcomeWriteFailureKeepsTheKeyInFlight(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("temporary-refusal-write-failed")
	f.store.failOutcomeWrite = true
	f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true}
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "resource_store_unavailable" {
		t.Fatalf("failed write = %v, want a 503 storage error", err)
	}
	// Same durable state a crash would leave after sending and before recording
	// the refusal. Another process has no execution evidence to release the key.
	f.service.instanceID = "inst_restarted"
	now = now.Add(time.Minute)
	f.adapter.err = nil
	_, err = f.service.Chat(ctx, f.plaintext, chatRequest())
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_outcome_unknown" || f.adapter.calls != 1 {
		t.Fatalf("retry after restart = %v, want outcome unknown without a dispatch", err)
	}
}

func TestRateLimitedKeyHasOneConcurrentReclaimWinner(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("rate-limited-concurrent-retry")
	f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true}
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("initial result = %v, want 429", err)
	}
	now = now.Add(time.Minute)
	principal, targets, err := f.service.resolveRequest(ctx, f.plaintext, "chat", provider.OperationChat, "chat unavailable")
	if err != nil {
		t.Fatal(err)
	}
	request, err := openaiwire.DecodeGenerate(chatRequest())
	if err != nil {
		t.Fatal(err)
	}
	const concurrent = 8
	starting := make(chan struct{})
	results := make(chan error, concurrent)
	for range concurrent {
		go func() {
			<-starting
			_, _, err := f.service.admitInferenceIdempotency(ctx, principal, targets, "chat", request)
			results <- err
		}()
	}
	close(starting)
	winners := 0
	for range concurrent {
		err := <-results
		switch {
		case err == nil:
			winners++
		case errors.As(err, &refusal) && refusal.Code == "idempotency_in_progress":
		default:
			t.Errorf("competing claim = %v, want in-progress", err)
		}
	}
	if winners != 1 {
		t.Fatalf("reclaim winners = %d, want one", winners)
	}
}

// Two different Projects may use the same external key, because a key is only
// ever meaningful inside the account that issued it.
func TestKeysAreScopedToTheProject(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("shared-external-key")
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	second := f.project
	second.ID = "project_2"
	plaintext, key, err := auth.GenerateGatewayKey(second.ID, "second", nil)
	if err != nil {
		t.Fatal(err)
	}
	key.Scopes = []domain.GatewayScope{domain.GatewayScopeInference, domain.GatewayScopeDiscovery}
	if err := f.service.auth.Refresh(context.Background(), source{
		keys:     []domain.GatewayKey{f.key, key},
		projects: []domain.Project{f.project, second},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Chat(ctx, plaintext, chatRequest()); err != nil {
		t.Fatalf("a second project was refused another project's key: %v", err)
	}
}

// A caller who sends no key keeps exactly the behaviour they had, and pays for
// no durable state.
func TestWithoutAKeyNothingIsWritten(t *testing.T) {
	f := newDeferredFixture(t)
	for range 3 {
		if _, err := f.service.Chat(context.Background(), f.plaintext, chatRequest()); err != nil {
			t.Fatal(err)
		}
	}
	if f.adapter.calls != 3 {
		t.Fatalf("calls = %d, want 3: an unkeyed request must not be deduplicated", f.adapter.calls)
	}
	for _, record := range f.store.all() {
		if record.Kind == domain.ResourceInferenceCall {
			t.Fatalf("an unkeyed request wrote a durable record: %+v", record)
		}
	}
}

// The header's shape is enforced before anything durable is written, so a
// malformed key cannot reserve a record nobody can name again.
func TestAMalformedKeyIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	f := newDeferredFixture(t)
	_, err := f.service.Chat(keyed("has a space"), f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 400 || refusal.Code != "invalid_idempotency_key" {
		t.Fatalf("err = %v, want 400 invalid_idempotency_key", err)
	}
	if f.adapter.calls != 0 {
		t.Fatalf("a malformed key still reached the upstream: %d calls", f.adapter.calls)
	}
	for _, record := range f.store.all() {
		if record.Kind == domain.ResourceInferenceCall {
			t.Fatal("a malformed key reserved a record")
		}
	}
}

// Embeddings carry the same promise as chat; a key is not a chat-only feature.
func TestEmbeddingsHonourTheSameKey(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("embedding-retry")
	embedding := openaiapi.EmbeddingRequest{Model: "chat", Input: json.RawMessage(`["hello"]`)}
	if _, err := f.service.Embeddings(ctx, f.plaintext, embedding); err != nil {
		t.Fatal(err)
	}
	_, err := f.service.Embeddings(ctx, f.plaintext, embedding)
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 409 {
		t.Fatalf("err = %v, want the key to be spent", err)
	}
}

// The streaming refusal has to be an HTTP error, not an event inside a stream
// the caller has already been told is starting. Nothing may have been emitted.
func TestAStreamingRepeatIsRefusedBeforeTheStreamOpens(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("streaming-retry")
	request := chatRequest()
	request.Stream = true

	if err := f.service.ChatStream(ctx, f.plaintext, request, func(openaiapi.ChatCompletionResponse) error { return nil }); err != nil {
		t.Fatal(err)
	}
	emitted := 0
	err := f.service.ChatStream(ctx, f.plaintext, request, func(openaiapi.ChatCompletionResponse) error {
		emitted++
		return nil
	})
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 409 {
		t.Fatalf("err = %v, want a 409 before the stream opens", err)
	}
	if emitted != 0 {
		t.Fatalf("the refused repeat emitted %d chunks; it must refuse before anything is written", emitted)
	}
}

// A key held by a reservation from a process that is gone never reached the
// upstream, so it is reclaimable — otherwise a crash between reserving and
// dispatching would freeze the key until it expired.
func TestAReservationFromADeadProcessIsReclaimed(t *testing.T) {
	f := newDeferredFixture(t)
	// Two injections, because a crash is both of them at once: the in-flight
	// write never lands, and nothing afterwards gets to tidy up. Failing only
	// the first would leave a request that releases its own unused reservation,
	// which is the other fix and has its own test.
	f.store.failInFlightWrite = true
	f.store.failReservationDelete = true
	ctx := keyed("crashed-before-dispatch")
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the injected write failure did not surface")
	}
	if f.adapter.calls != 0 {
		t.Fatalf("the upstream was called before the reservation was in flight: %d", f.adapter.calls)
	}
	if !slices.ContainsFunc(f.store.all(), func(record domain.ProviderResource) bool {
		return record.Kind == domain.ResourceInferenceCall
	}) {
		t.Fatal("no reservation survived, so this test would pass without reclaiming anything")
	}
	// Another process's reservation: the data directory is exclusive, so a
	// reservation naming an instance that is not this one belongs to a process
	// that is gone.
	for _, record := range f.store.all() {
		if record.Kind != domain.ResourceInferenceCall {
			continue
		}
		record.ReservedBy = "inst_from_a_previous_life"
		if _, err := f.store.PutProviderResource(context.Background(), record, record.Revision); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatalf("a reservation from a dead process was not reclaimed: %v", err)
	}
	if f.adapter.calls != 1 {
		t.Fatalf("calls = %d, want the reclaimed key to reach the upstream once", f.adapter.calls)
	}
}

// A request this gateway refuses on its own never reached the upstream, so it
// has nothing to protect: the key goes back, and the caller's retry gets the
// same reason again rather than a conflict about a call nobody made.
func TestARefusalBeforeDispatchGivesTheKeyBack(t *testing.T) {
	f := newDeferredFixtureWith(t, func(project *domain.Project) { project.MaxInputTokens = 1 })
	ctx := keyed("refused-before-dispatch")

	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "token_limit_exceeded" {
		t.Fatalf("err = %v, want 400 token_limit_exceeded", err)
	}
	if f.adapter.calls != 0 {
		t.Fatalf("a refused request reached the upstream: %d calls", f.adapter.calls)
	}
	for _, record := range f.store.all() {
		if record.Kind == domain.ResourceInferenceCall {
			t.Fatalf("an undispatched request kept its key: %+v", record)
		}
	}
	// The retry is answered by the limit it broke, not by the key it reused.
	_, err = f.service.Chat(ctx, f.plaintext, chatRequest())
	if !errors.As(err, &refusal) || refusal.Code != "token_limit_exceeded" {
		t.Fatalf("retry err = %v, want the same refusal rather than a conflict", err)
	}
}

// The same at the innermost stage there is: the request got as far as the write
// that records the dispatch, and failed on it. Nothing was sent, so the key is
// still the caller's — the only reason it would be kept is a call that was
// never made.
func TestAFailureAtTheDispatchMarkGivesTheKeyBack(t *testing.T) {
	f := newDeferredFixture(t)
	f.store.failInFlightWrite = true
	ctx := keyed("failed-to-record-the-dispatch")

	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the injected write failure did not surface")
	}
	if f.adapter.calls != 0 {
		t.Fatalf("the upstream was called without the dispatch being recorded: %d calls", f.adapter.calls)
	}
	for _, record := range f.store.all() {
		if record.Kind == domain.ResourceInferenceCall {
			t.Fatalf("an undispatched request kept its key: %+v", record)
		}
	}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatalf("the released key was still refused: %v", err)
	}
}

// The contract says a record expires in 24 hours and that expiry permits a new
// execution. This is that sentence.
func TestAnExpiredKeyIsUsableAgain(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("expires-and-comes-back")

	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the key was not spent while it was still live")
	}
	now = now.Add(inferenceIdempotencyTTL + time.Minute)
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatalf("an expired key was still refused: %v", err)
	}
	if f.adapter.calls != 2 {
		t.Fatalf("calls = %d, want 2: the expired key must reach the upstream again", f.adapter.calls)
	}
}

// A key nobody remembers issuing is free for whatever it is next used for, so
// expiry is decided ahead of the fingerprint rather than after it.
func TestAnExpiredKeyMayBeUsedForADifferentRequest(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("expires-then-reused")

	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(inferenceIdempotencyTTL + time.Minute)
	other := chatRequest()
	other.Messages[0].Content = json.RawMessage(`"a different question entirely"`)
	if _, err := f.service.Chat(ctx, f.plaintext, other); err != nil {
		t.Fatalf("an expired key was refused for a new request: %v", err)
	}
}

// A failed call spends its key, and the record that spends it has to leave when
// the key does. Every other resource kind withholds a record in this state
// because something may still exist upstream; this one owns nothing, and
// withholding it would refuse the key for the life of the install.
func TestAFailedKeyedRecordIsReleasedByTheReaper(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("failed-then-reaped")
	f.adapter.err = &provider.Error{Class: provider.ErrorProvider5xx, Ambiguous: true, StatusCode: 500, Message: "upstream failed"}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the failure did not reach the caller")
	}
	f.adapter.err = nil

	var spent domain.ProviderResource
	for _, record := range f.store.all() {
		if record.Kind == domain.ResourceInferenceCall {
			spent = record
		}
	}
	if spent.ID == "" {
		t.Fatal("the failed call did not record its key")
	}
	if spent.CreationStatus != creationUnknown {
		t.Fatalf("CreationStatus = %q, want the ambiguous outcome", spent.CreationStatus)
	}
	if !spent.ExpiryReapable() {
		t.Fatal("a failed call's record is not reapable, so its key is spent for good")
	}
	now = now.Add(inferenceIdempotencyTTL + time.Minute)
	if err := f.service.CleanupExpiredProviderResource(context.Background(), spent); err != nil {
		t.Fatalf("the reaper refused the expired record: %v", err)
	}
	if _, err := f.store.ProviderResource(context.Background(), spent.ProjectID, spent.ID); err == nil {
		t.Fatal("the expired record survived the reaper")
	}
}

// The one question this machinery answers is "has this key been used", and a
// store that cannot answer it has not answered "no". Reading the failure as a
// free key would admit the duplicate billed call the header was sent to stop.
func TestAKeyThatCannotBeCheckedIsRefusedRatherThanAdmitted(t *testing.T) {
	f := newDeferredFixture(t)
	f.store.failIdempotencyLookup = true
	_, err := f.service.Chat(keyed("store-cannot-say"), f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 503 {
		t.Fatalf("err = %v, want 503: an unreadable store must not be read as a free key", err)
	}
	if f.adapter.calls != 0 {
		t.Fatalf("an unverified key reached the upstream: %d calls", f.adapter.calls)
	}
}

// A store that cannot write and a key another request holds are two different
// operational facts, and an operator reading a 409 storm needs to know which
// one they have.
func TestAReservationOutageIsNotReportedAsARace(t *testing.T) {
	f := newDeferredFixture(t)
	f.store.failReservationWrite = true
	_, err := f.service.Chat(keyed("store-cannot-write"), f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 503 || refusal.Code != "resource_store_unavailable" {
		t.Fatalf("err = %v, want 503 resource_store_unavailable rather than a conflict", err)
	}
	if f.adapter.calls != 0 {
		t.Fatalf("an unrecorded key reached the upstream: %d calls", f.adapter.calls)
	}
}

func TestAReclaimWriteFailureKeepsTheKeyRetryable(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("reclaim-store-unavailable")
	f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true}
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	assertGatewayCode(t, err, "provider_rate_limit")

	now = now.Add(time.Minute)
	f.adapter.err = nil
	f.store.failReservationWrite = true
	_, err = f.service.Chat(ctx, f.plaintext, chatRequest())
	assertGatewayCode(t, err, "resource_store_unavailable")
	if f.adapter.calls != 1 {
		t.Fatalf("provider calls after storage failure = %d, want 1", f.adapter.calls)
	}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatalf("retry after storage recovers: %v", err)
	}
}

// A reclaimed key must outlive the call it is about to protect. Inheriting the
// first use's expiry would free the key seconds after the retry succeeded, and
// the caller's timeout retry would then run upstream a second time.
func TestAReclaimNearExpiryKeepsTheKeyForTheWholeCall(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	ctx := keyed("reclaim-near-expiry")
	f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: time.Second}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the rate limit did not reach the caller")
	}
	f.adapter.err = nil
	now = now.Add(inferenceIdempotencyTTL - 5*time.Second)
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil {
		t.Fatalf("retry before expiry: %v", err)
	}
	now = now.Add(10 * time.Second)
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_completed" || f.adapter.calls != 2 {
		t.Fatalf("repeat just past the first use's expiry = %v (calls=%d), want completed without a dispatch", err, f.adapter.calls)
	}
}

// A completed key is answered as one even when the request would otherwise be
// refused before its key is reserved. A 429 would invite a backoff loop on a key
// that is never going to run again.
func TestACompletedKeyIsAnsweredAsOneWhileItsRouteIsSuspended(t *testing.T) {
	now := frozen()
	f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
	done := keyed("completed-then-suspended")
	if _, err := f.service.Chat(done, f.plaintext, chatRequest()); err != nil {
		t.Fatal(err)
	}
	f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: 30 * time.Second}
	if _, err := f.service.Chat(keyed("suspends-the-route"), f.plaintext, chatRequest()); err == nil {
		t.Fatal("the rate limit did not reach the caller")
	}
	f.adapter.err = nil
	_, err := f.service.Chat(done, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_completed" || f.adapter.calls != 2 {
		t.Fatalf("completed key on a suspended route = %v, want 409 idempotency_completed", err)
	}
	// A key with no history still hears about the suspension.
	_, err = f.service.Chat(keyed("fresh-while-suspended"), f.plaintext, chatRequest())
	if !errors.As(err, &refusal) || refusal.Code != "provider_rate_limit" || f.adapter.calls != 2 {
		t.Fatalf("fresh key on a suspended route = %v, want 429 provider_rate_limit", err)
	}
}

// The two refusals call for opposite responses, so they must read differently:
// a request this process is still running is worth waiting for, and one whose
// outcome was lost reads the same for the rest of the key's lifetime.
func TestARunningKeyAndALostOutcomeAreToldApart(t *testing.T) {
	f := newDeferredFixture(t)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	f.adapter.started, f.adapter.release = started, release
	ctx := keyed("running-then-lost")
	done := make(chan error, 1)
	go func() {
		_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
		done <- err
	}()
	<-started
	f.adapter.started = nil
	_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_in_progress" {
		t.Fatalf("repeat while running = %v, want idempotency_in_progress", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	lost := keyed("ambiguous-failure")
	f.adapter.err = &provider.Error{Class: provider.ErrorProvider5xx, Ambiguous: true, StatusCode: 500, Message: "upstream failed"}
	if _, err := f.service.Chat(lost, f.plaintext, chatRequest()); err == nil {
		t.Fatal("the failure did not reach the caller")
	}
	f.adapter.err = nil
	_, err = f.service.Chat(lost, f.plaintext, chatRequest())
	if !errors.As(err, &refusal) || refusal.HTTPStatus != 409 || refusal.Code != "idempotency_outcome_unknown" {
		t.Fatalf("repeat after an ambiguous failure = %v, want 409 idempotency_outcome_unknown", err)
	}
}

// Regression for 261202-F-09: ChatStream and Embeddings must match
// executeGenerate's 4 invariants:
//  1. Clean 429 leaves Idempotency-Key retryable (does not burn into 409 unknown).
//  2. All-429 suspended routes answer 429 provider_rate_limit (not 503), while
//     an already-completed key still answers 409 idempotency_completed.
//  3. Invalid pre-dispatch requests perform zero idempotency store writes.
//  4. Failover from a 429 target with large Retry-After skips same-target retry
//     and does not sleep Retry-After before calling a healthy secondary target.
func TestStreamAndEmbeddingsRateLimitAndIdempotencyParity(t *testing.T) {
	t.Run("stream_429_preserves_key_and_all_429_returns_429", func(t *testing.T) {
		now := frozen()
		f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
		streamReq := chatRequest()
		streamReq.Stream = true

		// Complete one key first so we can verify completed-key behavior while suspended.
		doneCtx := keyed("stream-done")
		if err := f.service.ChatStream(doneCtx, f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil }); err != nil {
			t.Fatalf("initial stream failed: %v", err)
		}

		// Clean pre-header 429 with Retry-After suspends the sole target (zero chunks emitted).
		retryCtx := keyed("stream-429-retryable")
		origChunks := f.adapter.streamChunks
		f.adapter.streamChunks = nil
		f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: 30 * time.Second}
		err := f.service.ChatStream(retryCtx, f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil })
		var gwErr *Error
		if !errors.As(err, &gwErr) || gwErr.HTTPStatus != 429 || gwErr.Code != "provider_rate_limit" || gwErr.RetryAfter <= 0 {
			t.Fatalf("stream clean 429 = %#v, want 429 provider_rate_limit with RetryAfter", err)
		}

		// While suspended: completed key still returns 409 idempotency_completed;
		// fresh key gets 429 provider_rate_limit (not 503 all_candidates_suspended).
		err = f.service.ChatStream(doneCtx, f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil })
		if !errors.As(err, &gwErr) || gwErr.Code != "idempotency_completed" {
			t.Fatalf("completed stream key while suspended = %#v, want 409 idempotency_completed", err)
		}
		err = f.service.ChatStream(keyed("stream-fresh-suspended"), f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil })
		if !errors.As(err, &gwErr) || gwErr.HTTPStatus != 429 || gwErr.Code != "provider_rate_limit" {
			t.Fatalf("fresh stream key while suspended = %#v, want 429 provider_rate_limit", err)
		}

		// After suspension clears, retrying with retryCtx must succeed (key was not burned).
		f.adapter.err = nil
		f.adapter.streamChunks = origChunks
		now = now.Add(35 * time.Second)
		if err := f.service.ChatStream(retryCtx, f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil }); err != nil {
			t.Fatalf("stream retry with same Idempotency-Key after 429 failed: %v", err)
		}
	})

	t.Run("embeddings_429_preserves_key_and_all_429_returns_429", func(t *testing.T) {
		now := frozen()
		f := newDeferredFixtureAt(t, func() time.Time { return now }, nil)
		embedReq := openaiapi.EmbeddingRequest{Model: "chat", Input: json.RawMessage(`"hello"`)}

		doneCtx := keyed("embed-done")
		if _, err := f.service.Embeddings(doneCtx, f.plaintext, embedReq); err != nil {
			t.Fatalf("initial embeddings failed: %v", err)
		}

		retryCtx := keyed("embed-429-retryable")
		f.adapter.streamChunks = nil
		f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: 30 * time.Second}
		_, err := f.service.Embeddings(retryCtx, f.plaintext, embedReq)
		var gwErr *Error
		if !errors.As(err, &gwErr) || gwErr.HTTPStatus != 429 || gwErr.Code != "provider_rate_limit" || gwErr.RetryAfter <= 0 {
			t.Fatalf("embeddings clean 429 = %#v, want 429 provider_rate_limit with RetryAfter", err)
		}

		_, err = f.service.Embeddings(doneCtx, f.plaintext, embedReq)
		if !errors.As(err, &gwErr) || gwErr.Code != "idempotency_completed" {
			t.Fatalf("completed embeddings key while suspended = %#v, want 409 idempotency_completed", err)
		}
		_, err = f.service.Embeddings(keyed("embed-fresh-suspended"), f.plaintext, embedReq)
		if !errors.As(err, &gwErr) || gwErr.HTTPStatus != 429 || gwErr.Code != "provider_rate_limit" {
			t.Fatalf("fresh embeddings key while suspended = %#v, want 429 provider_rate_limit", err)
		}

		f.adapter.err = nil
		now = now.Add(35 * time.Second)
		if _, err := f.service.Embeddings(retryCtx, f.plaintext, embedReq); err != nil {
			t.Fatalf("embeddings retry with same Idempotency-Key after 429 failed: %v", err)
		}
	})

	t.Run("invalid_stream_and_embeddings_skip_idempotency_writes", func(t *testing.T) {
		f := newDeferredFixtureWith(t, func(project *domain.Project) { project.MaxInputTokens = 1 })
		f.store.failInFlightWrite = true

		streamReq := chatRequest()
		streamReq.Stream = true
		err := f.service.ChatStream(keyed("invalid-stream"), f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil })
		var gwErr *Error
		if !errors.As(err, &gwErr) || gwErr.Code != "token_limit_exceeded" {
			t.Fatalf("invalid stream err = %#v, want token_limit_exceeded", err)
		}

		embedReq := openaiapi.EmbeddingRequest{Model: "chat", Input: json.RawMessage(`"hello world exceeding limit"`)}
		_, err = f.service.Embeddings(keyed("invalid-embed"), f.plaintext, embedReq)
		if !errors.As(err, &gwErr) || gwErr.Code != "token_limit_exceeded" {
			t.Fatalf("invalid embeddings err = %#v, want token_limit_exceeded", err)
		}
		if len(f.store.all()) != 0 {
			t.Fatalf("invalid requests wrote idempotency records: %+v", f.store.all())
		}
	})

	t.Run("failover_skips_same_target_429_and_retry_after_sleep", func(t *testing.T) {
		f := newFixtureRetryingSameTarget(t, 100_000, ledger.Options{})
		defer f.close()
		f.service.retryBaseDelay = time.Millisecond
		f.service.retryMaxDelay = 2 * time.Second

		secondary := &fakeAdapter{
			streamChunks:      f.adapter.streamChunks,
			streamUsage:       f.adapter.streamUsage,
			embeddingResponse: f.adapter.embeddingResponse,
		}
		if err := f.registry.Register(provider.Target{
			ID: "target_2", ProviderID: "provider_2", DeploymentID: "dep_target_2",
			PublicModel: "chat", ProviderModel: "provider-model", Adapter: secondary,
			InputMicrosPerMillion: 1000, OutputMicrosPerMillion: 1000,
			Capabilities: provider.Capabilities{Chat: true, Streaming: true, Embeddings: true},
		}); err != nil {
			t.Fatal(err)
		}

		f.adapter.streamChunks = nil
		f.adapter.err = &provider.Error{Class: provider.ErrorRateLimit, StatusCode: http.StatusTooManyRequests, Retryable: true, RetryAfter: 30 * time.Second}
		streamReq := chatRequest()
		streamReq.Stream = true
		started := time.Now()
		if err := f.service.ChatStream(context.Background(), f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error { return nil }); err != nil {
			t.Fatalf("stream failover to healthy secondary failed: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("stream failover slept for primary Retry-After: %v", elapsed)
		}
		if f.adapter.calls != 1 || secondary.calls != 1 {
			t.Fatalf("stream calls primary=%d secondary=%d, want 1/1", f.adapter.calls, secondary.calls)
		}

		// Reset route gate for embeddings failover check.
		f.gate.ObserveProbe("dep_target_1", routegate.DeploymentProbe{Healthy: true, ObservedAt: time.Now()}, time.Now())
		f.service.routes = routegate.New(routegate.Config{})
		f.registry.SetEligibility(f.service.routes)
		f.adapter.calls, secondary.calls = 0, 0
		embedReq := openaiapi.EmbeddingRequest{Model: "chat", Input: json.RawMessage(`"hello"`)}
		started = time.Now()
		if _, err := f.service.Embeddings(context.Background(), f.plaintext, embedReq); err != nil {
			t.Fatalf("embeddings failover to healthy secondary failed: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("embeddings failover slept for primary Retry-After: %v", elapsed)
		}
		if f.adapter.calls != 1 || secondary.calls != 1 {
			t.Fatalf("embeddings calls primary=%d secondary=%d, want 1/1", f.adapter.calls, secondary.calls)
		}
	})
}

// Expiry permits reclaim of the same ID. A delayed pre-dispatch cleanup
// must not erase the replacement's protection.
func TestLateInferenceCleanupKeepsNewOwner(t *testing.T) {
	f := newDeferredFixture(t)
	old := domain.ProviderResource{ID: "same", ProjectID: "p", Kind: domain.ResourceInferenceCall, CreationStatus: creationReserved, Revision: 1}
	current := old
	current.CreationStatus = creationInFlight
	current.Revision++
	f.store.resources[old.ID] = current
	claim := inferenceIdempotency{service: f.service, record: old, held: true}
	if err := claim.settle(t.Context(), errors.New("local refusal")); err != nil {
		t.Fatal(err)
	}
	got, err := f.store.ProviderResource(t.Context(), old.ProjectID, old.ID)
	if err != nil || got.Revision != current.Revision || got.CreationStatus != creationInFlight {
		t.Fatalf("lost replacement reservation: revision=%d status=%q err=%v", got.Revision, got.CreationStatus, err)
	}
}

func TestDispatchProtectedBeforeStarted(t *testing.T) {
	f := newDeferredFixture(t)
	var starts int
	f.accounting.AddObserver(func(r ledger.Record) {
		if r.Event.Kind == ledger.EventAttemptStarted {
			starts++
			rows := f.store.all()
			if len(rows) != 1 || rows[0].CreationStatus != creationInFlight {
				t.Error("started lease can be recovered for a reclaimable key")
			}
		}
	})
	f.store.failInFlightWrite = true
	ctx := keyed("protected-before-charge")
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err == nil || starts != 0 || f.adapter.calls != 0 {
		t.Errorf("failed mark: starts=%d calls=%d err=%v", starts, f.adapter.calls, err)
	}
	if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil || starts != 1 || f.adapter.calls != 1 {
		t.Fatalf("retry: starts=%d calls=%d err=%v", starts, f.adapter.calls, err)
	}
}

func TestFailedStartConfirmationOnlyReleasesAfterZeroSettlement(t *testing.T) {
	for _, failSettlement := range []bool{false, true} {
		name := "settled"
		if failSettlement {
			name = "uncertain"
		}
		t.Run(name, func(t *testing.T) {
			store := newInferenceResourcesMemoryStore()
			startFailure := errors.New("start confirmation lost")
			opts := ledger.Options{
				AfterDurable: func(batch ledger.DurableBatch) (uint64, error) {
					if failSettlement && batch.LastSequence == 4 {
						return 0, errors.New("settlement replication failed")
					}
					return batch.LastSequence, nil
				},
				WaitConfirmed: func(_ context.Context, seq uint64) error {
					if seq == 3 {
						rows := store.all()
						if len(rows) != 1 || rows[0].CreationStatus != creationInFlight {
							t.Error("dispatch not protected at start confirmation")
						}
						return startFailure
					}
					return nil
				},
			}
			f := newFixtureShaped(t, 1_000_000, opts, nil, nil, func(o *ServiceOptions) { o.Resources = store })
			defer f.close()
			ctx := keyed("failed-start")
			_, err := f.service.Chat(ctx, f.plaintext, chatRequest())
			if !errors.Is(err, startFailure) || f.adapter.calls != 0 {
				t.Fatalf("start err=%v calls=%d", err, f.adapter.calls)
			}
			rows := store.all()
			if failSettlement {
				if len(rows) != 1 || rows[0].CreationStatus != creationUnknown {
					t.Fatal("uncertain settlement lost dispatch protection")
				}
				return
			}
			if len(rows) != 0 || len(f.state.PendingLeases()) != 0 {
				t.Fatal("clean zero settlement retained claim or lease")
			}
			if _, err := f.service.Chat(ctx, f.plaintext, chatRequest()); err != nil || f.adapter.calls != 1 {
				t.Fatalf("retry err=%v calls=%d", err, f.adapter.calls)
			}
		})
	}
}

type mismatchedDispatchPrice struct{ *fakePricePinStore }

func (s mismatchedDispatchPrice) PrepareDeploymentPricePin(ctx context.Context, deployment, attempt string, selected, observed time.Time, rollback, forward time.Duration) (domain.DeploymentPriceVersion, domain.PriceSnapshot, domain.PricePinIntent, error) {
	return s.fakePricePinStore.PrepareDeploymentPricePin(ctx, deployment, attempt+"_other", selected, observed, rollback, forward)
}

func TestDispatchRefusesAnotherAttemptsPrice(t *testing.T) {
	f := newDeferredFixture(t)
	now := time.Now().UTC()
	pins := &fakePricePinStore{price: domain.DeploymentPriceVersion{
		ID: "price_free", DeploymentID: "dep_target_1", Version: 1, Revision: 1,
		BillingMode: domain.BillingModeFree, Currency: "USD", FormulaVersion: domain.PriceFormulaUSDTokensV1,
		EffectiveFrom: now.Add(-time.Hour), CreatedBy: "test", CreatedAt: now.Add(-time.Hour),
		Source: domain.PriceSource{Type: domain.PriceSourceManual, Assurance: domain.PriceAssuranceAsserted,
			ReceivedAt: now.Add(-time.Hour), ContentSHA256: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Reference: "test", AssertedWithoutArchive: true},
	}}
	f.service.pricing = mismatchedDispatchPrice{pins}
	_, err := f.service.Chat(keyed("mismatched-price"), f.plaintext, chatRequest())
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "accounting_unavailable" || pins.prepared.AttemptID == "" ||
		pins.committed.AttemptID != "" || pins.deletes.Load() != 0 || f.adapter.calls != 0 ||
		len(f.store.all()) != 0 || len(f.state.PendingLeases()) != 0 {
		t.Fatalf("refusal=%v prepared=%s committed=%s deletes=%d calls=%d", err, pins.prepared.AttemptID, pins.committed.AttemptID, pins.deletes.Load(), f.adapter.calls)
	}
}
