package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/configs"
	"github.com/akz142857/Halro/internal/app"
	"github.com/akz142857/Halro/internal/bearercred"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/hostsecurity"
	"github.com/akz142857/Halro/internal/masterkey"
	"gopkg.in/yaml.v3"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestConfigReferencePrintsOnlyEmbeddedExample(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "reference")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	original := os.Stdout
	defer func() { os.Stdout = original }()
	os.Stdout = out
	if err := run([]string{"config", "reference"}, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"config", "reference", "--config", "private.yaml"}, slog.Default()); err == nil {
		t.Fatal("reference must not accept a local configuration")
	}
	data, err := os.ReadFile(out.Name())
	if err != nil || string(data) != string(configs.ExampleYAML) {
		t.Fatalf("unexpected reference output (%d bytes): %v", len(data), err)
	}
}

func TestTopLevelHelpIsDiscoverableAndComplete(t *testing.T) {
	help, err := topLevelHelp("")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool, len(topLevelCommands))
	for _, descriptor := range topLevelCommands {
		if seen[descriptor.name] {
			t.Fatalf("duplicate command descriptor %q", descriptor.name)
		}
		seen[descriptor.name] = true
		if strings.Count(help, "\n  "+descriptor.name) != 1 {
			t.Fatalf("top-level help does not list %q exactly once:\n%s", descriptor.name, help)
		}
		topic, err := topLevelHelp(descriptor.name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(topic, "Usage: "+descriptor.synopsis) || !strings.Contains(topic, descriptor.description) {
			t.Fatalf("help topic %q is incomplete: %q", descriptor.name, topic)
		}
	}
	if len(seen) != 21 {
		t.Fatalf("top-level command descriptor count=%d, want 21", len(seen))
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, arguments := range [][]string{{"--help"}, {"-h"}, {"help"}, {"help", "backup"}} {
		if err := run(arguments, logger); err != nil {
			t.Fatalf("run(%q) failed: %v", arguments, err)
		}
	}
	if err := run([]string{"help", "not-a-command"}, logger); err == nil {
		t.Fatal("unknown help topic was accepted")
	}
	for _, arguments := range [][]string{{"--help", "backup"}, {"-h", "backup"}, {"help", "backup", "extra"}} {
		if err := run(arguments, logger); err == nil || !strings.Contains(err.Error(), "usage: halro help [command]") {
			t.Fatalf("run(%q) error=%v, want help usage error", arguments, err)
		}
	}
}

func TestKeyRotateWithPurgePreservesFilesWhenArgumentsAreInvalid(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(root, "data")
	capture := filepath.Join(cfg.Storage.DataDir, "failures", "retained")
	if err := os.MkdirAll(filepath.Dir(capture), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(capture, []byte("retained"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.yaml")
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = run([]string{"key", "rotate", "--config", configPath, "--purge-retained-ciphertext"}, logger)
	if err == nil || !strings.Contains(err.Error(), "requires --new-key-file") {
		t.Fatalf("missing key file error = %v", err)
	}
	if _, err := os.Stat(capture); err != nil {
		t.Fatalf("invalid rotation removed the capture: %v", err)
	}
}

func TestRuntimeFailsClosedWhenHostHardeningFails(t *testing.T) {
	previous := hardenRuntimeCommand
	hardenRuntimeCommand = func() (hostsecurity.Report, error) {
		return hostsecurity.Report{}, errors.New("simulated host hardening failure")
	}
	t.Cleanup(func() { hardenRuntimeCommand = previous })
	err := runRuntime(config.Config{}, "config.yaml", slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	if err == nil || !strings.Contains(err.Error(), "before Master Key unlock") {
		t.Fatalf("runRuntime error=%v", err)
	}
}

func TestConfigCheckValidatesKeySlotsWithoutCallingKMS(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.MasterKey = config.MasterKey{
		Mode:            config.MasterKeyModeKeySlots,
		PrimarySlot:     "slot_aws_primary",
		RecoverySlot:    "slot_aws_recovery",
		StartupDeadline: config.Duration(time.Minute),
		CallTimeout:     config.Duration(5 * time.Second),
		AllowedKMSKeys: []config.AllowedKMSKey{
			{
				Purpose: "primary", Provider: "aws-kms", Region: "ap-southeast-1",
				Account: "123456789012", KeyID: "arn:aws:kms:ap-southeast-1:123456789012:key/11111111-1111-4111-8111-111111111111", Endpoint: "https://kms.invalid.example",
			},
			{
				Purpose: "recovery", Provider: "aws-kms", Region: "ap-southeast-2",
				Account: "210987654321", KeyID: "arn:aws:kms:ap-southeast-2:210987654321:key/22222222-2222-4222-8222-222222222222", Endpoint: "https://kms.invalid.example",
			},
		},
	}
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run([]string{"config", "check", "--config", path}, logger); err != nil {
		t.Fatalf("static config check attempted runtime behavior or rejected valid key_slots config: %v", err)
	}
}

func TestReplicationDoesNotSilentlyStartAsStandalone(t *testing.T) {
	cfg := config.Default()
	cfg.Replication = &config.Replication{
		ClusterID: "production-a", NodeID: "halro-0", Listen: "0.0.0.0:9910",
		Peers: []config.ReplicationPeer{
			{Name: "halro-1", Address: "halro-1.internal:9910", SPKISHA256: "sha256:" + strings.Repeat("a", 64)},
			{Name: "halro-2", Address: "halro-2.internal:9910", SPKISHA256: "sha256:" + strings.Repeat("b", 64)},
		},
		TLS: config.ReplicationTLS{CAFile: "/cluster/ca.crt", CertFile: "/cluster/tls.crt", KeyFile: "/cluster/tls.key"},
	}
	err := runRuntime(cfg, "config.yaml", slog.New(slog.NewTextHandler(io.Discard, nil)), false)
	if err == nil || !strings.Contains(err.Error(), "join or re-seed") {
		t.Fatalf("runRuntime error=%v", err)
	}
}

func TestHAStatusCLIRevokesOnlyTheMachineStatusCredential(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Replication = &config.Replication{
		ClusterID: "ha", NodeID: "halro-0", Listen: "127.0.0.1:9910",
		Peers: []config.ReplicationPeer{{Name: "halro-1", Address: "halro-1.internal:9910", SPKISHA256: "sha256:" + strings.Repeat("a", 64)}},
		TLS:   config.ReplicationTLS{CAFile: "/cluster/ca.crt", CertFile: "/cluster/tls.crt", KeyFile: "/cluster/tls.key"},
	}
	cfg.Metrics.CredentialFile = filepath.Join(root, "metrics.json")
	cfg.Metrics.TLS = config.MetricsTLS{Enabled: true, CertFile: "/metrics/tls.crt", KeyFile: "/metrics/tls.key", ClientCAFile: "/metrics/ca.crt"}
	cfg.Metrics.HAStatus = config.HAStatusAccess{Enabled: true, CredentialFile: filepath.Join(root, "status.json")}
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	metrics, err := bearercred.Rotate(cfg.Metrics.CredentialFile, time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer clear(metrics.Token)
	status, err := bearercred.Rotate(cfg.Metrics.HAStatus.CredentialFile, time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer clear(status.Token)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run([]string{"ha-status", "revoke", "--config", path, "--version", "1"}, logger); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"ha-status", "verify-audit", "--config", path}, logger); err != nil {
		t.Fatal(err)
	}
	authorizer, err := bearercred.NewAuthorizer(cfg.Metrics.HAStatus.CredentialFile)
	if err != nil {
		t.Fatal(err)
	}
	if authorized, err := authorizer.Authorize(string(status.Token), time.Now()); err != nil || authorized {
		t.Fatalf("revoked HA token authorized=%v error=%v", authorized, err)
	}
	metricsAuthorizer, err := bearercred.NewAuthorizer(cfg.Metrics.CredentialFile)
	if err != nil {
		t.Fatal(err)
	}
	if authorized, err := metricsAuthorizer.Authorize(string(metrics.Token), time.Now()); err != nil || !authorized {
		t.Fatalf("Metrics credential changed by HA revoke: authorized=%v error=%v", authorized, err)
	}
}

func TestReplicationRefusesOfflineMemberStateMutationsUntilRuntimeExists(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(t.TempDir(), "standalone")
	if err := rejectReplicationMutation(cfg, "init"); err != nil {
		t.Fatalf("Standalone mutation was refused: %v", err)
	}
	cfg.Replication = &config.Replication{}
	for _, operation := range []string{
		"start initialization", "init", "bootstrap", "admin reset-password",
		"key rotate", "backup create", "backup restore", "route clear-suspension",
		"key slot status", "usage rebuild-summary", "ledger seal",
	} {
		err := rejectReplicationMutation(cfg, operation)
		if err == nil || !strings.Contains(err.Error(), operation) || !strings.Contains(err.Error(), "outside the replication order") {
			t.Fatalf("operation %q error=%v", operation, err)
		}
	}
}

// The verify commands and listings append nothing, so a seeded member answers
// them; a member directory without its state still refuses.
func TestReadOnlyCommandsRunOnAMember(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(t.TempDir(), "member")
	cfg.Replication = &config.Replication{}
	operations := []string{"route suspensions", "audit verify", "audit verify-anchor", "ledger verify"}
	for _, operation := range operations {
		if err := guardReadOnlyCommand(cfg, operation); err == nil || !strings.Contains(err.Error(), "join or re-seed") {
			t.Fatalf("%q on an unseeded member error=%v", operation, err)
		}
	}
	cluster := filepath.Join(cfg.Storage.DataDir, "cluster")
	if err := os.MkdirAll(cluster, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cluster, "state.json"), []byte("seeded"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, operation := range operations {
		if err := guardReadOnlyCommand(cfg, operation); err != nil {
			t.Fatalf("%q on a seeded member refused: %v", operation, err)
		}
	}
}

func TestExistingMemberStateCannotBeDowngradedByRemovingReplicationConfig(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(filepath.Join(cfg.Storage.DataDir, "cluster"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := rejectReplicationMutation(cfg, "serve")
	if err == nil || !strings.Contains(err.Error(), "cannot downgrade") || !strings.Contains(err.Error(), "refusing serve") {
		t.Fatalf("member-state downgrade error=%v", err)
	}
}

func TestReplicationMutationCommandsRefuseBeforeTouchingTheDataDirectory(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(root, "data")
	cfg.Replication = &config.Replication{
		ClusterID: "production-a", NodeID: "halro-0", Listen: "127.0.0.1:9910",
		Peers: []config.ReplicationPeer{{
			Name: "halro-1", Address: "halro-1.internal:9910",
			SPKISHA256: "sha256:" + strings.Repeat("a", 64),
		}},
		TLS: config.ReplicationTLS{
			CAFile: filepath.Join(root, "ca.crt"), CertFile: filepath.Join(root, "tls.crt"), KeyFile: filepath.Join(root, "tls.key"),
		},
	}
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	commands := [][]string{
		{"init", "--config", path},
		{"bootstrap", "--config", path},
		{"admin", "reset-mfa", "--config", path},
		{"key", "create", "--config", path},
		{"key", "slot", "status", "--config", path},
		{"backup", "create", "--config", path, "--output", filepath.Join(root, "backup.hmbk"), "--key-file", filepath.Join(root, "backup.key")},
		{"route", "clear-suspension", "--config", path, "--scope-id", "route:r1"},
		{"usage", "rebuild-summary", "--config", path},
		{"ledger", "seal", "--config", path},
		{"pricing", "migrate", "--config", path, "--apply", "--resolution-file", filepath.Join(root, "resolution.json")},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run([]string{"start", "--config", path}, logger); err == nil || !strings.Contains(err.Error(), "join or re-seed") {
		t.Fatalf("start error=%v", err)
	}
	for _, command := range commands {
		if err := run(command, logger); err == nil || !strings.Contains(err.Error(), "outside the replication order") {
			t.Fatalf("command %q error=%v", command, err)
		}
	}
	// The read-only commands are admitted on a member, but not on one that has
	// not been seeded yet.
	for _, command := range [][]string{
		{"route", "suspensions", "--config", path},
		{"audit", "verify", "--config", path},
		{"audit", "verify-anchor", "--config", path, "--anchors", filepath.Join(root, "anchors.jsonl")},
		{"ledger", "verify", "--config", path},
	} {
		if err := run(command, logger); err == nil || !strings.Contains(err.Error(), "join or re-seed") {
			t.Fatalf("command %q error=%v", command, err)
		}
	}
	if _, err := os.Stat(cfg.Storage.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("member data directory was touched: %v", err)
	}
}

func TestClusterCommandExistsAndRequiresConfiguration(t *testing.T) {
	err := run([]string{"cluster", "status"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || strings.Contains(err.Error(), `unknown command "cluster"`) {
		t.Fatalf("cluster command error=%v", err)
	}
}

func TestTransitionMigrationCLIRequiresExplicitZeroAppliedIndex(t *testing.T) {
	base := []string{"cluster", "migrate-transitions", "--expect-incarnation", "inc_01", "--expect-role", "primary",
		"--expect-term", "1", "--expect-promised-term", "1"}
	for _, tc := range []struct {
		given []string
		want  string
	}{
		{nil, "--expect-durable-index"},
		{[]string{"--expect-durable-index", "0"}, "--expect-confirmed-index"},
		{[]string{"--expect-durable-index", "0", "--expect-confirmed-index", "0"}, "--expect-applied-index"},
	} {
		err := run(append(append([]string(nil), base...), tc.given...), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil || !strings.Contains(err.Error(), "explicit "+tc.want) {
			t.Fatalf("omitted zero index %s was accepted: %v", tc.want, err)
		}
	}
}

func TestTransitionSnapshotCLIRejectsPositionalArguments(t *testing.T) {
	err := run([]string{"cluster", "verify-transition-snapshot", "unexpected"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "takes no positional arguments") {
		t.Fatalf("unexpected positional argument accepted: %v", err)
	}
}

func TestKeySlotInitAndRecoveryCLIUseExplicitOfflinePaths(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.Storage.MasterKey = config.MasterKey{
		Mode: config.MasterKeyModeKeySlots, PrimarySlot: "slot_aws_primary", RecoverySlot: "slot_aws_recovery",
		StartupDeadline: config.Duration(time.Minute), CallTimeout: config.Duration(5 * time.Second),
		AllowedKMSKeys: []config.AllowedKMSKey{
			{Purpose: "primary", Provider: "aws-kms", Region: "ap-southeast-1", Account: "123456789012", KeyID: "arn:aws:kms:ap-southeast-1:123456789012:key/11111111-1111-4111-8111-111111111111"},
			{Purpose: "recovery", Provider: "aws-kms", Region: "ap-southeast-2", Account: "210987654321", KeyID: "arn:aws:kms:ap-southeast-2:210987654321:key/22222222-2222-4222-8222-222222222222"},
		},
	}
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	previousInitialize := initializeCommand
	previousRecovery := verifyRecoveryCommand
	previousRotateKMS := rotateKMSCommand
	previousRewrapKMS := rewrapKMSCommand
	previousRevokeKMS := revokeKMSCommand
	previousInspectSlots := inspectKMSSlotsCommand
	previousDoctor := doctorCommand
	previousRestore := restoreBackupCommand
	t.Cleanup(func() {
		initializeCommand = previousInitialize
		verifyRecoveryCommand = previousRecovery
		rotateKMSCommand = previousRotateKMS
		rewrapKMSCommand = previousRewrapKMS
		revokeKMSCommand = previousRevokeKMS
		inspectKMSSlotsCommand = previousInspectSlots
		doctorCommand = previousDoctor
		restoreBackupCommand = previousRestore
	})
	initialized := false
	initializeCommand = func(loaded config.Config) error {
		initialized = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots
		return nil
	}
	recovered := false
	verifyRecoveryCommand = func(_ context.Context, loaded config.Config, confirmed string) (app.RecoveryVerificationResult, error) {
		recovered = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots && confirmed == loaded.Storage.MasterKey.RecoverySlot
		return app.RecoveryVerificationResult{SlotID: confirmed, VerifiedAt: time.Now().UTC()}, nil
	}
	rotated := false
	rotateKMSCommand = func(_ context.Context, loaded config.Config, operationID string) (app.KeyRotationResult, error) {
		rotated = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots && operationID == "rotation-001"
		return app.KeyRotationResult{OldKeyVersion: 1, NewKeyVersion: 2}, nil
	}
	rewrapped := false
	rewrapKMSCommand = func(_ context.Context, loaded config.Config, options app.KMSRewrapOptions) (app.KMSRewrapResult, error) {
		rewrapped = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots && options.Purpose == masterkey.KeySlotPrimary &&
			options.SlotID == "slot_aws_primary" && options.KeyReference == loaded.Storage.MasterKey.AllowedKMSKeys[0].KeyID
		return app.KMSRewrapResult{Purpose: options.Purpose, ActiveSlot: options.SlotID}, nil
	}
	revoked := false
	revokeKMSCommand = func(_ context.Context, loaded config.Config, options app.KMSRevokeOptions) (app.KMSRevokeResult, error) {
		revoked = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots && options.SlotID == "slot_aws_primary_old" &&
			options.ConfirmSlotID == options.SlotID && options.ExpectedDescriptorRevision == 4 && options.ExpectedSlotRevision == 3
		return app.KMSRevokeResult{SlotID: options.SlotID, State: masterkey.KeySlotRevoked}, nil
	}
	inspected := false
	inspectKMSSlotsCommand = func(_ context.Context, loaded config.Config) (app.KMSKeySlotStatusResult, error) {
		inspected = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots
		return app.KMSKeySlotStatusResult{DescriptorRevision: 4, DescriptorReady: true}, nil
	}
	staticDoctor := false
	doctorCommand = func(_ context.Context, loaded config.Config, options app.DoctorOptions) (app.DoctorReport, error) {
		staticDoctor = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots && options.NoKMS
		return app.DoctorReport{VaultStatus: "vault_unverified"}, nil
	}
	recoveryRestore := false
	restoreBackupCommand = func(_ context.Context, loaded config.Config, _ string, key []byte, backupID string, options app.RestoreOptions) (app.RestoreResult, error) {
		recoveryRestore = loaded.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots && len(key) == 32 && backupID == "backup_test" &&
			options.UseRecoverySlot && options.ConfirmRecoverySlot == loaded.Storage.MasterKey.RecoverySlot
		return app.RestoreResult{BackupID: backupID, UnlockPath: "recovery", VaultVerified: true, RecoveryAudited: true}, nil
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run([]string{"init", "--config", path}, logger); err != nil {
		t.Fatal(err)
	}
	if !initialized {
		t.Fatal("init CLI did not select the Key Slot initializer")
	}
	if err := run([]string{"key", "recover", "--config", path, "--confirm-recovery-slot", "slot_aws_recovery"}, logger); err != nil {
		t.Fatal(err)
	}
	if !recovered {
		t.Fatal("recovery CLI did not use the explicit configured Recovery Slot")
	}
	if strings.Index(recoveryNextStepMessage, "rewrap") > strings.Index(recoveryNextStepMessage, "revoke") {
		t.Fatal("Recovery CLI tells the operator to revoke authorization before Primary repair")
	}
	if err := run([]string{"key", "slot", "status", "--config", path}, logger); err != nil {
		t.Fatal(err)
	}
	if !inspected {
		t.Fatal("Slot status CLI did not inspect key_slots metadata")
	}
	if err := run([]string{"key", "rotate", "--config", path, "--operation-id", "rotation-001"}, logger); err != nil {
		t.Fatal(err)
	}
	if !rotated {
		t.Fatal("rotate CLI did not preserve the explicit KMS operation ID")
	}
	if err := run([]string{"key", "rewrap", "--config", path, "--purpose", "primary", "--slot-id", "slot_aws_primary", "--key-reference", cfg.Storage.MasterKey.AllowedKMSKeys[0].KeyID}, logger); err != nil {
		t.Fatal(err)
	}
	if !rewrapped {
		t.Fatal("rewrap CLI did not preserve explicit Slot and allowlist selection")
	}
	if err := run([]string{"key", "slot", "revoke", "--config", path, "--slot-id", "slot_aws_primary_old", "--expected-descriptor-revision", "4", "--expected-slot-revision", "3", "--confirm-slot-id", "slot_aws_primary_old"}, logger); err != nil {
		t.Fatal(err)
	}
	if !revoked {
		t.Fatal("revoke CLI did not preserve confirmation and optimistic revisions")
	}
	if err := run([]string{"doctor", "--config", path, "--no-kms"}, logger); err != nil {
		t.Fatal(err)
	}
	if !staticDoctor {
		t.Fatal("doctor CLI did not preserve --no-kms")
	}
	backupKeyPath := filepath.Join(t.TempDir(), "backup.key")
	if err := os.WriteFile(backupKeyPath, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"backup", "restore", "--config", path, "--file", filepath.Join(t.TempDir(), "backup.hmbk"),
		"--key-file", backupKeyPath, "--confirm-backup-id", "backup_test", "--use-recovery-slot", "--confirm-recovery-slot", "slot_aws_recovery"}, logger); err != nil {
		t.Fatal(err)
	}
	if !recoveryRestore {
		t.Fatal("restore CLI did not preserve explicit Recovery selection")
	}
}

func TestInitDoesNotValidateListenersItNeverBinds(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.Server.GatewayListen = "0.0.0.0:8080"
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	previous := initializeCommand
	t.Cleanup(func() { initializeCommand = previous })
	called := false
	initializeCommand = func(loaded config.Config) error {
		called = loaded.Server.GatewayListen == "0.0.0.0:8080"
		return nil
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run([]string{"init", "--config", path}, logger); err != nil {
		t.Fatalf("offline init rejected a listener it does not bind: %v", err)
	}
	if !called {
		t.Fatal("init did not reach storage initialization")
	}
	if _, err := config.Load(path, config.LoadOptions{}); err == nil || !strings.Contains(err.Error(), "gateway_listen") {
		t.Fatalf("runtime validation no longer rejects public plaintext Gateway: %v", err)
	}
}

func TestLedgerVerifySaysWhichUnauthenticatedStateItFound(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Storage.DataDir = filepath.Join(root, "data")
	cfg.Storage.MasterKey.File = filepath.Join(root, "master.key")
	contents, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run([]string{"init", "--config", path}, logger); err != nil {
		t.Fatal(err)
	}
	// An operator meets this on the first command the runbook names, and the
	// bare "ledger chain could not be authenticated" read as corruption on a
	// directory that simply has not billed anything. It still fails — the same
	// report is what a wiped WAL and a zeroed chain checkpoint produce — but it
	// now says which of the two states it cannot tell apart.
	err = run([]string{"ledger", "verify", "--config", path}, logger)
	if err == nil {
		t.Fatal("verify passed a chain it never authenticated")
	}
	for _, expected := range []string{"holds no authenticated frames", "has not billed a request yet", "erased"} {
		if !strings.Contains(err.Error(), expected) {
			t.Fatalf("verify error %q does not contain %q", err, expected)
		}
	}
}

func TestRestoreStatusReportsSchemaMigration(t *testing.T) {
	var output strings.Builder
	writeRestoreStatus(&output, app.RestoreResult{SchemaVersionBefore: 23, SchemaVersionAfter: 27})
	for _, expected := range []string{"schema migrated from v23 to v27", "previous data directory was preserved"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("restore status %q does not contain %q", output.String(), expected)
		}
	}
}

func TestHealthcheckAcceptsOnlySuccessfulLoopbackReadiness(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		status := http.StatusServiceUnavailable
		if request.URL.Path == "/ready" {
			status = http.StatusOK
		} else if request.URL.Path == "/redirect" {
			status = http.StatusFound
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader("health")),
			Header:     make(http.Header),
			Request:    request,
		}, nil
	})}
	if err := runHealthcheckWithClient("http://127.0.0.1:8080/ready", time.Second, client); err != nil {
		t.Fatal(err)
	}
	if err := runHealthcheckWithClient("http://127.0.0.1:8080/unready", time.Second, client); err == nil {
		t.Fatal("unready endpoint passed healthcheck")
	}
	if err := runHealthcheckWithClient("http://127.0.0.1:8080/redirect", time.Second, client); err == nil {
		t.Fatal("redirect passed healthcheck")
	}
	if err := runHealthcheckWithClient("https://example.com/health/ready", time.Second, client); err == nil {
		t.Fatal("non-loopback healthcheck URL was accepted")
	}
	if err := runHealthcheckWithClient("http://127.0.0.1:8080/ready?token=secret", time.Second, client); err == nil {
		t.Fatal("healthcheck URL with query was accepted")
	}
}

func TestKeyMigrateRequiresExplicitDryRun(t *testing.T) {
	for _, args := range [][]string{{}, {"--apply"}, {"--target-config", "dst"}, {"--dry-run"}, {"--target-config", "dst", "--dry-run=false"}, {"--dry-run", "--target-config", "dst", "extra"}} {
		if err := run(append([]string{"key", "migrate"}, args...), nil); err == nil || (!strings.Contains(err.Error(), "usage: halro key migrate") && !strings.Contains(err.Error(), "flag provided but not defined")) {
			t.Fatalf("expected usage error for %v: %v", args, err)
		}
	}
}

func TestLocalBackupMaterialMustBePrivate(t *testing.T) {
	var cfg config.Config
	cfg.Storage.MasterKey.Mode = config.MasterKeyModeLocal
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "backup.key")
	if err := os.WriteFile(key, []byte(strings.Repeat("a", 32)), 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := loadBackupMaterial(cfg, key); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(key, filepath.Join(dir, "duplicate")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadBackupMaterial(cfg, key); err == nil {
		t.Fatal("Local backup accepted a hard-linked key")
	}
}
