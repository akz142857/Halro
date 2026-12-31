package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultIsValidAndLoopbackOnly(t *testing.T) {
	cfg := Default()
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.GatewayListen != "127.0.0.1:8080" || cfg.Server.AdminListen != "127.0.0.1:8081" {
		t.Fatalf("unsafe default listeners: %#v", cfg.Server)
	}
}

func TestWALWindowRespectsMembershipAndOverride(t *testing.T) {
	for _, tc := range []struct {
		replicated     bool
		mode           string
		explicit, want time.Duration
	}{
		{false, "balanced", 0, 2 * time.Millisecond},
		{true, "balanced", 0, 12 * time.Millisecond},
		{true, "balanced", time.Millisecond, time.Millisecond},
		{true, "balanced", 2 * time.Millisecond, 2 * time.Millisecond},
		{true, "strict", 0, 2 * time.Millisecond},
	} {
		cfg := Default()
		cfg.Usage.WALFlushInterval = Duration(tc.explicit)
		cfg.Usage.Durability = tc.mode
		if tc.replicated {
			cfg.Replication = &Replication{}
		}
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Usage.WALFlushInterval.Value(); got != tc.want {
			t.Fatalf("%+v: got %v", tc, got)
		}
	}
}

func TestWriteDefaultDoesNotReplaceExistingConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	path := filepath.Join(t.TempDir(), "nested", "config.yaml")
	published, err := WriteDefault(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%#o", info.Mode().Perm())
	}
	cfg, err := Load(path, LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != SchemaVersion || cfg.Storage.MetadataFile != "halro.db" || cfg.Storage.MasterKey.File != published.Storage.MasterKey.File || cfg.Storage.DataDir != published.Storage.DataDir {
		t.Fatalf("unexpected config: %#v", cfg)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteDefault(path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second write error=%v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("existing config was replaced")
	}
}

// TestDefaultAttemptBudgetReachesAFanOut states the relation between the two
// attempt ceilings as a property, because the numbers on their own do not show
// it and getting it wrong is silent.
//
// The budget is shared across the whole request. max_attempts_per_target decides
// how much of it one target may spend before the loop moves on, so the number of
// distinct candidates a request can reach is
// ceil(max_total_attempts / max_attempts_per_target) — not the number of routes
// configured, and it is a floor: a target refused before dispatch (an open
// breaker, a full concurrency gate) spends no budget, so later targets can still
// be reached. Shipping 3 and 2 put that floor at two, which meant a third route
// could be configured, enabled and healthy and still never called.
func TestDefaultAttemptBudgetReachesAFanOut(t *testing.T) {
	cfg := Default()
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	total, perTarget := cfg.Gateway.MaxTotalAttempts, cfg.Retry.MaxAttemptsPerTarget
	if perTarget < 1 {
		t.Fatalf("retry.max_attempts_per_target=%d", perTarget)
	}
	reachable := (total + perTarget - 1) / perTarget
	// Four rather than two: a default that cannot walk a modest fan-out turns
	// configuration into decoration, and the operator has no signal that it did.
	if reachable < 4 {
		t.Fatalf(
			"the default attempt budget reaches %d candidates (max_total_attempts=%d, max_attempts_per_target=%d); "+
				"a route beyond that is configured and never called",
			reachable, total, perTarget,
		)
	}
}

// The longest reasoning streams measured so far ran 921s (OpenAI Responses,
// gpt-5.5 xhigh), 756s (Anthropic, claude-fable-5-1 max) and 971s (Kimi
// Anthropic face, kimi-k3, cut at 32k tokens) — all past the old 10m default,
// which cut them while the upstream was still sending and billing. See
// docs/todo/upstream-stream-idle-watchdog.zh-CN.md §5.
func TestDefaultStreamDurationOutlastsAMeasuredReasoningStream(t *testing.T) {
	const longestMeasured = 971 * time.Second
	if got := Default().Gateway.StreamMaxDuration.Value(); got < longestMeasured*3/2 {
		t.Fatalf("gateway.stream_max_duration defaults to %s; the longest measured reasoning stream ran %s, and the default should leave it half as much again", got, longestMeasured)
	}
}

func TestCompactConfigAdaptsOmittedLimitsOnly(t *testing.T) {
	source := string(FirstRunTemplate())
	source = strings.Replace(source, "usage:", "usage:\n  wal_queue_capacity: 16", 1)
	source = strings.Replace(source, "retention_days: 90", "retention_days: 14", 1)
	source = strings.Replace(source, "admin:", "admin:\n  session_ttl: 10m", 1)
	source = strings.Replace(source, "retry:", "retry:\n  base_delay: 1500ms", 1)
	source += "\ngateway:\n  route_total_timeout: 15m\n"
	load := func(body string) (Config, error) {
		cfg, err := Decode(strings.NewReader(body))
		if err != nil {
			return cfg, err
		}
		if err := cfg.Normalize(); err != nil {
			return cfg, err
		}
		return cfg, cfg.Validate(LoadOptions{})
	}
	cfg, err := load(source)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.WALMaxBatch != 16 || cfg.Usage.ConsoleWindowDays != DefaultConsoleWindowDays ||
		cfg.Admin.IdleTimeout != cfg.Admin.SessionTTL || cfg.Server.ShutdownTimeout != cfg.Gateway.RouteTotalTimeout ||
		cfg.Retry.BaseDelay.Value() != 1500*time.Millisecond {
		t.Fatalf("linked defaults: %+v", cfg)
	}
	for _, bad := range []string{
		strings.Replace(source, "server:", "server:\n  read_header_timeout: 0s", 1),
		strings.Replace(source, "usage:", "usage:\n  wal_max_batch: 32", 1),
		strings.Replace(source, "gateway:", "gateway:\n  max_total_attempts: 0", 1),
		strings.Replace(source, "admin:", "admin:\n  idle_timeout: 15m", 1),
		strings.Replace(source, "retry:", "retry:\n  max_delay: 1s", 1),
		strings.Replace(source, "    file: ./master.key", "", 1),
		strings.Replace(source, "127.0.0.1:8081", "0.0.0.0:8081", 1),
	} {
		if _, err := load(bad); err == nil {
			t.Fatalf("accepted invalid override: %s", bad)
		}
	}
}
