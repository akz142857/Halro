package bolt

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/metadatajournal"
)

func keyedResource(project, provider, deployment string, profile domain.ProviderProfileID, id string, keyHash [32]byte, now time.Time) domain.ProviderResource {
	return domain.ProviderResource{
		ID: id, Kind: domain.ResourceInferenceCall, ProjectID: project,
		ProviderID: provider, DeploymentID: deployment, PublicModel: "model", ProfileID: profile,
		IdempotencyKeyHash: keyHash, RequestFingerprint: sha256.Sum256([]byte("body")),
		CreationStatus: "reserved", Status: "pending",
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
}

func TestReserveProviderFileAccountsForConcurrentReservations(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	ctx := context.Background()
	now := time.Now().UTC()
	twoUploads := []domain.ProviderResource{
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "file_first", sha256.Sum256([]byte("first")), now),
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "file_second", sha256.Sum256([]byte("second")), now),
	}
	type result struct {
		input, stored domain.ProviderResource
		err           error
	}
	results := make(chan result, len(twoUploads))
	for _, file := range twoUploads {
		file.Kind = domain.ResourceFile
		file.ObjectBytes = domain.MaxProjectFileBytes/2 + 1
		go func() {
			stored, err := store.ReserveProviderFile(ctx, file, 0)
			results <- result{input: file, stored: stored, err: err}
		}()
	}
	var accepted, refused domain.ProviderResource
	for range twoUploads {
		got := <-results
		switch {
		case got.err == nil:
			accepted = got.stored
		case errors.Is(got.err, domain.ErrProjectFileQuota):
			refused = got.input
		default:
			t.Fatalf("file reservation: %v", got.err)
		}
	}
	if accepted.ID == "" || refused.ID == "" || accepted.ObjectBytes != refused.ObjectBytes {
		t.Fatalf("accepted=%+v, refused=%+v", accepted, refused)
	}
	if err := store.DeleteProviderResource(ctx, project.ID, accepted.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReserveProviderFile(ctx, refused, 0); err != nil {
		t.Fatalf("reservation did not release space on removal: %v", err)
	}
}

func TestProviderResourceWaitsForConfirmationBeforeInFlightReturns(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	var nextIndex uint64
	var waits []uint64
	if err := store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		nextIndex++
		return nextIndex, nil
	}, func(_ context.Context, index uint64) error {
		waits = append(waits, index)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record, err := store.PutProviderResource(context.Background(), keyedResource(
		project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_confirmed", sha256.Sum256([]byte("confirmed-before-provider")), now,
	), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 0 {
		t.Fatalf("reserved resource unexpectedly waited: %v", waits)
	}
	record.CreationStatus = "in_flight"
	record.UpdatedAt = now.Add(time.Second)
	if _, err := store.PutProviderResource(context.Background(), record, record.Revision); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 2 {
		t.Fatalf("in-flight transition waits=%v, want [2]", waits)
	}
}

func TestBatchedInferenceClaimsIsolateKeyConflicts(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	store.batches.size = 3
	store.batches.delay = time.Second
	before := store.MetadataWriteStats()
	now := time.Now().UTC()
	sharedHash := sha256.Sum256([]byte("shared-key"))
	otherHash := sha256.Sum256([]byte("other-key"))
	resources := []domain.ProviderResource{
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_first", sharedHash, now),
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_racing", sharedHash, now),
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_unrelated", otherHash, now),
	}
	type result struct {
		resource domain.ProviderResource
		err      error
	}
	results := make(chan result, len(resources))
	for _, claim := range resources {
		go func() {
			stored, err := store.PutProviderResource(context.Background(), claim, 0)
			results <- result{resource: stored, err: err}
		}()
	}
	var successes, conflicts int
	for range resources {
		got := <-results
		switch {
		case errors.Is(got.err, ErrAlreadyExists) && got.resource.IdempotencyKeyHash == sharedHash:
			conflicts++
		case got.err == nil && got.resource.Revision == 1:
			successes++
			indexed, found, err := store.ProviderResourceByIdempotency(context.Background(), project.ID,
				domain.ResourceInferenceCall, got.resource.IdempotencyKeyHash)
			if err != nil || !found || indexed.ID != got.resource.ID || indexed.Revision != 1 {
				t.Errorf("claim %s: indexed=%+v found=%v err=%v", got.resource.ID, indexed, found, err)
			}
		default:
			t.Errorf("claim %s: revision=%d err=%v", got.resource.ID, got.resource.Revision, got.err)
		}
	}
	if successes != 2 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d, want 2 and 1", successes, conflicts)
	}
	after := store.MetadataWriteStats()
	if calls, transactions := after.BatchCalls-before.BatchCalls, after.BatchTransactions-before.BatchTransactions; calls != 3 || transactions != 1 {
		t.Fatalf("batch calls=%d transactions=%d, want 3 and 1", calls, transactions)
	}
	// The lost race is an expected outcome, so it must not roll the shared
	// transaction back and re-run its siblings (ADR 0012's first precondition).
	if retries := after.BatchRetries - before.BatchRetries; retries != 0 {
		t.Fatalf("a same-key conflict rolled the batch back %d times", retries)
	}
}

// Absence is an answer, not a failure. Folding "this key is free" into the same
// error value as "the store could not say" is what let a read failure be read
// as a free key, and the caller cannot tell them apart if the store will not.
func TestIdempotencyLookupReportsAbsenceWithoutAnError(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	ctx := context.Background()
	now := time.Now().UTC()
	keyHash := sha256.Sum256([]byte("used-once"))

	if _, found, err := store.ProviderResourceByIdempotency(ctx, project.ID, domain.ResourceInferenceCall, keyHash); err != nil || found {
		t.Fatalf("unused key: found=%v err=%v, want found=false with no error", found, err)
	}
	created, err := store.PutProviderResource(ctx,
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_one", keyHash, now), 0)
	if err != nil {
		t.Fatal(err)
	}
	found, ok, err := store.ProviderResourceByIdempotency(ctx, project.ID, domain.ResourceInferenceCall, keyHash)
	if err != nil || !ok || found.ID != created.ID {
		t.Fatalf("used key: found=%+v ok=%v err=%v", found, ok, err)
	}
	// The same key in another Project, and the same key under another kind, are
	// different keys. The index entry carries both, so neither collides.
	if _, ok, err := store.ProviderResourceByIdempotency(ctx, "project_other", domain.ResourceInferenceCall, keyHash); err != nil || ok {
		t.Fatalf("cross-project: ok=%v err=%v", ok, err)
	}
	if _, ok, err := store.ProviderResourceByIdempotency(ctx, project.ID, domain.ResourceFile, keyHash); err != nil || ok {
		t.Fatalf("cross-kind: ok=%v err=%v", ok, err)
	}
	// The mechanism, not just its result: the lookup is one Get because the
	// write maintains an entry, and a test that only asked the accessor would
	// pass just as well against the full-bucket scan this replaced.
	if err := store.view(func(tx *Tx) error {
		entry := tx.Bucket(bucketProviderResourceIdem).Get(providerResourceIdemKey(project.ID, domain.ResourceInferenceCall, keyHash))
		if string(entry) != created.ID {
			t.Fatalf("index entry = %q, want %q", entry, created.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The reaper deletes the record; the key has to become free with it, or the
// index outlives what it names and refuses a key nothing holds.
func TestDeletingAResourceFreesItsIdempotencyKey(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	ctx := context.Background()
	now := time.Now().UTC()
	keyHash := sha256.Sum256([]byte("spent-then-reaped"))

	first := keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_first", keyHash, now)
	if _, err := store.PutProviderResource(ctx, first, 0); err != nil {
		t.Fatal(err)
	}
	second := keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_second", keyHash, now)
	if _, err := store.PutProviderResource(ctx, second, 0); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("err = %v, want the key to be held", err)
	}
	if err := store.DeleteProviderResource(ctx, project.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ProviderResourceByIdempotency(ctx, project.ID, domain.ResourceInferenceCall, keyHash); err != nil || ok {
		t.Fatalf("the deleted record still holds its key: ok=%v err=%v", ok, err)
	}
	// The entry goes with the record, rather than being tolerated as an orphan
	// the next lookup steps over. The reader does tolerate one, so nothing the
	// caller sees would notice — but every reaped record would leave an entry
	// behind, and the bucket the index exists to stop walking would be the one
	// growing without bound.
	if err := store.view(func(tx *Tx) error {
		if entry := tx.Bucket(bucketProviderResourceIdem).Get(providerResourceIdemKey(project.ID, domain.ResourceInferenceCall, keyHash)); entry != nil {
			t.Fatalf("the deleted record left an index entry naming %q", entry)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutProviderResource(ctx, second, 0); err != nil {
		t.Fatalf("the freed key was refused: %v", err)
	}
	if err := store.view(func(tx *Tx) error {
		entry := tx.Bucket(bucketProviderResourceIdem).Get(providerResourceIdemKey(project.ID, domain.ResourceInferenceCall, keyHash))
		if string(entry) != second.ID {
			t.Fatalf("index entry = %q, want it to name the record that now holds the key", entry)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An index built lazily would read as "this key is free" for every record an
// upgrade inherited, which is exactly the duplicate upstream call the key is
// sent to prevent. So schema 40 builds it from what is already on disk.
func TestSchemaFortyBuildsTheIndexFromExistingRecords(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	ctx := context.Background()
	now := time.Now().UTC()
	keyHash := sha256.Sum256([]byte("written-before-the-index"))
	if _, err := store.PutProviderResource(ctx,
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_inherited", keyHash, now), 0); err != nil {
		t.Fatal(err)
	}
	path := store.db.Path()

	// Back to schema 39: no index bucket, no migration record, and a record
	// that has to be found without either.
	if err := store.update(func(tx *Tx) error {
		if err := tx.DeleteBucket(bucketProviderResourceIdem); err != nil {
			return err
		}
		if err := tx.Bucket(bucketMigrationHistory).Delete(versionKey(40)); err != nil {
			return err
		}
		var version [8]byte
		binary.BigEndian.PutUint64(version[:], 39)
		return tx.Bucket(bucketMeta).Put(keySchemaVersion, version[:])
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	migrated, err := openForTest(t, path)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if version, err := migrated.SchemaVersion(); err != nil || version != schemaVersion {
		t.Fatalf("schema = %d err = %v, want %d", version, err, schemaVersion)
	}
	found, ok, err := migrated.ProviderResourceByIdempotency(ctx, project.ID, domain.ResourceInferenceCall, keyHash)
	if err != nil || !ok || found.ID != "idm_inherited" {
		t.Fatalf("an inherited key was not indexed: found=%+v ok=%v err=%v", found, ok, err)
	}
}

// Outside a batch a lost race rolls back: committing the empty transaction
// instead would still write and sync a meta page for every losing duplicate.
func TestUnbatchedKeyConflictWritesNothing(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	if err := store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		return 1, nil
	}, func(context.Context, uint64) error { return nil }); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	keyHash := sha256.Sum256([]byte("replicated-key"))
	if _, err := store.PutProviderResource(context.Background(),
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_winner", keyHash, now), 0); err != nil {
		t.Fatal(err)
	}
	before := store.MetadataWriteStats()
	_, err := store.PutProviderResource(context.Background(),
		keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, "idm_loser", keyHash, now), 0)
	if !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("losing duplicate = %v, want ErrAlreadyExists", err)
	}
	if writes := store.MetadataWriteStats().PageWrites - before.PageWrites; writes != 0 {
		t.Fatalf("a lost race wrote %d pages", writes)
	}
}

func TestProviderResourceUpdatesPreserveIndexOwnership(t *testing.T) {
	store, instance, deployment, project := tombstoneChain(t)
	ctx := t.Context()
	create := func(id string) domain.ProviderResource {
		record := keyedResource(project.ID, instance.ID, deployment.ID, instance.ProfileID, id, sha256.Sum256([]byte(id)), time.Now().UTC())
		created, err := store.PutProviderResource(ctx, record, 0)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	first, second := create("idm_first"), create("idm_second")
	for _, hash := range [][32]byte{second.IdempotencyKeyHash, {}, sha256.Sum256([]byte("unused"))} {
		changed := first
		changed.IdempotencyKeyHash = hash
		if _, err := store.PutProviderResource(ctx, changed, first.Revision); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("changing an existing key returned %v", err)
		}
	}
	first.CreationStatus = "in_flight"
	before := journalHead(t, store)
	updated, err := store.PutProviderResource(ctx, first, first.Revision)
	if err != nil || updated.Revision != first.Revision+1 {
		t.Fatalf("update: revision=%d err=%v", updated.Revision, err)
	}
	for _, record := range []domain.ProviderResource{updated, second} {
		got, found, err := store.ProviderResourceByIdempotency(ctx, project.ID, record.Kind, record.IdempotencyKeyHash)
		if err != nil || !found || got.ID != record.ID || got.Revision != record.Revision {
			t.Fatalf("lost owner %s: found=%v id=%s revision=%d err=%v", record.ID, found, got.ID, got.Revision, err)
		}
	}
	ops := 0
	if _, err := metadatajournal.Replay(store.MetadataJournalPath(), testJournalKey(), func(record metadatajournal.Record) error {
		if record.Sequence > before.Sequence {
			ops += len(record.Ops)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ops != 1 {
		t.Fatalf("status update recorded %d operations, want just the resource", ops)
	}

	// A matching version and unchanged tuple are not enough if a damaged
	// index points elsewhere. Refuse the update without taking the key back.
	key := providerResourceIdemKey(project.ID, updated.Kind, updated.IdempotencyKeyHash)
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketProviderResourceIdem).Put(key, []byte(second.ID))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutProviderResource(ctx, updated, updated.Revision); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("updating a record without its index returned %v", err)
	}
	got, err := store.ProviderResource(ctx, project.ID, updated.ID)
	if err != nil || got.Revision != updated.Revision {
		t.Fatalf("rejected write changed record: revision=%d err=%v", got.Revision, err)
	}
}

func TestReleaseInferenceReservationOnlyDeletesOwnedRevision(t *testing.T) {
	s, p, d, project := tombstoneChain(t)
	ctx := t.Context()
	r := keyedResource(project.ID, p.ID, d.ID, p.ProfileID, "claim", [32]byte{42}, time.Now().UTC())
	put := func() {
		t.Helper()
		var err error
		r, err = s.PutProviderResource(ctx, r, r.Revision)
		if err != nil {
			t.Fatal(err)
		}
	}
	put()
	if err := s.ReleaseInferenceReservation(ctx, project.ID, r.ID, r.Revision); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.ProviderResourceByIdempotency(ctx, project.ID, r.Kind, r.IdempotencyKeyHash); found || err != nil {
		t.Fatalf("key retained after release: found=%v err=%v", found, err)
	}
	r.Revision = 0
	put()
	old := r.Revision
	put()
	reject := func(rev uint64) {
		t.Helper()
		if err := s.ReleaseInferenceReservation(ctx, project.ID, r.ID, rev); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("release revision %d: %v", rev, err)
		}
		if got, found, err := s.ProviderResourceByIdempotency(ctx, project.ID, r.Kind, r.IdempotencyKeyHash); !found || err != nil || got.Revision != r.Revision {
			t.Fatalf("lost claim: found=%v revision=%d err=%v", found, got.Revision, err)
		}
	}
	reject(0)
	reject(old)
	r.CreationStatus = "in_flight"
	put()
	reject(r.Revision)
}

// A retry can already own a key, or the attempt can already have committed
// its price. Both guards must survive coalescing with legitimate deletes.
func TestRefusalCleanupSharesCommitWithoutErasingSuccessors(t *testing.T) {
	s, p, d, project := tombstoneChain(t)
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := s.CreateDeploymentPriceVersion(ctx, newStoredPrice("price_refusal", d.ID, now.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"unused", "committed"} {
		_, _, pin, err := s.PrepareDeploymentPricePin(ctx, d.ID, id, now, time.Now(), 2*time.Second, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if id == "committed" {
			if _, err := s.CommitDeploymentPricePin(ctx, id, pin.SnapshotSHA256, 42, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, id := range []string{"abandoned", "reclaimed"} {
		r := keyedResource(project.ID, p.ID, d.ID, p.ProfileID, id, sha256.Sum256([]byte(id)), now)
		stored, err := s.PutProviderResource(ctx, r, 0)
		if err != nil {
			t.Fatal(err)
		}
		if id == "reclaimed" {
			if _, err := s.PutProviderResource(ctx, stored, stored.Revision); err != nil {
				t.Fatal(err)
			}
		}
	}
	calls := []struct {
		fn   func() error
		want error
	}{
		{func() error { return s.DeletePreparedDeploymentPricePin(ctx, "unused") }, nil},
		{func() error { return s.DeletePreparedDeploymentPricePin(ctx, "committed") }, domain.ErrPriceVersionUnavailable},
		{func() error { return s.ReleaseInferenceReservation(ctx, project.ID, "abandoned", 1) }, nil},
		{func() error { return s.ReleaseInferenceReservation(ctx, project.ID, "reclaimed", 1) }, ErrRevisionConflict},
		{func() error { return s.ReleaseInferenceReservation(ctx, project.ID, "gone", 1) }, ErrNotFound},
	}
	// Setup callers receive their results before runBatch records lastSize.
	// Wait for that drain to finish so it cannot overwrite our scheduling hint.
	s.batches.commit.Lock()
	s.batches.mu.Lock()
	s.batches.lastSize, s.batches.size, s.batches.delay = len(calls), len(calls), time.Second
	s.batches.mu.Unlock()
	s.batches.commit.Unlock()
	before, head := s.MetadataWriteStats(), journalHead(t, s)
	done := make(chan struct{}, len(calls))
	for i, c := range calls {
		go func() {
			if err := c.fn(); !errors.Is(err, c.want) {
				t.Errorf("call %d: got %v want %v", i, err, c.want)
			}
			done <- struct{}{}
		}()
	}
	for range calls {
		<-done
	}
	after := s.MetadataWriteStats()
	if after.BatchCalls-before.BatchCalls != uint64(len(calls)) || after.BatchTransactions-before.BatchTransactions != 1 || after.BatchRetries != before.BatchRetries || journalHead(t, s).Sequence != head.Sequence+1 {
		t.Fatalf("cleanup split or retried: calls=%d transactions=%d retries=%d frames=%d", after.BatchCalls-before.BatchCalls, after.BatchTransactions-before.BatchTransactions, after.BatchRetries-before.BatchRetries, journalHead(t, s).Sequence-head.Sequence)
	}
	if err := s.view(func(tx *Tx) error {
		pins := tx.Bucket(bucketDeploymentPricePins)
		if pins.Get([]byte("unused")) != nil || pins.Get([]byte("committed")) == nil {
			return errors.New("wrong pin removed")
		}
		for _, id := range []string{"abandoned", "reclaimed"} {
			index := providerResourceIdemKey(project.ID, domain.ResourceInferenceCall, sha256.Sum256([]byte(id)))
			live := id == "reclaimed"
			if (tx.Bucket(bucketProviderResources).Get([]byte(id)) != nil) != live || (string(tx.Bucket(bucketProviderResourceIdem).Get(index)) == id) != live {
				return errors.New("wrong claim or index removed")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The local coalescing hint must not change the HA write path. A cleanup
// has no confirmation requirement and cannot inherit another call's wait.
func TestReplicatedRefusalCleanupRemainsIndependent(t *testing.T) {
	s, p, d, project := tombstoneChain(t)
	ctx := t.Context()
	r, err := s.PutProviderResource(ctx, keyedResource(project.ID, p.ID, d.ID, p.ProfileID, "idle", [32]byte{7}, time.Now().UTC()), 0)
	if err != nil {
		t.Fatal(err)
	}
	var frames, waits int
	if err := s.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		frames++
		return uint64(frames), nil
	}, func(context.Context, uint64) error { waits++; return nil }); err != nil {
		t.Fatal(err)
	}
	s.batches.mu.Lock()
	s.batches.lastSize = largeGroup
	s.batches.mu.Unlock()
	before := s.MetadataWriteStats()
	if err := s.ReleaseInferenceReservation(ctx, project.ID, r.ID, r.Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePreparedDeploymentPricePin(ctx, "absent"); err != nil {
		t.Fatal(err)
	}
	if calls := s.MetadataWriteStats().BatchCalls - before.BatchCalls; calls != 0 || frames != 1 || waits != 0 {
		t.Fatalf("batched=%d frames=%d waits=%d", calls, frames, waits)
	}
}

func TestDispatchAndPriceCommitAreAtomic(t *testing.T) {
	s, p, d, project := tombstoneChain(t)
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := s.CreateDeploymentPriceVersion(ctx, newStoredPrice("price_dispatch", d.ID, now.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	_, _, pin, err := s.PrepareDeploymentPricePin(ctx, d.ID, "att_dispatch", now, time.Now(), 2*time.Second, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r := keyedResource(project.ID, p.ID, d.ID, p.ProfileID, "idm_dispatch", sha256.Sum256([]byte("key")), now)
	r.ReservedBy = "owner"
	r, err = s.PutProviderResource(ctx, r, 0)
	if err != nil {
		t.Fatal(err)
	}
	seedPricingDeployment(t, s, "dep_other", 0, 0, 0)
	if _, err := s.CreateDeploymentPriceVersion(ctx, newStoredPrice("price_other", "dep_other", now.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	_, _, other, err := s.PrepareDeploymentPricePin(ctx, "dep_other", "att_other", now, time.Now(), 2*time.Second, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	second := r
	second.ID, second.IdempotencyKeyHash, second.Revision = "idm_other", sha256.Sum256([]byte("second")), 0
	second, err = s.PutProviderResource(ctx, second, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.MetadataJournalState()
	if err != nil {
		t.Fatal(err)
	}
	try := func(claim domain.ProviderResource, intent domain.PricePinIntent, want error) {
		t.Helper()
		if _, err := s.CommitInferenceDispatch(ctx, claim, intent, 42, now); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	stale := r
	stale.Revision++
	try(stale, pin, ErrRevisionConflict)
	stale = r
	stale.ReservedBy = "other"
	try(stale, pin, ErrIdempotencyConflict)
	bad := pin
	bad.SnapshotSHA256 = "bad"
	try(r, bad, ErrIdempotencyConflict)
	// Fail after writing the pin, but before writing the dispatch.
	bad = other
	bad.DeploymentID = d.ID
	try(r, bad, ErrIdempotencyConflict)
	stale = r
	stale.RequestFingerprint = sha256.Sum256([]byte("wrong body"))
	try(stale, pin, ErrIdempotencyConflict)
	got, err := s.ProviderResource(ctx, r.ProjectID, r.ID)
	if err != nil || got.CreationStatus != "reserved" || got.Revision != r.Revision {
		t.Fatalf("claim=%v err=%v", got.CreationStatus, err)
	}
	var durable, confirmed int
	if err := s.SetMetadataJournalAfterDurable(func(batch metadatajournal.DurableBatch) (uint64, error) {
		durable++
		return 97, nil
	}, func(ctx context.Context, index uint64) error {
		confirmed++
		if index != 97 {
			return errors.New("wrong dispatch receipt")
		}
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	marked, err := s.CommitInferenceDispatch(ctx, r, pin, 42, now)
	if err != nil || marked.Revision != r.Revision+1 || marked.CreationStatus != "in_flight" {
		t.Fatalf("claim=%v err=%v", marked.CreationStatus, err)
	}
	try(r, pin, ErrRevisionConflict)
	try(second, pin, ErrIdempotencyConflict)
	if durable != 1 || confirmed != 1 {
		t.Fatalf("dispatch frames=%d confirmations=%d, want one shared confirmed frame", durable, confirmed)
	}
	committed, err := s.CommitDeploymentPricePin(ctx, pin.AttemptID, pin.SnapshotSHA256, 42, now)
	if err != nil || committed.State != domain.PricePinCommitted {
		t.Fatalf("pin=%v err=%v", committed.State, err)
	}
	after, err := s.MetadataJournalState()
	if err != nil || after.Sequence != before.Sequence+1 {
		t.Fatalf("journal advanced by %d, want 1: %v", after.Sequence-before.Sequence, err)
	}
}
