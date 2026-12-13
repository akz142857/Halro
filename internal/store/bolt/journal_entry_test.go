package bolt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/metadatajournal"
	bbolt "go.etcd.io/bbolt"
)

func journalHead(t *testing.T, store *Store) metadatajournal.Head {
	t.Helper()
	head, err := metadatajournal.Verify(store.MetadataJournalPath(), testJournalKey())
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func TestAuthorityWithdrawalWaitsOnlyAfterProjectionCommit(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	var nextIndex uint64
	var waited []uint64
	if err := store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		nextIndex++
		return nextIndex, nil
	}, func(_ context.Context, index uint64) error {
		var raw []byte
		if err := store.view(func(tx *Tx) error {
			raw = append([]byte(nil), tx.Bucket(bucketGatewayKeys).Get([]byte("key-1"))...)
			return nil
		}); err != nil {
			return err
		}
		if !strings.Contains(string(raw), `"enabled":false`) {
			return errors.New("confirmation wait ran before the bbolt projection committed")
		}
		waited = append(waited, index)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketMeta).Put(keyRuntimeSettings, []byte("value"))
	}); err != nil {
		t.Fatal(err)
	}
	if len(waited) != 0 {
		t.Fatalf("ordinary metadata waited at indexes %v", waited)
	}
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketGatewayKeys).Put([]byte("key-1"), []byte(`{"enabled":false}`))
	}); err != nil {
		t.Fatal(err)
	}
	if len(waited) != 1 || waited[0] != 2 {
		t.Fatalf("withdrawal waits=%v, want [2]", waited)
	}
}

func TestAuthorityWithdrawalConfirmationUsesTheRequestContext(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	project := domain.Project{ID: "prj_cancel", Name: "cancel", Enabled: true}
	var err error
	project, err = store.PutProject(context.Background(), project, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	if err := store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		return 17, nil
	}, func(ctx context.Context, index uint64) error {
		if index != 17 {
			t.Fatalf("confirmation index=%d, want 17", index)
		}
		close(waiting)
		<-ctx.Done()
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	project.Enabled = false
	go func() {
		_, err := store.PutProject(ctx, project, project.Revision, nil)
		done <- err
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("authority withdrawal did not reach its confirmation wait")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("withdrawal returned %v, want context cancellation", err)
	}
	stored, err := store.GetProject(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Enabled {
		t.Fatal("request cancellation rolled back a withdrawal that had already committed")
	}
}

func TestAuthorityTighteningClassificationCoversPromotionFailOpenWrites(t *testing.T) {
	tests := []struct {
		name     string
		bucket   []byte
		previous string
		value    string
		want     bool
	}{
		{name: "new enabled project is additive", bucket: bucketProjects, value: `{"enabled":true}`, want: false},
		{name: "existing project may tighten limits", bucket: bucketProjects, previous: `{"enabled":true,"rpm":100}`, value: `{"enabled":true,"rpm":50}`, want: true},
		{name: "existing gateway key may lose a scope", bucket: bucketGatewayKeys, previous: `{"enabled":true,"scopes":["inference","governance:read"]}`, value: `{"enabled":true,"scopes":["inference"]}`, want: true},
		{name: "token guard policy may tighten", bucket: bucketTokenGuardPolicies, value: `{"enabled":true}`, want: true},
		{name: "redaction rule may be added", bucket: bucketRedactionPolicies, value: `{"enabled":true}`, want: true},
		{name: "existing admin may rotate password", bucket: bucketAdminUsers, previous: `{"role":"admin","password_hash":"old"}`, value: `{"role":"admin","password_hash":"new"}`, want: true},
		{name: "new MFA authenticator is additive", bucket: bucketAdminMFAAuthenticators, value: `{"status":"pending"}`, want: false},
		{name: "existing MFA authenticator may advance the TOTP watermark", bucket: bucketAdminMFAAuthenticators, previous: `{"status":"active","last_accepted_time_step":41}`, value: `{"status":"active","last_accepted_time_step":42}`, want: true},
		{name: "new MFA challenge is additive", bucket: bucketAdminMFAChallenges, value: `{"claimed":false}`, want: false},
		{name: "existing MFA challenge claim is one time", bucket: bucketAdminMFAChallenges, previous: `{"claimed":false}`, value: `{"claimed":true}`, want: true},
		{name: "reserved provider resource has not reached upstream", bucket: bucketProviderResources, value: `{"creation_status":"reserved"}`, want: false},
		{name: "in flight provider resource gates upstream dispatch", bucket: bucketProviderResources, previous: `{"creation_status":"reserved"}`, value: `{"creation_status":"in_flight"}`, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := metadataOpRequiresConfirmation(
				metadatajournal.OpPut, []string{string(test.bucket)}, test.previous != "", []byte(test.value),
			)
			if got != test.want {
				t.Fatalf("requires confirmation=%t, want %t", got, test.want)
			}
		})
	}
}

func TestAuthorityWithdrawingDeletesRequireConfirmation(t *testing.T) {
	for _, bucket := range [][]byte{bucketAdminSessions, bucketAdminMFAChallenges} {
		if !metadataOpRequiresConfirmation(metadatajournal.OpDelete, []string{string(bucket)}, true, nil) {
			t.Fatalf("delete from %q did not require confirmation", bucket)
		}
	}
}

func TestAdminOneTimeStateTransitionsWaitForConfirmation(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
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
	challengeHash := [32]byte{1}
	challenge := domain.AdminMFAChallenge{
		IDHash: challengeHash, Username: "admin", Purpose: domain.AdminMFAChallengeLogin,
		CreatedAt: now, ExpiresAt: now.Add(time.Minute), AttemptsRemaining: 3, SessionGeneration: 1,
	}
	if err := store.PutAdminMFAChallenge(context.Background(), challenge); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 0 {
		t.Fatalf("new challenge unexpectedly waited: %v", waits)
	}
	if _, err := store.ClaimAdminMFAChallenge(context.Background(), challengeHash, now); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 {
		t.Fatalf("challenge claim waits=%v, want one", waits)
	}
	if err := store.CompleteAdminMFAChallenge(context.Background(), challengeHash); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 2 {
		t.Fatalf("challenge completion waits=%v, want two", waits)
	}

	confirmedAt := now
	authenticator := domain.AdminMFAAuthenticator{
		ID: "mfa_confirm", Username: "admin", Name: "phone", Type: domain.AdminMFATypeTOTP,
		SecretCiphertext: []byte("sealed"), Status: domain.AdminMFAStatusActive,
		CreatedAt: now, ConfirmedAt: &confirmedAt,
	}
	storedAuthenticator, err := store.PutAdminMFAAuthenticator(context.Background(), authenticator, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 2 {
		t.Fatalf("new authenticator unexpectedly waited: %v", waits)
	}
	if err := store.AcceptAdminMFATimeStep(context.Background(), "admin", storedAuthenticator.ID, 42, now); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 3 {
		t.Fatalf("TOTP consumption waits=%v, want three", waits)
	}

	sessionHash := [32]byte{2}
	session := domain.AdminSession{
		IDHash: sessionHash, Username: "admin", Generation: 1, CreatedAt: now, LastSeenAt: now,
		AbsoluteExpiresAt: now.Add(time.Hour), IdleExpiresAt: now.Add(15 * time.Minute),
	}
	if err := store.PutAdminSession(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 3 {
		t.Fatalf("new session unexpectedly waited: %v", waits)
	}
	if err := store.DeleteAdminSession(context.Background(), sessionHash); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 4 {
		t.Fatalf("session revocation waits=%v, want four", waits)
	}
}

func TestProviderInFlightBoundaryWaitsForConfirmation(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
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
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketProviderResources).Put([]byte("idm_1"), []byte(`{"creation_status":"reserved"}`))
	}); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 0 {
		t.Fatalf("reservation unexpectedly waited: %v", waits)
	}
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketProviderResources).Put([]byte("idm_1"), []byte(`{"creation_status":"in_flight"}`))
	}); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 2 {
		t.Fatalf("in-flight boundary waits=%v, want [2]", waits)
	}
}

func TestCursorDeleteRecordsAndConfirmsMFARevocation(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	var waits []uint64
	var index uint64
	if err := store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		index++
		return index, nil
	}, func(_ context.Context, confirmed uint64) error {
		waits = append(waits, confirmed)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key := []byte("admin\x00code")
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketAdminMFARecoveryCodes).Put(key, []byte(`{"used_at":null}`))
	}); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 0 {
		t.Fatalf("additive recovery code waited at %v", waits)
	}
	if err := store.updateContext(context.Background(), func(tx *Tx) error {
		cursor := tx.Bucket(bucketAdminMFARecoveryCodes).Cursor()
		found, _ := cursor.Seek([]byte("admin\x00"))
		if string(found) != string(key) {
			return errors.New("recovery code cursor did not find seeded key")
		}
		return cursor.Delete()
	}); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0] != 2 {
		t.Fatalf("MFA revocation waits=%v, want [2]", waits)
	}
	var last metadatajournal.Record
	_, err := metadatajournal.Replay(store.MetadataJournalPath(), testJournalKey(), func(record metadatajournal.Record) error {
		if record.Kind == metadatajournal.KindOperations {
			last = record
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(last.Ops) != 1 || last.Ops[0].Kind != metadatajournal.OpDelete || string(last.Ops[0].Key) != string(key) {
		t.Fatalf("last MFA journal operations=%#v", last.Ops)
	}
}

func appliedSequence(t *testing.T, store *Store) uint64 {
	t.Helper()
	state, err := store.MetadataJournalState()
	if err != nil {
		t.Fatal(err)
	}
	return state.Applied
}

// TestAnAuthoritativeWriteRecordsAFrameBeforeItCommits is the ordering the
// whole design rests on. The projection is level with the journal or behind it,
// never ahead: a crash between the fsync and the commit is recoverable, and the
// reverse — a committed write no log describes — is not.
func TestAnAuthoritativeWriteRecordsAFrameBeforeItCommits(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	before := journalHead(t, store)
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	after := journalHead(t, store)
	if after.Sequence != before.Sequence+1 {
		t.Fatalf("a project write moved the journal from %d to %d", before.Sequence, after.Sequence)
	}
	if applied := appliedSequence(t, store); applied != after.Sequence {
		t.Fatalf("the projection is at %d and the journal at %d", applied, after.Sequence)
	}
}

// TestNodeDerivedWritesRecordNothing. A Replica advances its own checkpoints
// from its own Ledger, so shipping the Primary's would state one node's
// observations as another's — and it would put the request path's per-minute
// checkpoint writes into a log that is supposed to carry authoritative changes.
func TestNodeDerivedWritesRecordNothing(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	before := journalHead(t, store)
	if err := store.PutRouteSuspension(context.Background(), domain.RouteSuspension{
		ScopeKind: "deployment", ScopeKey: "dep_1", Reason: "invalid_credential",
		ObservedAt: time.Now().UTC(), Indefinite: true,
	}); err != nil {
		t.Fatal(err)
	}
	if after := journalHead(t, store); after.Sequence != before.Sequence {
		t.Fatalf("a route suspension recorded a frame: %d -> %d", before.Sequence, after.Sequence)
	}
	// And it still committed.
	rows, err := store.ListRouteSuspensions(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
}

// TestAnUnclassifiedBucketIsRefusedRatherThanRecordedOrDropped. Guessing in the
// node-local direction drops an authoritative write from the log and nothing
// says so until a failover; guessing the other way ships bytes that should stay
// local. There is no third answer, so there is no default.
func TestAnUnclassifiedBucketIsRefusedRatherThanRecordedOrDropped(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	err := store.update(func(tx *Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("a_bucket_nobody_classified"))
		if err != nil {
			return err
		}
		return bucket.Put([]byte("k"), []byte("v"))
	})
	if err == nil || !strings.Contains(err.Error(), "no journal class") {
		t.Fatalf("an unclassified bucket was accepted: %v", err)
	}
	// And the transaction rolled back rather than leaving the bucket behind.
	if err := store.view(func(tx *Tx) error {
		if tx.Bucket([]byte("a_bucket_nobody_classified")) != nil {
			return errors.New("the refused transaction left its bucket behind")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestACrashBetweenTheFrameAndTheCommitIsReplayed.
//
// Simulated by rewinding the projection's recorded position, which is exactly
// the state such a crash leaves: the frame is on disk and the transaction that
// would have advanced the position never committed.
func TestACrashBetweenTheFrameAndTheCommitIsReplayed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	for _, id := range []string{"prj_1", "prj_2", "prj_3"} {
		if _, err := store.PutProject(context.Background(), domain.Project{
			ID: id, Name: id, Enabled: true,
		}, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	head := journalHead(t, store)
	// Rewind the position by two transactions and remove what they wrote, so
	// the replay has something observable to restore.
	if err := store.db.Update(func(tx *bbolt.Tx) error {
		meta := tx.Bucket(bucketMeta)
		if err := meta.Put(keyAppliedJournalSequence, encodeUint64(head.Sequence-2)); err != nil {
			return err
		}
		projects := tx.Bucket(bucketProjects)
		if err := projects.Delete([]byte("prj_2")); err != nil {
			return err
		}
		return projects.Delete([]byte("prj_3"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	state, err := reopened.AttachMetadataJournal(testJournalKey(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if state.Replayed != 2 {
		t.Fatalf("replayed %d transactions, want 2", state.Replayed)
	}
	if state.Applied != head.Sequence {
		t.Fatalf("the projection is at %d and the journal at %d", state.Applied, head.Sequence)
	}
	for _, id := range []string{"prj_1", "prj_2", "prj_3"} {
		if _, err := reopened.GetProject(context.Background(), id); err != nil {
			t.Fatalf("project %s did not come back from the journal: %v", id, err)
		}
	}
}

// TestReplayIsIdempotent. An interrupted replay simply happens again on the
// next start, which is only safe because every recorded operation is idempotent
// by construction.
func TestReplayIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	head := journalHead(t, store)
	for range 3 {
		if err := store.db.Update(func(tx *bbolt.Tx) error {
			return tx.Bucket(bucketMeta).Put(keyAppliedJournalSequence, encodeUint64(0))
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store = openJournalledStore(t, path)
		if applied := appliedSequence(t, store); applied != head.Sequence {
			t.Fatalf("after a repeated replay the projection is at %d, want %d", applied, head.Sequence)
		}
		project, err := store.GetProject(context.Background(), "prj_1")
		if err != nil || project.Name != "one" {
			t.Fatalf("repeated replay changed the record: %#v %v", project, err)
		}
	}
}

// TestAProjectionAheadOfItsJournalFailsClosed.
//
// No ordering this code performs can produce it, so it means a directory that
// was edited, restored by hand, or written by another binary. Trusting the
// projection would discard recorded writes; replaying over it could overwrite
// newer state. Refusing to open is the only answer that loses nothing.
func TestAProjectionAheadOfItsJournalFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketMeta).Put(keyAppliedJournalSequence, encodeUint64(9999))
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	_, err = reopened.AttachMetadataJournal(testJournalKey(), "test")
	if !errors.Is(err, ErrJournalDiverged) {
		t.Fatalf("a projection ahead of its journal opened: %v", err)
	}
}

// TestAnEpochMismatchFailsClosed. A database following one epoch and a file
// holding another describe different projections, and nothing in this process
// can decide which is right.
func TestAnEpochMismatchFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	if err := store.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bucketMeta).Put(keyMetadataJournalEpoch, encodeUint64(7))
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.AttachMetadataJournal(testJournalKey(), "test"); !errors.Is(err, ErrJournalDiverged) {
		t.Fatalf("an epoch mismatch opened: %v", err)
	}
}

// TestAMissingJournalOnADatabaseThatFollowedOneFailsClosed. The file being gone
// is not the same as never having had one: the projection records a position in
// a chain, and a silently fresh epoch would discard whatever that chain still
// described.
func TestAMissingJournalOnADatabaseThatFollowedOneFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	journalPath := store.MetadataJournalPath()
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	state, err := reopened.AttachMetadataJournal(testJournalKey(), "test")
	if err != nil {
		t.Fatal(err)
	}
	// A new epoch, not a continuation: the previous one's frames are gone and
	// this database is the new epoch's starting state.
	if !state.StartedEpoch || state.Epoch != 2 {
		t.Fatalf("a missing journal did not open a new epoch: %+v", state)
	}
}

// TestBatchedWritesShareOneFrame is what the coalescing layer buys: the frame
// and its fsync are per transaction, not per caller.
func TestBatchedWritesShareOneFrame(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	before := journalHead(t, store)
	var group sync.WaitGroup
	errs := make([]error, 16)
	for index := range errs {
		group.Add(1)
		go func() {
			defer group.Done()
			errs[index] = store.batch(func(tx *Tx) error {
				return tx.Bucket(bucketRedactionPolicies).Put(
					[]byte{byte(index)}, []byte("policy"))
			})
		}()
	}
	group.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("batched write %d failed: %v", index, err)
		}
	}
	after := journalHead(t, store)
	if after.Sequence-before.Sequence >= uint64(len(errs)) {
		t.Fatalf("16 batched writes produced %d frames; nothing coalesced", after.Sequence-before.Sequence)
	}
	if applied := appliedSequence(t, store); applied != after.Sequence {
		t.Fatalf("the projection is at %d and the journal at %d", applied, after.Sequence)
	}
}

// TestCallersQueuedBehindACommitShareTheNextOne pins the group commit. Callers
// that arrive while a transaction is committing, each far enough apart to get
// a delay timer of its own, must all go into the next transaction. Taking the
// queue before the commit turn put each of them in a transaction of its own,
// lined up behind the writer — the convoy that halved throughput at 64
// workers.
func TestCallersQueuedBehindACommitShareTheNextOne(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	release := make(chan struct{})
	entered := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- store.batch(func(tx *Tx) error {
			close(entered)
			<-release
			return tx.Bucket(bucketRedactionPolicies).Put([]byte("first"), []byte("policy"))
		})
	}()
	<-entered
	before := store.batchTransactions.Load()
	const queued = 6
	var group sync.WaitGroup
	errs := make([]error, queued)
	for index := range errs {
		group.Add(1)
		go func() {
			defer group.Done()
			errs[index] = store.batch(func(tx *Tx) error {
				return tx.Bucket(bucketRedactionPolicies).Put([]byte{byte(index)}, []byte("policy"))
			})
		}()
		// Leave more than a base window between arrivals while the first
		// transaction is still holding the writer.
		time.Sleep(10 * store.batches.delay)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	group.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("queued write %d failed: %v", index, err)
		}
	}
	// The first transaction, then one for everything that queued behind it.
	if got := store.batchTransactions.Load() - before; got != 2 {
		t.Fatalf("%d callers queued behind a commit took %d transactions, want 2 (the held one and one more)", queued, got)
	}
	// Callers receive their outcomes before the writer updates its history.
	store.batches.commit.Lock()
	got := store.batches.lastSize
	store.batches.commit.Unlock()
	if got != 1+queued {
		t.Fatalf("remembered %d callers, want the whole drain of %d", got, 1+queued)
	}
}

// TestAFailingBatchSiblingDoesNotReachTheJournal.
//
// The property db.Batch had and this layer has to keep: one caller's error
// cannot fail another's write. What is new is the second half — the failed
// attempt's operations must never be recorded, because the transaction that
// would have committed them was rolled back.
func TestAFailingBatchSiblingDoesNotReachTheJournal(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	poison := errors.New("poisoned batch sibling")
	var group sync.WaitGroup
	results := make([]error, 4)
	group.Add(len(results))
	for index := range results {
		go func() {
			defer group.Done()
			results[index] = store.batch(func(tx *Tx) error {
				if index == 1 {
					// Write first, then fail: the rollback has to undo this.
					if err := tx.Bucket(bucketRedactionPolicies).Put([]byte("poisoned"), []byte("x")); err != nil {
						return err
					}
					return poison
				}
				return tx.Bucket(bucketRedactionPolicies).Put([]byte{byte(index)}, []byte("policy"))
			})
		}()
	}
	group.Wait()
	for index, err := range results {
		if index == 1 {
			if !errors.Is(err, poison) {
				t.Fatalf("the poisoned caller got %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("sibling %d was failed by the poisoned caller: %v", index, err)
		}
	}
	if err := store.view(func(tx *Tx) error {
		if tx.Bucket(bucketRedactionPolicies).Get([]byte("poisoned")) != nil {
			return errors.New("the failed callback's write survived")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := metadatajournal.Replay(store.MetadataJournalPath(), testJournalKey(),
		func(record metadatajournal.Record) error {
			for _, op := range record.Ops {
				if string(op.Key) == "poisoned" {
					return errors.New("the failed callback's operation reached the journal")
				}
			}
			return nil
		}); err != nil {
		t.Fatal(err)
	}
}

// TestTrimKeepsTheProjectionReadable. The journal is on the request path — two
// price-pin frames per Attempt with a Deployment — so a file that never shrinks
// grows with traffic rather than with administration.
func TestTrimKeepsTheProjectionReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	for index := range 12 {
		if _, err := store.PutProject(context.Background(), domain.Project{
			ID: "prj_" + string(rune('a'+index)), Name: "p", Enabled: true,
		}, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	applied := appliedSequence(t, store)
	state, err := store.TrimMetadataJournal(applied - 4)
	if err != nil {
		t.Fatal(err)
	}
	if state.TrimmedThrough != applied-4 {
		t.Fatalf("trim reported %+v", state)
	}
	// The projection is intact and still writable afterwards.
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_after", Name: "after", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openJournalledStore(t, path)
	if _, err := reopened.GetProject(context.Background(), "prj_after"); err != nil {
		t.Fatal(err)
	}
}

// TestTrimRefusesToOutrunTheProjection. Dropping frames the projection has not
// applied would leave a gap nothing can replay.
func TestTrimRefusesToOutrunTheProjection(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TrimMetadataJournal(appliedSequence(t, store) + 1); err == nil {
		t.Fatal("a trim past the projection was accepted")
	}
}

// TestAWholeFilePublishRecordsNothing. A staged database is how the next
// projection is built, not an operation inside one — the rename is what starts
// the next epoch.
func TestAWholeFilePublishRecordsNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store, err := OpenForWholeFilePublish(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatalf("a staged publish was refused: %v", err)
	}
	if _, err := os.Stat(store.MetadataJournalPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a staged publish created a journal: %v", err)
	}
}

// TestTheJournalIsRefusedWithoutAnAttach is the fail-closed gate itself: a
// write that exists in the projection and in no log is precisely the state the
// journal exists to make impossible.
func TestTheJournalIsRefusedWithoutAnAttach(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, err = store.PutProject(context.Background(), domain.Project{
		ID: "prj_1", Name: "one", Enabled: true,
	}, 0, nil)
	if !errors.Is(err, ErrJournalUnavailable) {
		t.Fatalf("an unrecorded authoritative write was accepted: %v", err)
	}
	// Node-derived writes still work: they record nothing by construction, so
	// there is nothing for a missing journal to fail to record.
	if err := store.PutRouteSuspension(context.Background(), domain.RouteSuspension{
		ScopeKind: "deployment", ScopeKey: "dep_1", Reason: "invalid_credential",
		ObservedAt: time.Now().UTC(), Indefinite: true,
	}); err != nil {
		t.Fatalf("a node-derived write needed a journal: %v", err)
	}
}

func TestTrimPreservesReplicationHooksAndFailureSafety(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	var afterDurableCalls atomic.Int64
	var waitConfirmedCalls atomic.Int64
	if err := store.SetMetadataJournalAfterDurable(
		func(metadatajournal.DurableBatch) (uint64, error) {
			return uint64(afterDurableCalls.Add(1)), nil
		},
		func(context.Context, uint64) error {
			waitConfirmedCalls.Add(1)
			return nil
		},
	); err != nil {
		t.Fatal(err)
	}
	prj, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_ha", Name: "ha", Enabled: true,
	}, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_ha_2", Name: "ha2", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutProject(context.Background(), domain.Project{
		ID: "prj_ha_3", Name: "ha3", Enabled: true,
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
	applied := appliedSequence(t, store)
	if _, err := store.TrimMetadataJournal(applied - 1); err != nil {
		t.Fatalf("first trim failed: %v", err)
	}
	// A failing trim (regressing below TrimmedThrough > 0) must NOT leave the
	// journal closed or nil.
	if _, err := store.TrimMetadataJournal(applied - 2); err == nil {
		t.Fatal("expected regressive trim to fail")
	}
	beforeDurable := afterDurableCalls.Load()
	beforeWait := waitConfirmedCalls.Load()
	// Authority-withdrawing update (disabling an existing project) must still
	// invoke BOTH afterDurable and waitConfirmed after the trim + failed trim.
	prj.Enabled = false
	if _, err := store.PutProject(context.Background(), prj, prj.Revision, nil); err != nil {
		t.Fatalf("write after trim failed: %v", err)
	}
	if afterDurableCalls.Load() != beforeDurable+1 {
		t.Fatalf("afterDurable calls after trim: got %d, want %d", afterDurableCalls.Load(), beforeDurable+1)
	}
	if waitConfirmedCalls.Load() != beforeWait+1 {
		t.Fatalf("waitConfirmed calls after trim: got %d, want %d", waitConfirmedCalls.Load(), beforeWait+1)
	}
}

func TestTrimConcurrentWithWritesHasNoRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	store := openJournalledStore(t, path)
	for index := range 10 {
		if _, err := store.PutProject(context.Background(), domain.Project{
			ID: fmt.Sprintf("prj_seed_%d", index), Name: "seed", Enabled: true,
		}, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	stop := make(chan struct{})
	for worker := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := store.PutProject(context.Background(), domain.Project{
					ID: fmt.Sprintf("prj_w%d_%d", worker, i), Name: "w", Enabled: true,
				}, 0, nil); err != nil {
					errCh <- err
					return
				}
			}
		}(worker)
	}
	for range 3 {
		state, err := store.MetadataJournalState()
		if err != nil {
			errCh <- err
			break
		}
		if state.Applied > state.TrimmedThrough {
			if _, err := store.TrimMetadataJournal(state.Applied); err != nil {
				errCh <- err
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent trim/write failed: %v", err)
	}
}

// A successful callback need not have changed anything. In particular,
// idempotent cleanup and a batch consisting entirely of duplicates must
// not write a new meta page. Local-only writes still need a real commit.
func TestEmptyMetadataUpdateDoesNotPublish(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	before := store.MetadataWriteStats()
	head := journalHead(t, store)
	if err := store.DeletePreparedDeploymentPricePin(t.Context(), "absent"); err != nil {
		t.Fatal(err)
	}
	if err := store.batch(func(*Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if writes := store.MetadataWriteStats().PageWrites - before.PageWrites; writes != 0 {
		t.Fatalf("empty transactions wrote %d pages", writes)
	}
	if err := store.update(func(tx *Tx) error {
		return tx.Bucket(bucketMeta).Put(keyShutdownTruncatedAttempts, encodeUint64(7))
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.view(func(tx *Tx) error {
		if n, ok := decodeUint64(tx.Bucket(bucketMeta).Get(keyShutdownTruncatedAttempts)); !ok || n != 7 {
			return errors.New("node-local write was lost")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := journalHead(t, store); got.Sequence != head.Sequence {
		t.Fatalf("empty or local-only update changed journal sequence %d to %d", head.Sequence, got.Sequence)
	}
}

func BenchmarkAbsentPricePinCleanup(b *testing.B) {
	store := benchmarkStore(b)
	b.ReportAllocs()
	for b.Loop() {
		if err := store.DeletePreparedDeploymentPricePin(b.Context(), "absent"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBatchWindowIsBoundedAndDoesNotSlide(t *testing.T) {
	const base = 250 * time.Microsecond
	for _, tc := range []struct {
		name     string
		lastSize int
		cost     time.Duration
		trigger  int
		want     time.Duration
	}{
		{"cold", 0, 0, 2, 4 * time.Millisecond},
		{"fast storage", 60, 500 * time.Microsecond, 0, base},
		{"single then burst", 1, 8 * time.Millisecond, 2, 2 * time.Millisecond},
		{"steady small group", 8, 12 * time.Millisecond, 16, 3 * time.Millisecond},
		{"returning wave", 32, 100 * time.Millisecond, 1, 4 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := batchState{delay: base, lastSize: tc.lastSize, lastCost: tc.cost}
			for n := 1; n < metadataBatchSize; n++ {
				want := time.Duration(base)
				if n == tc.trigger {
					want = tc.want
				}
				if got := q.window(n, batchFollowup); got != want {
					t.Fatalf("size %d: delay %v, want %v", n, got, want)
				}
			}
		})
	}
	q := batchState{delay: base, lastSize: 32, lastCost: 100 * time.Millisecond}
	if got := q.window(1, batchClaim); got != 9*time.Millisecond {
		t.Fatalf("new claim burst delay = %v", got)
	}
	if got := q.window(1, batchCompletion); got != 12*time.Millisecond {
		t.Fatalf("completion ceiling = %v", got)
	}
	if got := q.window(2, batchCompletion); got != base {
		t.Fatalf("completion window extended twice: %v", got)
	}
	q.lastCost = 6 * time.Millisecond
	if got := q.window(1, batchClaim); got != 3*time.Millisecond {
		t.Fatalf("new claim delay on faster storage = %v", got)
	}
	if got := q.window(1, batchCompletion); got != q.lastCost {
		t.Fatalf("completion on faster storage = %v", got)
	}
	q.lastSize = 1
	if got := q.window(1, batchCompletion); got != base {
		t.Fatalf("serial completion delay = %v", got)
	}
	q.replicated, q.lastSize, q.lastCost = true, 64, 50*time.Millisecond
	for _, phase := range []batchPhase{batchClaim, batchFollowup, batchCompletion} {
		for n := 1; n <= 64; n++ {
			want := base
			if n == 1 {
				want = 12 * time.Millisecond
			}
			if got := q.window(n, phase); got != want {
				t.Fatalf("phase=%d n=%d window=%v want=%v", phase, n, got, want)
			}
		}
	}
	q.lastCost = 3 * time.Millisecond
	if q.window(1, batchFollowup) != q.lastCost {
		t.Fatal("ignored measured commit cost")
	}

}

// Force a partial last group and a failed callback in the first group.
// Its retry must not overwrite any callback or response in the pending tail.
func TestBatchDrainKeepsQueuedTailAcrossRetry(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	s.batches.size = 3
	bad := errors.New("intentional failure")
	var calls []*batchCall
	for i := range 8 {
		calls = append(calls, &batchCall{
			fn: func(tx *Tx) error {
				if i == 1 {
					return bad
				}
				return tx.Bucket(bucketRedactionPolicies).Put([]byte{byte(i)}, []byte("policy"))
			},
			done: make(chan batchOutcome, 2),
		})
	}
	s.batches.pending = append([]*batchCall(nil), calls...)
	before := s.MetadataWriteStats()
	s.runBatch()
	if s.batches.lastSize != s.batches.size {
		t.Fatalf("partial tail replaced the capped drain size: got %d", s.batches.lastSize)
	}
	after := s.MetadataWriteStats()
	if after.BatchTransactions-before.BatchTransactions != 3 || after.BatchRetries-before.BatchRetries != 1 {
		t.Fatalf("unexpected batch statistics before=%+v after=%+v", before, after)
	}
	if err := s.view(func(tx *Tx) error {
		for i, call := range calls {
			if len(call.done) != 1 {
				return fmt.Errorf("callback %d received %d outcomes", i, len(call.done))
			}
			got := <-call.done
			if (i == 1 && !errors.Is(got.err, bad)) || (i != 1 && got.err != nil) {
				return fmt.Errorf("callback %d: %v", i, got.err)
			}
			if present := tx.Bucket(bucketRedactionPolicies).Get([]byte{byte(i)}) != nil; present != (i != 1) {
				return fmt.Errorf("callback %d: present=%t", i, present)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The recorder and projection must commit the same bytes even when a caller
// reuses its encoding buffer for a second Put before the batch commits.
func TestMetadataProjectionOwnsPutBuffer(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	before := journalHead(t, s)
	if err := s.update(func(tx *Tx) error {
		b := tx.Bucket(bucketRedactionPolicies)
		buf := []byte("first")
		if err := b.Put([]byte("a"), buf); err != nil {
			return err
		}
		copy(buf, "other")
		return b.Put([]byte("b"), buf)
	}); err != nil {
		t.Fatal(err)
	}
	var ops []metadatajournal.Op
	if _, err := metadatajournal.Replay(s.MetadataJournalPath(), testJournalKey(), func(r metadatajournal.Record) error {
		if r.Sequence > before.Sequence {
			ops = append(ops, r.Ops...)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 || string(ops[0].Value) != "first" || string(ops[1].Value) != "other" {
		t.Fatalf("wrong journal values: %+v", ops)
	}
	if err := s.view(func(tx *Tx) error {
		for _, op := range ops {
			got := tx.Bucket(bucketRedactionPolicies).Get(op.Key)
			if string(got) != string(op.Value) {
				return fmt.Errorf("%q: projection=%q journal=%q", op.Key, got, op.Value)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A recorder refusal can happen after the underlying bucket changed. Even
// if the callback ignores it, no sibling Put may make that change durable.
func TestIgnoredRecorderErrorCannotPublish(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	before := journalHead(t, s)
	err := s.update(func(tx *Tx) error {
		_, _ = tx.CreateBucketIfNotExists([]byte("unclassified_table"))
		return tx.Bucket(bucketRedactionPolicies).Put([]byte("valid"), []byte("policy"))
	})
	if err == nil || !strings.Contains(err.Error(), "no journal class") {
		t.Fatalf("misclassified transaction returned %v", err)
	}
	if got := journalHead(t, s); got.Sequence != before.Sequence {
		t.Fatalf("refused transaction advanced sequence to %d", got.Sequence)
	}
	if err := s.view(func(tx *Tx) error {
		if tx.Bucket([]byte("unclassified_table")) != nil || tx.Bucket(bucketRedactionPolicies).Get([]byte("valid")) != nil {
			return errors.New("partial commit after a recorder error")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBatchFollowupCanFinishItsWindowEarly(t *testing.T) {
	q := batchState{size: metadataBatchSize, lastSize: 20}
	for n := 1; n <= metadataBatchSize; n++ {
		if q.ready(n, true) != (n == metadataBatchSize) {
			t.Fatalf("new claim ended collection early at %d", n)
		}
		if q.ready(n, false) != (n == 20 || n == metadataBatchSize) {
			t.Fatalf("unexpected follow-up trigger at %d", n)
		}
	}
	q.lastSize = 1
	if q.ready(1, false) {
		t.Fatal("single previous caller disabled batching")
	}
}

func TestRecorderFailureIsolatedInBatch(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	good := &batchCall{done: make(chan batchOutcome, 1), fn: func(tx *Tx) error {
		return tx.Bucket(bucketRedactionPolicies).Put([]byte("keep"), []byte("value"))
	}}
	bad := &batchCall{done: make(chan batchOutcome, 1), fn: func(tx *Tx) error {
		_, _ = tx.CreateBucketIfNotExists([]byte("unclassified_table"))
		return nil
	}}
	s.commitBatch([]*batchCall{good, bad})
	if err := (<-good.done).err; err != nil {
		t.Fatal(err)
	}
	if err := (<-bad.done).err; err == nil || !strings.Contains(err.Error(), "no journal class") {
		t.Fatalf("recorder failure not reported: %v", err)
	}
	if err := s.view(func(tx *Tx) error {
		if tx.Bucket([]byte("unclassified_table")) != nil || string(tx.Bucket(bucketRedactionPolicies).Get([]byte("keep"))) != "value" {
			return errors.New("retry did not isolate failed callback")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A failed bbolt commit can return control to a still-running process after
// the journal frame was synced. A later writer must never cover that gap
// with a higher applied sequence, or startup would skip the missing change.
func TestWriterCannotSkipAnUnappliedJournalFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.db")
	s := openJournalledStore(t, path)
	ctx := t.Context()
	write := func(id string) error {
		_, err := s.PutProject(ctx, domain.Project{ID: id, Name: id, Enabled: true}, 0, nil)
		return err
	}
	if err := write("first"); err != nil {
		t.Fatal(err)
	}
	head := journalHead(t, s)
	// Reproduce precisely the durable log and rolled-back projection, without
	// modifying or truncating the journal.
	if err := s.db.Update(func(tx *bbolt.Tx) error {
		if err := tx.Bucket(bucketProjects).Delete([]byte("first")); err != nil {
			return err
		}
		return tx.Bucket(bucketMeta).Put(keyAppliedJournalSequence, encodeUint64(head.Sequence-1))
	}); err != nil {
		t.Fatal(err)
	}
	if err := write("second"); !errors.Is(err, ErrJournalDiverged) {
		t.Errorf("direct write across gap: %v", err)
	}
	if err := s.batch(func(tx *Tx) error { return tx.Bucket(bucketRedactionPolicies).Put([]byte("sibling"), []byte("value")) }); !errors.Is(err, ErrJournalDiverged) {
		t.Errorf("batch across gap: %v", err)
	}
	if got := journalHead(t, s).Sequence; got != head.Sequence {
		t.Errorf("appended past gap: %d -> %d", head.Sequence, got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	state, err := reopened.AttachMetadataJournal(testJournalKey(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.GetProject(ctx, "first"); err != nil || state.Replayed != 1 {
		t.Fatalf("lost first frame: replayed=%d err=%v", state.Replayed, err)
	}
	if _, err := reopened.GetProject(ctx, "second"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed write survived: %v", err)
	}
	if _, err := reopened.PutProject(ctx, domain.Project{ID: "next", Name: "next", Enabled: true}, 0, nil); err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
}

func TestReplicatedInferenceBatchKeepsEachConfirmationBoundary(t *testing.T) {
	store := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	var writes, waits int
	if err := store.SetMetadataJournalAfterDurable(func(metadatajournal.DurableBatch) (uint64, error) {
		writes++
		return 55, nil
	}, func(ctx context.Context, index uint64) error {
		if index != 55 {
			t.Fatalf("replication index=%d", index)
		}
		waits++
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	makeCall := func(id, status string) *batchCall {
		return &batchCall{done: make(chan batchOutcome, 1), fn: func(tx *Tx) error {
			return tx.Bucket(bucketProviderResources).Put([]byte(id), []byte(fmt.Sprintf(`{"creation_status":%q}`, status)))
		}}
	}
	first, second, third := makeCall("a", "in_flight"), makeCall("b", "reserved"), makeCall("c", "in_flight")
	store.commitBatch([]*batchCall{first, second, third})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var failed *MetadataConfirmationError
	if err := store.finishBatchOutcome(ctx, <-first.done); !errors.As(err, &failed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("first confirmation=%v", err)
	}
	if err := store.finishBatchOutcome(ctx, <-second.done); err != nil {
		t.Fatalf("reserve inherited confirmation: %v", err)
	}
	if err := store.finishBatchOutcome(t.Context(), <-third.done); err != nil {
		t.Fatalf("sibling confirmation=%v", err)
	}
	if writes != 1 || waits != 2 {
		t.Fatalf("writes=%d waits=%d", writes, waits)
	}
}
