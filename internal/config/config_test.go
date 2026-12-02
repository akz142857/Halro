package config

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
)

const validConfig = `
version: 2
server:
  gateway_listen: "127.0.0.1:8080"
  admin_listen: "127.0.0.1:8081"
  metrics_listen: "127.0.0.1:9090"
  read_header_timeout: 5s
  read_body_timeout: 15s
  shutdown_timeout: 120s
  max_header_bytes: 32768
  max_request_bytes: 10485760
tls:
  enabled: false
  certificates: []
storage:
  data_dir: "./data"
  metadata_file: "halro.db"
  master_key:
    mode: file
    file: "./master.key"
usage:
  durability: balanced
  timezone: UTC
gateway:
  route_total_timeout: 120s
  attempt_connect_timeout: 5s
  attempt_response_header_timeout: 60s
  downstream_write_timeout: 15s
  stream_max_duration: 10m
  max_total_attempts: 3
security:
  allow_private_provider_endpoints: false
  allow_private_webhooks: false
  trust_proxy_headers: false
  trusted_proxy_cidrs: []
metrics:
  enabled: true
  require_auth: true
`

func TestDecodeAndValidate(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	if cfg.Gateway.StreamMaxDuration.Value() != 10*time.Minute {
		t.Fatalf("unexpected stream duration: %s", cfg.Gateway.StreamMaxDuration.Value())
	}
}

func TestShutdownTimeoutInheritsAndCoversRouteTimeout(t *testing.T) {
	cfg, err := Decode(strings.NewReader(strings.Replace(validConfig, "  shutdown_timeout: 120s\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.ShutdownTimeout != cfg.Gateway.RouteTotalTimeout {
		t.Fatalf("shutdown timeout=%v route timeout=%v", cfg.Server.ShutdownTimeout, cfg.Gateway.RouteTotalTimeout)
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("inherited shutdown timeout was rejected: %v", err)
	}

	cfg.Server.ShutdownTimeout = Duration(time.Minute)
	if err := cfg.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), "server.shutdown_timeout must be at least gateway.route_total_timeout") {
		t.Fatalf("expected shutdown/route invariant error, got %v", err)
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	_, err := Decode(strings.NewReader(validConfig + "\nunknown: true\n"))
	if err == nil {
		t.Fatal("expected unknown field error")
	}
}

func validReplicationConfig() *Replication {
	return &Replication{
		ClusterID: "production-a",
		NodeID:    "halro-0",
		Listen:    "0.0.0.0:9910",
		Peers: []ReplicationPeer{
			{Name: "halro-1", Address: "halro-1.internal:9910", SPKISHA256: "sha256:" + strings.Repeat("a", 64)},
			{Name: "halro-2", Address: "halro-2.internal:9910", SPKISHA256: "sha256:" + strings.Repeat("b", 64)},
		},
		TLS: ReplicationTLS{CAFile: "/cluster/ca.crt", CertFile: "/cluster/tls.crt", KeyFile: "/cluster/tls.key"},
	}
}

func TestReplicationConfigurationIsOptionalAndStrict(t *testing.T) {
	standalone := Default()
	if standalone.Replication != nil || len(standalone.Warnings()) != 0 {
		t.Fatalf("Standalone acquired replication state: %#v warnings=%v", standalone.Replication, standalone.Warnings())
	}

	member := Default()
	member.Replication = validReplicationConfig()
	if err := member.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := member.Validate(LoadOptions{}); err != nil {
		t.Fatalf("valid three-member replication config was rejected: %v", err)
	}
	if warnings := member.Warnings(); len(warnings) != 0 {
		t.Fatalf("three-member config warnings=%v", warnings)
	}

	member.Replication.Peers = member.Replication.Peers[:1]
	if err := member.Validate(LoadOptions{}); err != nil {
		t.Fatalf("valid two-member replication config was rejected: %v", err)
	}
	if warnings := member.Warnings(); len(warnings) != 1 || !strings.Contains(warnings[0], "cannot accept confirmed writes") {
		t.Fatalf("two-member warning=%v", warnings)
	}
}

func TestReplicationPathsFollowStorageDataDirectory(t *testing.T) {
	cfg := Default()
	cfg.Storage.DataDir = "/srv/halro/member-a"
	if got, want := cfg.ClusterDirectoryPath(), filepath.Join(cfg.Storage.DataDir, "cluster"); got != want {
		t.Fatalf("cluster directory=%q want=%q", got, want)
	}
	if got, want := cfg.ReplicationStatePath(), filepath.Join(cfg.Storage.DataDir, "cluster", "state.json"); got != want {
		t.Fatalf("replication state=%q want=%q", got, want)
	}
	if got, want := cfg.OrderingJournalPath(), filepath.Join(cfg.Storage.DataDir, "cluster", "ordering.journal"); got != want {
		t.Fatalf("ordering journal=%q want=%q", got, want)
	}
}

func TestReplicationConfigurationRejectsAmbiguousIdentityAndTrust(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Replication)
		want   string
	}{
		{name: "cluster id", mutate: func(r *Replication) { r.ClusterID = "-cluster" }, want: "replication.cluster_id"},
		{name: "node id", mutate: func(r *Replication) { r.NodeID = "node/0" }, want: "replication.node_id"},
		{name: "listen port", mutate: func(r *Replication) { r.Listen = "0.0.0.0:0" }, want: "replication.listen port"},
		{name: "no peers", mutate: func(r *Replication) { r.Peers = nil }, want: "one or two"},
		{name: "too many peers", mutate: func(r *Replication) {
			r.Peers = append(r.Peers, ReplicationPeer{Name: "halro-3", Address: "halro-3.internal:9910", SPKISHA256: "sha256:" + strings.Repeat("c", 64)})
		}, want: "one or two"},
		{name: "self peer", mutate: func(r *Replication) { r.Peers[0].Name = r.NodeID }, want: "names this node"},
		{name: "duplicate peer name", mutate: func(r *Replication) { r.Peers[1].Name = r.Peers[0].Name }, want: "name is listed more than once"},
		{name: "duplicate peer address", mutate: func(r *Replication) { r.Peers[1].Address = r.Peers[0].Address }, want: "address is listed more than once"},
		{name: "wildcard peer", mutate: func(r *Replication) { r.Peers[0].Address = "0.0.0.0:9910" }, want: "cannot use an unspecified address"},
		{name: "bad pin", mutate: func(r *Replication) { r.Peers[0].SPKISHA256 = "sha256:not-a-pin" }, want: "64 lowercase"},
		{name: "shared certificate", mutate: func(r *Replication) { r.Peers[1].SPKISHA256 = r.Peers[0].SPKISHA256 }, want: "shared by more than one peer"},
		{name: "missing tls", mutate: func(r *Replication) { r.TLS.KeyFile = "" }, want: "no plaintext mode"},
		{name: "same cert and key", mutate: func(r *Replication) { r.TLS.KeyFile = r.TLS.CertFile }, want: "must differ"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Default()
			cfg.Replication = validReplicationConfig()
			test.mutate(cfg.Replication)
			if err := cfg.Normalize(); err != nil {
				t.Fatal(err)
			}
			err := cfg.Validate(LoadOptions{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v, want %q", err, test.want)
			}
		})
	}
}

func TestAdminMFAPolicyValidationAndRoleResolution(t *testing.T) {
	tests := []struct {
		policy        string
		administrator bool
		readOnly      bool
	}{
		{AdminMFAPolicyOptional, false, false},
		{AdminMFAPolicyRequired, true, true},
		{AdminMFAPolicyAdministratorsRequired, true, false},
	}
	for _, test := range tests {
		t.Run(test.policy, func(t *testing.T) {
			candidate := Default()
			candidate.Admin.MFAPolicy = test.policy
			if err := candidate.Validate(LoadOptions{}); err != nil {
				t.Fatalf("valid MFA policy was rejected: %v", err)
			}
			if got := candidate.Admin.MFARequiredForRole(domain.AdminRoleAdministrator); got != test.administrator {
				t.Errorf("administrator required=%t, want %t", got, test.administrator)
			}
			if got := candidate.Admin.MFARequiredForRole(domain.AdminRoleReadOnly); got != test.readOnly {
				t.Errorf("read_only required=%t, want %t", got, test.readOnly)
			}
		})
	}

	invalid := Default()
	invalid.Admin.MFAPolicy = "administrators"
	if err := invalid.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), "administrators_required") {
		t.Fatalf("invalid MFA policy error=%v", err)
	}
}

func TestAdminSetupTokenConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "default", mutate: func(*Config) {}},
		{name: "absolute file", mutate: func(cfg *Config) { cfg.Admin.SetupTokenFile = "/run/secrets/halro/setup-token" }},
		{name: "relative file", mutate: func(cfg *Config) { cfg.Admin.SetupTokenFile = "setup-token" }, wantErr: "admin.setup_token_file must be an absolute path"},
		{name: "zero ttl", mutate: func(cfg *Config) { value := Duration(0); cfg.Admin.SetupTokenTTL = &value }, wantErr: "admin.setup_token_ttl"},
		{name: "negative ttl", mutate: func(cfg *Config) { value := Duration(-time.Second); cfg.Admin.SetupTokenTTL = &value }, wantErr: "admin.setup_token_ttl"},
		{name: "too long ttl", mutate: func(cfg *Config) { value := Duration(25 * time.Hour); cfg.Admin.SetupTokenTTL = &value }, wantErr: "admin.setup_token_ttl"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Default()
			test.mutate(&cfg)
			err := cfg.Validate(LoadOptions{})
			if test.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error=%v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestExplicitZeroSetupTokenTTLIsNotDefaulted(t *testing.T) {
	payload := bytes.Replace(defaultTemplate, []byte("setup_token_ttl: 30m0s"), []byte("setup_token_ttl: 0s"), 1)
	if bytes.Equal(payload, defaultTemplate) {
		t.Fatal("default template no longer contains the expected setup token TTL")
	}
	cfg, err := Decode(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), "admin.setup_token_ttl") {
		t.Fatalf("explicit zero TTL error=%v", err)
	}
}

func TestModelCatalogConfigurationIsBounded(t *testing.T) {
	valid := Default()
	valid.ModelCatalog.Enabled = true
	valid.ModelCatalog.PinnedRevision = "sha256:" + strings.Repeat("a", 64)
	if err := valid.Validate(LoadOptions{}); err != nil {
		t.Fatalf("valid model catalog configuration was rejected: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*ModelCatalog)
		want   string
	}{
		{"short refresh", func(value *ModelCatalog) { value.RefreshInterval = Duration(time.Minute) }, "refresh_interval"},
		{"download limit", func(value *ModelCatalog) { value.MaxDownloadBytes = 1 }, "max_download_bytes"},
		{"decoded below download", func(value *ModelCatalog) { value.MaxDecodedBytes = value.MaxDownloadBytes - 1 }, "max_decoded_bytes"},
		{"compression ratio", func(value *ModelCatalog) { value.MaxCompressionRatio = 101 }, "max_compression_ratio"},
		{"entry count", func(value *ModelCatalog) { value.MaxEntries = 100001 }, "max_entries"},
		{"revision pin", func(value *ModelCatalog) { value.PinnedRevision = "sha256:not-a-digest" }, "pinned_revision"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := valid
			test.mutate(&candidate.ModelCatalog)
			if err := candidate.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q validation error, got %v", test.want, err)
			}
		})
	}
}

func TestKeySlotsConfigurationIsValidatedStatically(t *testing.T) {
	keySlots := strings.Replace(validConfig, `  master_key:
    mode: file
    file: "./master.key"`, `  master_key:
    mode: key_slots
    primary_slot: slot_aws_primary
    recovery_slot: slot_aws_recovery
    startup_deadline: 60s
    call_timeout: 5s
    allowed_kms_keys:
      - purpose: primary
        provider: aws-kms
        region: ap-southeast-1
        account: "123456789012"
        key_id: arn:aws:kms:ap-southeast-1:123456789012:key/primary
        endpoint: https://kms.invalid.example
      - purpose: recovery
        provider: aws-kms
        region: ap-southeast-2
        account: "210987654321"
        key_id: arn:aws:kms:ap-southeast-2:210987654321:key/recovery`, 1)
	cfg, err := Decode(strings.NewReader(keySlots))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("valid key_slots configuration was rejected: %v", err)
	}
}

func TestMasterKeyConfigurationRejectsModeMixing(t *testing.T) {
	cfg, err := Decode(strings.NewReader(strings.Replace(validConfig, `    file: "./master.key"`, `    file: "./master.key"
    primary_slot: forbidden`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), "key_slots fields cannot be set in file mode") {
		t.Fatalf("expected mode-mixing error, got %v", err)
	}
}

func TestDecodeRejectsLegacyMasterKeyFile(t *testing.T) {
	legacy := strings.Replace(validConfig, `  master_key:
    mode: file
    file: "./master.key"`, `  master_key_file: "./master.key"`, 1)
	if _, err := Decode(strings.NewReader(legacy)); err == nil {
		t.Fatal("legacy storage.master_key_file was accepted")
	}
}

func TestKeySlotsConfigurationRejectsUnsafeCombinations(t *testing.T) {
	valid := MasterKey{
		Mode:            MasterKeyModeKeySlots,
		PrimarySlot:     "slot_primary",
		RecoverySlot:    "slot_recovery",
		StartupDeadline: Duration(time.Minute),
		CallTimeout:     Duration(5 * time.Second),
		AllowedKMSKeys: []AllowedKMSKey{
			{Purpose: "primary", Provider: "aws-kms", Region: "ap-southeast-1", Account: "123456789012", KeyID: "arn:aws:kms:ap-southeast-1:123456789012:key/11111111-1111-4111-8111-111111111111"},
			{Purpose: "recovery", Provider: "aws-kms", Region: "ap-southeast-2", Account: "210987654321", KeyID: "arn:aws:kms:ap-southeast-2:210987654321:key/22222222-2222-4222-8222-222222222222"},
		},
	}
	tests := []struct {
		name   string
		mutate func(*MasterKey)
		want   string
	}{
		{
			name: "same slot", mutate: func(value *MasterKey) { value.RecoverySlot = value.PrimarySlot },
			want: "primary_slot and recovery_slot must be different",
		},
		{
			name: "call timeout reaches total deadline", mutate: func(value *MasterKey) { value.CallTimeout = value.StartupDeadline },
			want: "call_timeout must be positive and less than startup_deadline",
		},
		{
			name: "same KMS key", mutate: func(value *MasterKey) {
				value.AllowedKMSKeys[1] = value.AllowedKMSKeys[0]
				value.AllowedKMSKeys[1].Purpose = "recovery"
			},
			want: "primary and recovery allowlists must not use the same KMS key",
		},
		{
			name: "endpoint query", mutate: func(value *MasterKey) {
				value.AllowedKMSKeys[0].Endpoint = "https://kms.example.test?credential=forbidden"
			},
			want: "endpoint must be an HTTPS origin without userinfo, path, query, or fragment",
		},
		{
			name: "unknown provider", mutate: func(value *MasterKey) { value.AllowedKMSKeys[0].Provider = "future-kms" },
			want: "provider is not available in this release",
		},
		{
			name: "account mismatch", mutate: func(value *MasterKey) { value.AllowedKMSKeys[0].Account = "999999999999" },
			want: "full KMS Key ARN matching region and account",
		},
		{
			name: "region mismatch", mutate: func(value *MasterKey) { value.AllowedKMSKeys[0].Region = "us-east-1" },
			want: "full KMS Key ARN matching region and account",
		},
		{
			name: "alias not key", mutate: func(value *MasterKey) {
				value.AllowedKMSKeys[0].KeyID = "arn:aws:kms:ap-southeast-1:123456789012:alias/primary"
			},
			want: "full KMS Key ARN matching region and account",
		},
		{
			name: "asymmetric algorithm", mutate: func(value *MasterKey) { value.AllowedKMSKeys[0].Algorithm = "RSAES_OAEP_SHA_256" },
			want: "algorithm must be SYMMETRIC_DEFAULT",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := valid
			candidate.AllowedKMSKeys = append([]AllowedKMSKey(nil), valid.AllowedKMSKeys...)
			test.mutate(&candidate)
			err := errors.Join(validateMasterKey(candidate)...)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestPublicPlaintextListenerPolicy(t *testing.T) {
	cfg, err := Decode(strings.NewReader(strings.Replace(validConfig, `127.0.0.1:8080`, `0.0.0.0:8080`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("expected public plaintext gateway to fail")
	}
	if err := cfg.Validate(LoadOptions{AllowInsecurePublicGateway: true}); err != nil {
		t.Fatalf("gateway override should be allowed: %v", err)
	}
}

func TestPublicAdminCannotUseGatewayOverride(t *testing.T) {
	cfg, err := Decode(strings.NewReader(strings.Replace(validConfig, `127.0.0.1:8081`, `0.0.0.0:8081`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{AllowInsecurePublicGateway: true}); err == nil {
		t.Fatal("public plaintext admin must always fail")
	}
}

func TestMetricsNonLoopbackRequiresDedicatedMutualTLS(t *testing.T) {
	cfg, err := Decode(strings.NewReader(strings.Replace(validConfig, `127.0.0.1:9090`, `0.0.0.0:9090`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("non-loopback plaintext Metrics listener was accepted")
	}
	cfg.TLS.Enabled = true
	cfg.TLS.Certificates = []TLSCertificate{{CertFile: "gateway.crt", KeyFile: "gateway.key"}}
	cfg.Metrics.CredentialFile = "metrics-credentials.json"
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("global server-only TLS was accepted as Metrics mutual identity")
	}
	cfg.Metrics.TLS = MetricsTLS{
		Enabled: true, CertFile: "metrics.crt", KeyFile: "metrics.key", ClientCAFile: "metrics-ca.crt",
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("dedicated Metrics mTLS was rejected: %v", err)
	}
	cfg.Metrics.TLS.ClientCAFile = ""
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("Metrics TLS without a client CA was accepted")
	}
}

func TestHAStatusRequiresHAAuthenticatedMetricsAndSeparateCredential(t *testing.T) {
	cfg := Default()
	cfg.Metrics.HAStatus = HAStatusAccess{Enabled: true, CredentialFile: "ha-status.json"}
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("Standalone HA status was accepted")
	}
	cfg.Replication = validReplicationConfig()
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("HA status without Metrics mTLS was accepted")
	}
	cfg.Metrics.TLS = MetricsTLS{Enabled: true, CertFile: "metrics.crt", KeyFile: "metrics.key", ClientCAFile: "metrics-ca.crt"}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("valid HA status access rejected: %v", err)
	}
	cfg.Metrics.CredentialFile = cfg.Metrics.HAStatus.CredentialFile
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("HA status credential shared with Metrics was accepted")
	}
	cfg.Metrics.CredentialFile = "metrics.json"
	cfg.Audit.Anchor.CredentialFile = cfg.Metrics.HAStatus.CredentialFile
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("HA status credential shared with audit anchor was accepted")
	}
	cfg.Audit.Anchor.CredentialFile = ""
	cfg.Metrics.HAStatus.Enabled = false
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("disabled HA status retained a credential path")
	}
	cfg.Metrics.HAStatus.CredentialFile = ""
	cfg.Metrics.HAStatus.IncludePrefixDigest = true
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("disabled HA status allowed prefix disclosure")
	}
}

func TestAuditAnchorRequiresMetricsAndCredentialFile(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Audit.Anchor = AuditAnchor{
		Enabled: true, Sink: AuditAnchorSinkDeadManPull,
		Interval: Duration(5 * time.Minute), RecordDelta: 500,
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("dead_man_pull sink without a credential file was accepted")
	}
	cfg.Audit.Anchor.CredentialFile = "anchor-credentials.json"
	// The anchor feed carries chain heads and the credential that fetches them;
	// in the clear, anyone on the path reads one and takes the other.
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("dead_man_pull sink without metrics.tls was accepted")
	}
	cfg.Metrics.TLS = MetricsTLS{
		Enabled: true, CertFile: "metrics.crt", KeyFile: "metrics.key", ClientCAFile: "metrics-ca.crt",
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("valid audit.anchor configuration was rejected: %v", err)
	}
	// One credential for both endpoints collapses the witness into the same
	// domain as the thing it witnesses.
	cfg.Metrics.CredentialFile = cfg.Audit.Anchor.CredentialFile
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("an anchor credential shared with metrics was accepted")
	}
	cfg.Metrics.CredentialFile = "metrics-credentials.json"
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("distinct credential files were rejected: %v", err)
	}
	cfg.Metrics.Enabled = false
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("dead_man_pull sink without metrics.enabled was accepted — the anchor endpoint has nowhere to be served")
	}
}

func TestAuditAnchorRejectsUnimplementedAndUnknownSinks(t *testing.T) {
	for _, sink := range []string{AuditAnchorSinkSyslog, AuditAnchorSinkS3ObjectLock, "not_a_sink"} {
		cfg, err := Decode(strings.NewReader(validConfig))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Audit.Anchor = AuditAnchor{
			Enabled: true, Sink: sink, Interval: Duration(5 * time.Minute), RecordDelta: 500,
			CredentialFile: "anchor-credentials.json",
		}
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Validate(LoadOptions{}); err == nil {
			t.Fatalf("sink %q was accepted", sink)
		}
	}
}

func TestAuditAnchorRejectsInvalidIntervalAndRecordDelta(t *testing.T) {
	base := func(t *testing.T) Config {
		t.Helper()
		cfg, err := Decode(strings.NewReader(validConfig))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Audit.Anchor = AuditAnchor{
			Enabled: true, Sink: AuditAnchorSinkDeadManPull, Interval: Duration(5 * time.Minute),
			RecordDelta: 500, CredentialFile: "anchor-credentials.json",
		}
		if err := cfg.Normalize(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := base(t)
	cfg.Audit.Anchor.Interval = 0
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("zero interval was accepted")
	}
	cfg = base(t)
	cfg.Audit.Anchor.Interval = Duration(2 * time.Hour)
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("interval beyond one hour was accepted")
	}
	cfg = base(t)
	cfg.Audit.Anchor.RecordDelta = 0
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("zero record_delta was accepted")
	}
}

// The template is the annotated form of Default(), and an annotated copy of a
// struct is a copy that drifts. Changing a default without updating the file an
// operator actually receives would leave the two disagreeing silently — and the
// file is the one that wins, because it is what gets loaded.
func TestDefaultTemplateMatchesDefault(t *testing.T) {
	written, err := Decode(bytes.NewReader(defaultTemplate))
	if err != nil {
		t.Fatalf("the first-run template does not decode: %v", err)
	}
	if err := written.Normalize(); err != nil {
		t.Fatal(err)
	}
	expected := Default()
	if err := expected.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(written, expected) {
		t.Fatalf("the first-run template no longer matches Default()\n template: %#v\n default:  %#v", written, expected)
	}
	if err := written.Validate(LoadOptions{}); err != nil {
		t.Fatalf("the config written on first run does not validate: %v", err)
	}
	if !bytes.Contains(defaultTemplate, []byte("#")) {
		t.Fatal("the first-run template carries no comments, which is the whole point of it")
	}
}

// TestAbsentSourceRateLimitTakesTheDefaultBudget covers a security control that
// used to switch itself off. Decode does not merge onto Default(), so a config
// file written before this setting existed produced a zero budget — and zero
// meant "disabled", leaving pre-authentication work unbounded on exactly the
// installs nobody had revisited. Absent and explicitly-zero are now different
// answers.
func TestAbsentSourceRateLimitTakesTheDefaultBudget(t *testing.T) {
	var absent Config
	absent.Normalize()
	if got := absent.Gateway.SourceRateLimit.SourceRequestsPerMinute(); got != defaultSourceRequestsPerMinute {
		t.Fatalf("absent budget resolved to %d, want the default %d", got, defaultSourceRequestsPerMinute)
	}

	// An operator who writes 0 still gets the limiter disabled; the point is
	// that they had to say so.
	disabled := Config{}
	zero := 0
	disabled.Gateway.SourceRateLimit.RequestsPerMinute = &zero
	disabled.Normalize()
	if got := disabled.Gateway.SourceRateLimit.SourceRequestsPerMinute(); got != 0 {
		t.Fatalf("an explicit zero resolved to %d, want 0", got)
	}
}

// An omitted pricing clock tolerance used to survive Load as zero, because
// nothing merges Default() into a decoded config. A zero forward tolerance is
// rejected by the store on every priced attempt, so a config that simply did not
// mention the key made the Gateway fail closed on all traffic to any deployment
// with a price.
func TestAbsentPricingClockTolerancesTakeTheirDefaults(t *testing.T) {
	var absent Config
	if err := absent.Normalize(); err != nil {
		t.Fatal(err)
	}
	if got := absent.Gateway.PricingClockRollbackTolerance.Value(); got != DefaultPricingClockRollbackTolerance {
		t.Fatalf("absent rollback tolerance resolved to %s, want %s", got, DefaultPricingClockRollbackTolerance)
	}
	if got := absent.Gateway.PricingClockForwardTolerance.Value(); got != DefaultPricingClockForwardTolerance {
		t.Fatalf("absent forward tolerance resolved to %s, want %s", got, DefaultPricingClockForwardTolerance)
	}
}

// The rollback tolerance has a floor because concurrent price selections on one
// deployment can reach their durable pin out of capture order, which reads as a
// small backwards step against the high-water mark. Below the floor, ordinary
// concurrency would quarantine a deployment for a clock rollback that never
// happened. See ADR 0012, "Amendment 2026-08-07".
func TestPricingClockRollbackToleranceHasAFloor(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	cfg.Gateway.PricingClockRollbackTolerance = Duration(MinPricingClockRollbackTolerance - time.Millisecond)
	err = cfg.Validate(LoadOptions{})
	if err == nil {
		t.Fatal("a rollback tolerance below the floor was accepted")
	}
	if !strings.Contains(err.Error(), "pricing_clock_rollback_tolerance") {
		t.Fatalf("unexpected error: %v", err)
	}

	cfg.Gateway.PricingClockRollbackTolerance = Duration(MinPricingClockRollbackTolerance)
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("the floor itself was rejected: %v", err)
	}
}

// loadTLSFixture returns validConfig with its tls block replaced, normalized and
// validated the way Load does. Listener validation is skipped so these cases
// speak only about the certificate list.
func loadTLSFixture(t *testing.T, tlsBlock string) error {
	t.Helper()
	raw := strings.Replace(validConfig, "tls:\n  enabled: false\n  certificates: []\n", tlsBlock, 1)
	if raw == validConfig {
		t.Fatal("tls block was not substituted; the fixture drifted")
	}
	cfg, err := Decode(strings.NewReader(raw))
	if err != nil {
		return err
	}
	if err := cfg.Normalize(); err != nil {
		return err
	}
	return cfg.Validate(LoadOptions{SkipListenerValidation: true})
}

func TestTLSCertificateListValidation(t *testing.T) {
	cases := []struct {
		name      string
		tlsBlock  string
		wantError bool
	}{
		{
			name:      "single entry is accepted",
			tlsBlock:  "tls:\n  enabled: true\n  certificates:\n    - cert_file: \"/etc/halro/a.pem\"\n      key_file: \"/etc/halro/a.key\"\n",
			wantError: false,
		},
		{
			name:      "several entries are accepted",
			tlsBlock:  "tls:\n  enabled: true\n  certificates:\n    - cert_file: \"/etc/halro/a.pem\"\n      key_file: \"/etc/halro/a.key\"\n    - cert_file: \"/etc/halro/b.pem\"\n      key_file: \"/etc/halro/b.key\"\n",
			wantError: false,
		},
		{
			name:      "enabled with an empty list is refused",
			tlsBlock:  "tls:\n  enabled: true\n  certificates: []\n",
			wantError: true,
		},
		{
			name:      "an entry missing its key is refused",
			tlsBlock:  "tls:\n  enabled: true\n  certificates:\n    - cert_file: \"/etc/halro/a.pem\"\n",
			wantError: true,
		},
		{
			name:      "the same certificate listed twice is refused",
			tlsBlock:  "tls:\n  enabled: true\n  certificates:\n    - cert_file: \"/etc/halro/a.pem\"\n      key_file: \"/etc/halro/a.key\"\n    - cert_file: \"/etc/halro/a.pem\"\n      key_file: \"/etc/halro/other.key\"\n",
			wantError: true,
		},
		{
			name:      "certificates while TLS is disabled are refused",
			tlsBlock:  "tls:\n  enabled: false\n  certificates:\n    - cert_file: \"/etc/halro/a.pem\"\n      key_file: \"/etc/halro/a.key\"\n",
			wantError: true,
		},
		{
			name:      "the legacy scalar keys are no longer accepted",
			tlsBlock:  "tls:\n  enabled: true\n  cert_file: \"/etc/halro/a.pem\"\n  key_file: \"/etc/halro/a.key\"\n",
			wantError: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := loadTLSFixture(t, testCase.tlsBlock)
			if testCase.wantError && err == nil {
				t.Fatal("configuration was accepted but should have been refused")
			}
			if !testCase.wantError && err != nil {
				t.Fatalf("configuration was refused: %v", err)
			}
		})
	}
}

func TestTLSCertificateListIsBounded(t *testing.T) {
	var builder strings.Builder
	builder.WriteString("tls:\n  enabled: true\n  certificates:\n")
	for index := 0; index <= MaxTLSCertificates; index++ {
		fmt.Fprintf(&builder, "    - cert_file: \"/etc/halro/%d.pem\"\n      key_file: \"/etc/halro/%d.key\"\n", index, index)
	}
	if err := loadTLSFixture(t, builder.String()); err == nil {
		t.Fatalf("a list of %d certificates was accepted", MaxTLSCertificates+1)
	}
}

func TestTLSCertificatePathsAreMadeAbsolute(t *testing.T) {
	raw := strings.Replace(validConfig, "tls:\n  enabled: false\n  certificates: []\n",
		"tls:\n  enabled: true\n  certificates:\n    - cert_file: \"./tls/a.pem\"\n      key_file: \"./tls/a.key\"\n", 1)
	cfg, err := Decode(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	entry := cfg.TLS.Certificates[0]
	if !strings.HasPrefix(entry.CertFile, "/") || !strings.HasPrefix(entry.KeyFile, "/") {
		t.Fatalf("relative certificate paths survived normalization: %+v", entry)
	}
}

// The errors-only file is new, so a config file written before it existed
// carries no block for it at all. Refusing to start over an absent limit for a
// destination that is switched off would brick every existing data directory —
// which is what a fail-closed check costs when the thing it closes on is
// absence rather than ambiguity.
func TestAnAbsentErrorFileBlockIsAcceptedAndDefaulted(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.Logging.ErrorFile.Enabled {
		t.Fatal("a config with no error_file block enabled one")
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("a config predating the error file was refused: %v", err)
	}
	if cfg.Logging.ErrorFile.SizeLimitMB() != DefaultErrorFileMaxSizeMB ||
		cfg.Logging.ErrorFile.FileLimit() != DefaultErrorFileMaxFiles {
		t.Fatalf("unset limits did not resolve to the defaults: %#v", cfg.Logging.ErrorFile)
	}
}

// A limit an operator actually wrote is a decision, and is held to the same
// range as the ordinary log's whether or not the file is switched on — so a
// value that only becomes invalid on the day it is wanted is caught now.
func TestExplicitErrorFileLimitsAreRangeChecked(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		errorFile ErrorFile
	}{
		{"size above the ceiling", ErrorFile{MaxSizeMB: 8192}},
		{"negative size", ErrorFile{MaxSizeMB: -1}},
		{"generations above the ceiling", ErrorFile{MaxFiles: 500}},
		{"a path naming a directory", ErrorFile{File: "/var/log/halro/"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cfg, err := Decode(strings.NewReader(validConfig))
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Normalize(); err != nil {
				t.Fatal(err)
			}
			cfg.Logging.ErrorFile = testCase.errorFile
			if err := cfg.Validate(LoadOptions{}); err == nil {
				t.Fatalf("%#v was accepted", testCase.errorFile)
			}
		})
	}
}

// Two sinks on one path is not a stricter log, it is a corrupted one: each
// holds its own offset and rotates on its own count, so they overwrite each
// other's records and rotate mid-file.
func TestTheErrorFileCannotShareThePlainLogsPath(t *testing.T) {
	cfg, err := Decode(strings.NewReader(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	cfg.Logging.Output = LogOutputBoth
	cfg.Logging.File = "/var/log/halro/halro.log"
	cfg.Logging.ErrorFile = ErrorFile{Enabled: true, File: "/var/log/halro/halro.log"}
	if err := cfg.Validate(LoadOptions{}); err == nil {
		t.Fatal("both sinks were pointed at one path")
	}
	cfg.Logging.ErrorFile.File = "/var/log/halro/halro-error.log"
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("two distinct paths were refused: %v", err)
	}
	// The two defaults differ, so leaving both unset can never collide.
	cfg.Logging.File, cfg.Logging.ErrorFile.File = "", ""
	if cfg.LogFilePath() == cfg.ErrorLogFilePath() {
		t.Fatal("the default paths collide")
	}
	if err := cfg.Validate(LoadOptions{}); err != nil {
		t.Fatalf("the defaults were refused: %v", err)
	}
}

// An absent hot-state limit takes the §14 default, and one outside its bounds
// is refused rather than read as no limit.
func TestLedgerHotStateLimitIsDefaultedAndBounded(t *testing.T) {
	var absent Config
	if err := absent.Normalize(); err != nil {
		t.Fatal(err)
	}
	if absent.Ledger.MaxHotStateBytes != DefaultLedgerMaxHotStateBytes {
		t.Fatalf("absent limit resolved to %d", absent.Ledger.MaxHotStateBytes)
	}
	for _, value := range []int64{-1, MinLedgerMaxHotStateBytes - 1, MaxLedgerMaxHotStateBytes + 1} {
		candidate := Default()
		candidate.Ledger.MaxHotStateBytes = value
		if err := candidate.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), "max_hot_state_bytes") {
			t.Fatalf("limit %d err=%v", value, err)
		}
	}
}

func TestMinimalYAMLDefaultsAndSafetyBounds(t *testing.T) {
	// F-38: minimal YAML omitting ledger.seal must keep sealing enabled.
	decoded, err := Decode(strings.NewReader("server:\n  gateway_listen: 127.0.0.1:8080\n  admin_listen: 127.0.0.1:8081\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := decoded.Normalize(); err != nil {
		t.Fatal(err)
	}
	if !decoded.Ledger.Seal.Enabled || !decoded.Ledger.Seal.Compress {
		t.Fatalf("minimal YAML disabled ledger sealing: %+v", decoded.Ledger.Seal)
	}
	if decoded.Admin.DeveloperWorkbench != "enabled" {
		t.Fatalf("loopback admin listener workbench = %q, want enabled", decoded.Admin.DeveloperWorkbench)
	}

	// Explicit ledger.seal.enabled: false must still be respected.
	disabledSeal, err := Decode(strings.NewReader("ledger:\n  seal:\n    enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if disabledSeal.Ledger.Seal.Enabled {
		t.Fatal("explicit ledger.seal.enabled: false was overwritten")
	}

	// F-23: non-loopback Admin listener defaults developer_workbench to disabled.
	exposed, err := Decode(strings.NewReader("server:\n  admin_listen: 0.0.0.0:8081\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := exposed.Normalize(); err != nil {
		t.Fatal(err)
	}
	if exposed.Admin.DeveloperWorkbench != "disabled" {
		t.Fatalf("non-loopback admin listener workbench = %q, want disabled", exposed.Admin.DeveloperWorkbench)
	}

	// F-38: usage.console_window_days > MaxConsoleWindowDays must fail Validate.
	tooWide := Default()
	tooWide.Usage.ConsoleWindowDays = MaxConsoleWindowDays + 1
	if err := tooWide.Validate(LoadOptions{}); err == nil || !strings.Contains(err.Error(), "console_window_days") {
		t.Fatalf("console_window_days=%d err=%v, want validation error", tooWide.Usage.ConsoleWindowDays, err)
	}
}
