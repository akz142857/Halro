// Package keylimit bounds how many requests one authenticated Gateway Key, and
// one Project, may make per minute on the paths that reach no upstream.
//
// Those paths sit between the two bounds Halro already has and are held by
// neither. `sourcelimit` runs before authentication, counts addresses rather
// than principals, and an operator may legitimately set it to zero behind a
// proxy that does its own shedding. The Project limiter in `limiter` needs a
// request that is about to cost something: it charges RPM, TPM and concurrency
// for work that reaches a provider, and a Project that sets RPM to zero has
// chosen unlimited spending rather than unlimited free reads. A request Halro
// answers from its own state — a model list, a deferred poll, a governance read
// — costs no provider call and no money, so neither of those is the right
// budget to charge it against; but it is not free either, and an authenticated
// caller must not be able to ask for it without limit.
//
// This is that bound: a fixed per-minute ceiling on a Key and on its Project,
// with no configuration surface, so no deployment can be assembled in which an
// authenticated principal has none.
package keylimit

import (
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxTrackedKeys and DefaultMaxTrackedProjects cap how many distinct
// principals one window remembers, for the same reason sourcelimit caps
// addresses: an unbounded map keyed by something the caller influences turns
// the limiter into the amplifier it exists to prevent.
const (
	DefaultMaxTrackedKeys     = 16_384
	DefaultMaxTrackedProjects = 4_096
)

// Overflow is a distinct identity, even for a principal named "overflow".
type bucketID struct {
	class, id string
	overflow  bool
}

// Limiter owns one Key bucket set and one Project bucket set. Both checks and
// both increments happen under one lock, so a Project refusal does not consume
// a Key permit and two concurrent callers cannot pass the same final slot.
//
// The zero Limiter is usable, and tracks the default number of principals.
type Limiter struct {
	maxTrackedKeys     int
	maxTrackedProjects int

	mu       sync.Mutex
	minute   time.Time
	keys     map[bucketID]int
	projects map[bucketID]int

	rejected  atomic.Uint64
	overflows atomic.Uint64
}

// New returns a limiter tracking at most the given number of distinct Keys and
// Projects per window. A non-positive value takes the default.
func New(maxTrackedKeys, maxTrackedProjects int) *Limiter {
	if maxTrackedKeys < 1 {
		maxTrackedKeys = DefaultMaxTrackedKeys
	}
	if maxTrackedProjects < 1 {
		maxTrackedProjects = DefaultMaxTrackedProjects
	}
	return &Limiter{maxTrackedKeys: maxTrackedKeys, maxTrackedProjects: maxTrackedProjects}
}

// Allow charges one request to keyID and to projectID within class and reports
// whether it may proceed. When it may not, the returned duration is the
// remainder of the current window, which is when both budgets are restored.
//
// class separates budgets that must not share one: a Project's governance
// writes and its governance reads are counted apart, and so are its gateway
// reads. A non-positive limit is unlimited for that half alone, which is what
// lets a caller bound Keys without bounding Projects; it is a caller's
// compile-time choice, never an operator's.
func (l *Limiter) Allow(
	now time.Time,
	class, keyID, projectID string,
	keyLimit, projectLimit int,
) (bool, time.Duration) {
	minute := now.UTC().Truncate(time.Minute)
	l.mu.Lock()
	defer l.mu.Unlock()
	// Callers sample time before acquiring the lock. A delayed request
	// belongs to the current window and must never restore a spent budget.
	// All entries share this minute, so saturation needs no expiry scan.
	if l.keys == nil || minute.After(l.minute) {
		l.minute = minute
		l.keys = make(map[bucketID]int)
		l.projects = make(map[bucketID]int)
		if l.maxTrackedKeys < 1 {
			l.maxTrackedKeys = DefaultMaxTrackedKeys
		}
		if l.maxTrackedProjects < 1 {
			l.maxTrackedProjects = DefaultMaxTrackedProjects
		}
	}
	key := l.bucket(l.keys, class, keyID, l.maxTrackedKeys)
	project := l.bucket(l.projects, class, projectID, l.maxTrackedProjects)
	if keyLimit > 0 && l.keys[key] >= keyLimit || projectLimit > 0 && l.projects[project] >= projectLimit {
		l.rejected.Add(1)
		wait := min(int64(60), l.minute.Unix()+60-now.Unix())
		return false, time.Duration(wait) * time.Second
	}
	l.keys[key]++
	l.projects[project]++
	return true, 0
}

// Rejected is how many requests this limiter has turned away.
func (l *Limiter) Rejected() uint64 {
	if l == nil {
		return 0
	}
	return l.rejected.Load()
}

// Overflows is how many Key or Project checks used a shared overflow bucket
// because the window already tracked its ceiling of distinct principals. A
// non-zero value means legitimate callers may be sharing a budget.
func (l *Limiter) Overflows() uint64 {
	if l == nil {
		return 0
	}
	return l.overflows.Load()
}

// Each fixed, caller-defined class has one shared overflow bucket per
// dimension. As before, Overflows counts each saturated dimension.
func (l *Limiter) bucket(windows map[bucketID]int, class, id string, limit int) bucketID {
	wanted := bucketID{class: class, id: id}
	if len(windows) < limit || windows[wanted] > 0 {
		return wanted
	}
	l.overflows.Add(1)
	return bucketID{class: class, overflow: true}
}
