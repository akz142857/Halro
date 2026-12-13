package keylimit

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestAllowRequiresBothKeyAndProjectCapacity(t *testing.T) {
	now := time.Date(2026, 9, 4, 12, 0, 30, 0, time.UTC)
	limiter := New(0, 0)
	if allowed, _ := limiter.Allow(now, "write", "key_1", "prj_1", 2, 2); !allowed {
		t.Fatal("first permit was refused")
	}
	if allowed, _ := limiter.Allow(now, "write", "key_2", "prj_1", 2, 2); !allowed {
		t.Fatal("second project permit was refused")
	}
	allowed, wait := limiter.Allow(now, "write", "key_1", "prj_1", 2, 2)
	if allowed || wait != 30*time.Second {
		t.Fatalf("project limit allowed=%t wait=%s, want refused with the 30s left in the window", allowed, wait)
	}
	if allowed, _ := limiter.Allow(now, "write", "key_1", "prj_2", 2, 2); !allowed {
		t.Fatal("the project refusal consumed the key's second permit")
	}
	if allowed, _ := limiter.Allow(now, "read", "key_1", "prj_2", 1, 1); !allowed {
		t.Fatal("two classes shared one bucket")
	}
	if allowed, _ := limiter.Allow(now.Add(30*time.Second), "write", "key_1", "prj_1", 2, 2); !allowed {
		t.Fatal("the new minute did not restore the bucket")
	}
	if rejected := limiter.Rejected(); rejected != 1 {
		t.Fatalf("rejected = %d, want 1", rejected)
	}
}

// The retry hint is what the caller is told to wait, so it must never be zero:
// a caller obeying "retry after 0 seconds" retries into the same refusal.
func TestRetryHintIsTheRemainderOfTheWindowAndNeverZero(t *testing.T) {
	for second := range 60 {
		limiter := New(0, 0)
		now := time.Date(2026, 9, 4, 12, 0, second, 0, time.UTC)
		if allowed, _ := limiter.Allow(now, "read", "key", "prj", 1, 0); !allowed {
			t.Fatalf("second %d: the first permit of the window was refused", second)
		}
		allowed, wait := limiter.Allow(now, "read", "key", "prj", 1, 0)
		if allowed {
			t.Fatalf("second %d: a second request passed a limit of one", second)
		}
		if want := time.Duration(60-second) * time.Second; wait != want {
			t.Fatalf("second %d: wait = %s, want %s", second, wait, want)
		}
	}
}

// A limit of zero on one half must bound nothing there while the other half
// still applies — that is how a Key ceiling and a Project ceiling are set
// independently.
func TestNonPositiveLimitBoundsOnlyItsOwnHalf(t *testing.T) {
	now := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	limiter := New(0, 0)
	for attempt := range 100 {
		if allowed, _ := limiter.Allow(now, "read", fmt.Sprintf("key_%d", attempt), "prj", 0, 0); !allowed {
			t.Fatalf("request %d was refused by a limiter that bounds neither half", attempt)
		}
	}
	for attempt := range 3 {
		if allowed, _ := limiter.Allow(now, "read", "key_a", "prj", 3, 0); !allowed {
			t.Fatalf("request %d inside the key budget was refused", attempt)
		}
	}
	if allowed, _ := limiter.Allow(now, "read", "key_a", "prj", 3, 0); allowed {
		t.Fatal("the key ceiling did not apply while the project half was unbounded")
	}
}

// Key rotation must not be able to grow the tracking map without bound. Past
// the ceiling the newcomers share one bucket, which is shed rather than served.
func TestKeyRotationCannotFillTheTrackingTable(t *testing.T) {
	const maxTracked = 8
	now := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	limiter := New(maxTracked, maxTracked)
	admitted := 0
	for attempt := range maxTracked * 8 {
		if allowed, _ := limiter.Allow(now, "read", fmt.Sprintf("key_%d", attempt), "prj", 1, 0); allowed {
			admitted++
		}
	}
	if limiter.Overflows() == 0 {
		t.Fatal("distinct keys never reached the tracking ceiling")
	}
	if admitted > maxTracked+1 {
		t.Fatalf("admitted = %d; past the ceiling the newcomers must share one budget", admitted)
	}
	limiter.mu.Lock()
	tracked := len(limiter.keys)
	limiter.mu.Unlock()
	// The shared overflow bucket is itself one entry, which is the point of
	// having it: everything past the ceiling lands there rather than growing
	// the map by one entry per newcomer.
	if tracked > maxTracked+1 {
		t.Fatalf("tracked keys = %d, want at most %d", tracked, maxTracked+1)
	}
}

// The check and the two increments are one decision. Without the single lock,
// concurrent callers read the same count and each admit themselves past it.
func TestConcurrentCallersCannotPassTheSameFinalSlot(t *testing.T) {
	const callers = 64
	now := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	limiter := New(0, 0)
	var start sync.WaitGroup
	var done sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	start.Add(1)
	for range callers {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			if allowed, _ := limiter.Allow(now, "read", "key", "prj", 10, 10); allowed {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	start.Done()
	done.Wait()
	if admitted != 10 {
		t.Fatalf("admitted = %d, want exactly the 10 the budget holds", admitted)
	}
}

func TestLateTimestampDoesNotReopenMinute(t *testing.T) {
	now := time.Unix(120, 0)
	l := New(1, 1)
	for i, at := range []time.Time{now, now.Add(-time.Millisecond), now, now.Add(time.Minute)} {
		ok, _ := l.Allow(at, "read", "k", "p", 1, 1)
		if ok != (i == 0 || i == 3) {
			t.Fatalf("step %d admitted=%v", i, ok)
		}
	}
}

func TestOverflowIndependentOfPrincipalName(t *testing.T) {
	l := New(1, 1)
	for i, name := range []string{"overflow", "other", "third"} {
		ok, _ := l.Allow(time.Unix(120, 0), "read", name, name, 1, 1)
		if ok != (i < 2) {
			t.Fatalf("step %d admitted=%v", i, ok)
		}
	}
}

func BenchmarkKeyAdmission(b *testing.B) {
	now := time.Unix(120, 0)
	for _, overflow := range []bool{false, true} {
		b.Run(fmt.Sprintf("overflow=%t", overflow), func(b *testing.B) {
			l := New(0, 0)
			for i := range DefaultMaxTrackedKeys {
				l.Allow(now, "gateway", fmt.Sprint(i), fmt.Sprint(i%DefaultMaxTrackedProjects), 600, 5000)
			}
			name := "0"
			if overflow {
				name = "extra"
			}
			for range 600 {
				l.Allow(now, "gateway", name, name, 600, 5000)
			}
			b.ReportAllocs()
			for b.Loop() {
				if ok, _ := l.Allow(now, "gateway", name, name, 600, 5000); ok {
					b.Fatal("admitted past limit")
				}
			}
		})
	}
}

// Explore all length-four schedules. The oracle is a history of accepted
// events, not another pair of counters. Every prefix is checked, including
// reordered timestamps and refusals that must consume neither permit.
func TestAdmissionAgainstAcceptedHistory(t *testing.T) {
	type event struct {
		minute              int64
		class, key, project string
	}
	const depth = 4
	var alphabet []event
	for _, minute := range []int64{1, 2} {
		for _, class := range []string{"read", "write"} {
			for _, key := range []string{"a", "b"} {
				for _, project := range []string{"p", "q"} {
					alphabet = append(alphabet, event{minute, class, key, project})
				}
			}
		}
	}
	var trace [depth]event
	var explore func(int)
	explore = func(i int) {
		if i < depth {
			for _, e := range alphabet {
				trace[i] = e
				explore(i + 1)
			}
			return
		}
		for _, limits := range [][2]int{{1, 1}, {1, 2}, {2, 1}} {
			keyLimit, projectLimit := limits[0], limits[1]
			var l Limiter
			var latest int64
			var accepted []event
			for step, e := range trace {
				at := time.Unix(e.minute*60, 0)
				latest = max(latest, e.minute)
				e.minute = latest
				keys, projects := 0, 0
				for _, prev := range accepted {
					if prev.minute == latest && prev.class == e.class {
						if prev.key == e.key {
							keys++
						}
						if prev.project == e.project {
							projects++
						}
					}
				}
				ok, wait := l.Allow(at, e.class, e.key, e.project, keyLimit, projectLimit)
				if ok != (keys < keyLimit && projects < projectLimit) || ok != (wait == 0) {
					t.Fatalf("limits %v trace %v step %d: got %t wait=%v", limits, trace, step, ok, wait)
				}
				if ok {
					accepted = append(accepted, e)
				}
			}
		}
	}
	explore(0)
}
