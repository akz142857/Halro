package bolt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/metadatajournal"
)

func TestDeferredQueueEmptySnapshot(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	check := func(project string, want int) {
		t.Helper()
		items, err := s.PendingDeferredResponses(t.Context(), project)
		if err != nil || len(items) != want {
			t.Fatalf("list %q = %d, want %d: %v", project, len(items), want, err)
		}
		n, err := s.CountPendingDeferredResponses(t.Context(), project)
		if err != nil || n != int64(want) {
			t.Fatalf("count %q = %d, want %d: %v", project, n, want, err)
		}
	}
	check("", 0)
	check("p", 0)
	write := func(status string) {
		t.Helper()
		data, err := json.Marshal(domain.ProviderResource{Kind: domain.ResourceDeferredResponse, ProjectID: "p", Status: status, SubmittedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.update(func(tx *Tx) error { return tx.Bucket(bucketProviderResources).Put([]byte("r"), data) }); err != nil {
			t.Fatal(err)
		}
	}
	write(domain.DeferredQueued)
	check("other", 0)
	check("", 1)
	check("p", 1)
	write(domain.DeferredInProgress)
	check("", 1)
	write(domain.DeferredCompleted)
	check("", 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.PendingDeferredResponses(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := s.update(func(tx *Tx) error { return tx.Bucket(bucketProviderResources).Put([]byte("broken"), []byte("{")) }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.PendingDeferredResponses(t.Context(), ""); err == nil {
			t.Fatal("corrupt scan cached as empty")
		}
	}
}

func TestDeferredQueueTracksOnlyConsecutiveCommits(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	if _, err := s.PendingDeferredResponses(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	const ordinary = `{"kind":"inference_call"}`
	const pending = `{"kind":"deferred_response","status":"queued"}`
	write := func(tx *Tx) error {
		return tx.Bucket(bucketProviderResources).Put([]byte("s"), []byte(ordinary))
	}
	before := s.deferredQueue.txID
	if err := s.update(write); err != nil {
		t.Fatal(err)
	}
	if strconv.IntSize == 64 && s.deferredQueue.txID != before+1 {
		t.Fatal("synchronous call invalidated an empty queue")
	}
	addTask := func(tx *Tx) error {
		return tx.Bucket(bucketProviderResources).Put([]byte("d"), []byte(pending))
	}
	if _, _, err := s.updateAll([]func(*Tx) error{write, addTask, write}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountPendingDeferredResponses(t.Context(), ""); err != nil || n != 1 {
		t.Fatalf("missed task within a mixed batch: n=%d err=%v", n, err)
	}
	if err := s.update(func(tx *Tx) error {
		return tx.Bucket(bucketProviderResources).Delete([]byte("d"))
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountPendingDeferredResponses(t.Context(), ""); err != nil || n != 0 {
		t.Fatalf("queue did not drain: n=%d err=%v", n, err)
	}
	// A commit outside the recorder (as in replay) breaks the chain. The
	// following ordinary write cannot certify the intervening snapshot.
	if err := s.migrate(addTask); err != nil {
		t.Fatal(err)
	}
	if err := s.update(write); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountPendingDeferredResponses(t.Context(), ""); err != nil || n != 1 {
		t.Fatalf("missed task across a gap: n=%d err=%v", n, err)
	}
}

// The dispatcher reads the same snapshot four times a second while idle.
// Synchronous calls with idempotency keys also live in this bucket.
func BenchmarkIdleDeferredQueue(b *testing.B) {
	benchmarkDeferredQueue(b, false, false, false)
}

func BenchmarkDeferredQueueWithWrites(b *testing.B) {
	benchmarkDeferredQueue(b, true, false, false)
}

func BenchmarkActiveDeferredQueue(b *testing.B) {
	for _, test := range []struct {
		name          string
		writes, count bool
	}{
		{"list", false, false}, {"count", false, true}, {"writeAndList", true, false},
	} {
		b.Run(test.name, func(b *testing.B) { benchmarkDeferredQueue(b, test.writes, true, test.count) })
	}
}

func benchmarkDeferredQueue(b *testing.B, withWrites, active, count bool) {
	s := benchmarkStore(b)
	for batch := range 10 {
		err := s.update(func(tx *Tx) error {
			bucket := tx.Bucket(bucketProviderResources)
			for i := range 1000 {
				name := fmt.Sprintf("idm_%05d", batch*1000+i)
				item := keyedResource("p", "up", "d", "profile", name, [32]byte{1}, time.Unix(100, 0))
				data, err := json.Marshal(item)
				if err != nil {
					return err
				}
				if err := bucket.Put([]byte(name), data); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	want := 0
	if active {
		want = 12
		if err := s.update(func(tx *Tx) error {
			for i := range want {
				key := fmt.Sprintf("resp_%02d", i)
				item := domain.ProviderResource{ID: key, ProjectID: fmt.Sprint(i % 3), Kind: domain.ResourceDeferredResponse, Status: domain.DeferredQueued, SubmittedAt: time.Unix(int64(want-i), 0)}
				raw, err := json.Marshal(item)
				if err != nil {
					return err
				}
				if err := tx.Bucket(bucketProviderResources).Put([]byte(key), raw); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := s.PendingDeferredResponses(b.Context(), ""); err != nil {
		b.Fatal(err)
	}
	update := keyedResource("p", "up", "d", "profile", "idm_00000", [32]byte{1}, time.Unix(100, 0))
	b.ReportAllocs()
	for b.Loop() {
		if withWrites {
			update.Revision++
			raw, err := json.Marshal(update)
			if err != nil {
				b.Fatal(err)
			}
			if err := s.update(func(tx *Tx) error {
				return tx.Bucket(bucketProviderResources).Put([]byte(update.ID), raw)
			}); err != nil {
				b.Fatal(err)
			}
		}
		if count {
			if n, err := s.CountPendingDeferredResponses(b.Context(), "1"); err != nil || n != 4 {
				b.Fatalf("depth=%d err=%v", n, err)
			}
			continue
		}
		if items, err := s.PendingDeferredResponses(b.Context(), ""); err != nil || len(items) != want {
			b.Fatalf("items=%d err=%v", len(items), err)
		}
	}
}

// All submitters pass the same optimistic check. The write transaction
// decides who gets the last place.
func TestDeferredConcurrentAdmissionHonorsQueueLimit(t *testing.T) {
	s, provider, deployment, project := tombstoneChain(t)
	project.DeferredResponses, project.MaxDeferredQueue = true, 1
	if _, err := s.PutProject(t.Context(), project, project.Revision, nil); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 8)
	now := time.Now().UTC()
	for i := range cap(results) {
		go func() {
			r := keyedResource(project.ID, provider.ID, deployment.ID, provider.ProfileID, fmt.Sprintf("resp_%d", i), [32]byte{}, now)
			r.Kind, r.Status, r.SubmittedAt = domain.ResourceDeferredResponse, domain.DeferredQueued, now
			r.CreationStatus = "completed"
			<-start
			_, err := s.PutProviderResource(t.Context(), r, 0)
			results <- err
		}()
	}
	close(start)
	admitted := 0
	for range cap(results) {
		if err := <-results; err == nil {
			admitted++
		} else if !errors.Is(err, domain.ErrDeferredQueueFull) {
			t.Errorf("unexpected rejection: %v", err)
		}
	}
	if admitted != 1 {
		t.Fatalf("admitted %d for a single place", admitted)
	}
	rows, err := s.PendingDeferredResponses(t.Context(), project.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	task := rows[0]
	for _, status := range []string{domain.DeferredInProgress, domain.DeferredQueued, domain.DeferredFailed} {
		task.Status = status
		task, err = s.PutProviderResource(t.Context(), task, task.Revision)
		if err != nil {
			t.Fatalf("transition to %s: %v", status, err)
		}
	}
	next := task
	next.ID, next.Status, next.Revision = "resp_next", domain.DeferredQueued, 0
	next.IdempotencyKeyHash = [32]byte{1}
	if _, err := s.PutProviderResource(t.Context(), next, 0); err != nil {
		t.Fatal(err)
	}
	next.ID = "resp_duplicate"
	if _, err := s.PutProviderResource(t.Context(), next, 0); !errors.Is(err, domain.ErrDeferredDuplicate) || !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate hidden by capacity: %v", err)
	}
	task.Status = domain.DeferredQueued
	if _, err := s.PutProviderResource(t.Context(), task, task.Revision); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("revived terminal task: %v", err)
	}

}

// Compare each incremental result with a cold scan of exactly the same
// snapshot. A project-specific cold read must still build the global index.
func TestActiveDeferredQueueMatchesFullScan(t *testing.T) {
	s := openJournalledStore(t, filepath.Join(t.TempDir(), "metadata.db"))
	ctx := t.Context()
	check := func() {
		t.Helper()
		for _, project := range []string{"a", "", "b"} {
			got, err := s.PendingDeferredResponses(ctx, project)
			if err != nil {
				t.Fatal(err)
			}
			n, err := s.CountPendingDeferredResponses(ctx, project)
			if err != nil || n != int64(len(got)) {
				t.Fatalf("project %q: depth=%d rows=%d err=%v", project, n, len(got), err)
			}
			var want []domain.ProviderResource
			err = s.view(func(tx *Tx) error {
				return tx.Bucket(bucketProviderResources).ForEach(func(_, raw []byte) error {
					var r domain.ProviderResource
					if err := json.Unmarshal(raw, &r); err != nil {
						return err
					}
					if r.Kind == domain.ResourceDeferredResponse && !domain.DeferredTerminal(r.Status) && (project == "" || project == r.ProjectID) {
						want = append(want, r)
					}
					return nil
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			slices.SortFunc(want, func(a, b domain.ProviderResource) int { return a.SubmittedAt.Compare(b.SubmittedAt) })
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("project %q: got %d vs %d rows, mismatch in membership, order or payload", project, len(got), len(want))
			}
		}
	}
	step := func(key, project, status string, stamp int64) func(*Tx) error {
		return func(tx *Tx) error {
			bucket := tx.Bucket(bucketProviderResources)
			if status == "" {
				return bucket.Delete([]byte(key))
			}
			r := domain.ProviderResource{ID: key, ProjectID: project, Kind: domain.ResourceDeferredResponse, Status: status, SubmittedAt: time.Unix(stamp, 0)}
			raw, err := json.Marshal(r)
			if err != nil {
				return err
			}
			return bucket.Put([]byte(key), raw)
		}
	}
	oversized := strings.Repeat("z", 513)
	for _, batch := range [][]func(*Tx) error{
		{step("b", "b", "queued", 1), step("a", "a", "queued", 1), step("c", "a", "queued", 0)},
		{step("b", "b", "in_progress", 1), step("a", "a", "completed", 1), step("c", "b", "queued", 3)},
		{step("a", "a", "", 0), step("b", "b", "", 0), step("b", "a", "queued", 2)},
		{step(oversized, "a", "queued", 0)},
		{step(oversized, "a", "", 0), step("b", "a", "cancelled", 2)},
	} {
		if _, _, err := s.updateAll(batch); err != nil {
			t.Fatal(err)
		}
		check()
	}
}

// Exhaust the transition relation for two keys and two projects. From the
// index's perspective a key is absent, owned by A, or owned by B. Exercise
// every replacement, including overwrites that do not change membership.
func TestDeferredIndexTransitionModel(t *testing.T) {
	states := []string{"", "a", "b"}
	for _, left := range states {
		for _, right := range states {
			for changed := range 2 {
				for _, next := range states {
					q := deferredIndex{txID: 1}
					model := [2]string{left, right}
					op := func(key int, project string) metadatajournal.Op {
						edit := metadatajournal.Op{Path: []string{string(bucketProviderResources)}, Key: []byte(strconv.Itoa(key)), Kind: metadatajournal.OpDelete}
						if project != "" {
							edit.Kind = metadatajournal.OpPut
							edit.Value = []byte(fmt.Sprintf(`{"kind":"deferred_response","status":"queued","project_id":%q}`, project))
						}
						return edit
					}
					q.advance(2, []metadatajournal.Op{op(0, left), op(1, right)})
					q.advance(3, []metadatajournal.Op{op(changed, next)})
					model[changed] = next
					for _, project := range states {
						var want []string
						for key, owner := range model {
							if owner != "" && (project == "" || owner == project) {
								want = append(want, strconv.Itoa(key))
							}
						}
						n, got, ok := q.lookup(3, project, true)
						slices.Sort(got)
						if !ok || n != int64(len(want)) || !slices.Equal(got, want) {
							t.Fatalf("(%q,%q), key %d -> %q, project %q: got %v depth %d hit=%v, want %v", left, right, changed, next, project, got, n, ok, want)
						}
					}
					if _, _, ok := q.lookup(2, "", false); ok {
						t.Fatal("newer index served to an older reader")
					}
				}
			}
		}
	}
}
