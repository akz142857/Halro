package bolt

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"sync"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/metadatajournal"
)

// The index belongs to one open DB and one exact committed snapshot. It
// retains only bucket keys and project IDs. Workers always load the current
// revisions and object paths from their own read transaction.
type deferredIndex struct {
	mu      sync.RWMutex
	txID    int64
	entries deferredEntries
}

type deferredEntries struct {
	owners map[string]string
	counts map[string]int64
}

type deferredSelector struct {
	Kind      domain.ProviderResourceKind `json:"kind"`
	ProjectID string                      `json:"project_id"`
	Status    string                      `json:"status"`
}

func (r deferredSelector) pending() bool {
	return r.Kind == domain.ResourceDeferredResponse && !domain.DeferredTerminal(r.Status)
}

// Bound retained state across projects independently of operator settings.
// Larger queues still work by scanning, with no partially indexed answers.
func (e *deferredEntries) replace(key []byte, r deferredSelector) bool {
	if old, found := e.owners[string(key)]; found {
		if r.pending() && old == r.ProjectID {
			return true
		}
		delete(e.owners, string(key))
		e.counts[old]--
		if e.counts[old] == 0 {
			delete(e.counts, old)
		}
	}
	if !r.pending() {
		return true
	}
	if len(e.owners) >= domain.MaxDeferredQueueCeiling || len(key)+len(r.ProjectID) > 512 {
		return false
	}
	if e.owners == nil {
		e.owners = make(map[string]string)
		e.counts = make(map[string]int64)
	}
	e.owners[string(key)] = r.ProjectID
	e.counts[r.ProjectID]++
	return true
}

// Only extend a complete snapshot by its immediate successor. A skipped
// callback (including replay), late commit notification or racing reader
// can cost a rebuild, but cannot certify a different snapshot.
func (q *deferredIndex) advance(id int64, ops []metadatajournal.Op) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if id <= 1 || q.txID != id-1 {
		return
	}
	for _, op := range ops {
		if op.Path[0] != string(bucketProviderResources) {
			continue
		}
		var r deferredSelector
		valid := len(op.Path) == 1 && (op.Kind == metadatajournal.OpDelete ||
			op.Kind == metadatajournal.OpPut && json.Unmarshal(op.Value, &r) == nil)
		if !valid || !q.entries.replace(op.Key, r) {
			q.txID, q.entries = 0, deferredEntries{}
			return
		}
	}
	q.txID = id
}

func (q *deferredIndex) lookup(id int64, project string, list bool) (int64, []string, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if id <= 0 || q.txID != id {
		return 0, nil, false
	}
	n := int64(len(q.entries.owners))
	if project != "" {
		n = q.entries.counts[project]
	}
	if !list || n == 0 {
		return n, nil, true
	}
	keys := make([]string, 0, n)
	for key, p := range q.entries.owners {
		if project == "" || p == project {
			keys = append(keys, key)
		}
	}
	return n, keys, true
}

// id identifies the state being read. For a pristine write transaction
// bbolt has already incremented its ID, so admission passes ID()-1.
func (s *Store) readDeferred(ctx context.Context, tx *Tx, id int64, project string, list bool) ([]domain.ProviderResource, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	n, keys, ok := s.deferredQueue.lookup(id, project, list)
	if ok && len(keys) == 0 {
		return nil, n, nil
	}
	bucket := tx.Bucket(bucketProviderResources)
	var items []domain.ProviderResource
	decode := func(raw []byte) error {
		var record domain.ProviderResource
		if err := json.Unmarshal(raw, &record); err != nil {
			return err
		}
		items = append(items, record)
		return nil
	}
	if ok {
		// Match bbolt traversal order even for equal submission times.
		slices.Sort(keys)
		items = make([]domain.ProviderResource, 0, len(keys))
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			if err := decode(bucket.Get([]byte(key))); err != nil {
				return nil, 0, err
			}
		}
		return items, n, nil
	}
	// Even a per-project miss builds the entire index. Never retain
	// borrowed bbolt memory or publish a cancelled/failed partial walk.
	var entries deferredEntries
	cacheable := strconv.IntSize == 64 && id > 0
	err := bucket.ForEach(func(key, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var r deferredSelector
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if !r.pending() {
			return nil
		}
		if cacheable {
			cacheable = entries.replace(key, r)
		}
		if project != "" && project != r.ProjectID {
			return nil
		}
		n++
		if list {
			return decode(raw)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if cacheable {
		q := &s.deferredQueue
		q.mu.Lock()
		if id > q.txID {
			q.txID, q.entries = id, entries
		}
		q.mu.Unlock()
	}
	return items, n, nil
}

func (s *Store) CountPendingDeferredResponses(ctx context.Context, projectID string) (int64, error) {
	var n int64
	err := s.view(func(tx *Tx) error {
		var err error
		_, n, err = s.readDeferred(ctx, tx, int64(tx.ID()), projectID, false)
		return err
	})
	return n, err
}

func (s *Store) PendingDeferredResponses(ctx context.Context, projectID string) ([]domain.ProviderResource, error) {
	var pending []domain.ProviderResource
	err := s.view(func(tx *Tx) error {
		var err error
		pending, _, err = s.readDeferred(ctx, tx, int64(tx.ID()), projectID, true)
		return err
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(pending, func(a, b domain.ProviderResource) int { return a.SubmittedAt.Compare(b.SubmittedAt) })
	return pending, nil
}
