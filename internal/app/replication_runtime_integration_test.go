package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/replication"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
)

// replicationPair is a Primary and one Replica opened over loopback TLS,
// with neither replication transport serving yet.
type replicationPair struct {
	primaryConfig, replicaConfig     config.Config
	primary, replica                 *Runtime
	listenerPrimary, listenerReplica net.Listener
	bootstrap                        BootstrapResult
	adminPassword                    []byte
	logger                           *slog.Logger
}

func openReplicationPair(t *testing.T) *replicationPair {
	t.Helper()
	pair, _ := openReplicationGroup(t, false)
	return pair
}

func openReplicationGroup(t *testing.T, three bool) (*replicationPair, *Runtime) {
	t.Helper()
	return openReplicationGroupShaped(t, three, nil)
}

func openReplicationGroupShaped(t *testing.T, three bool, shape func(*config.Config)) (*replicationPair, *Runtime) {
	t.Helper()
	primaryConfig := testConfig(t)
	adminPassword := []byte("correct horse battery staple")
	if err := Initialize(primaryConfig); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapAdmin(context.Background(), primaryConfig, "admin", adminPassword); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := Bootstrap(context.Background(), primaryConfig, BootstrapOptions{
		ProviderName: "Test", ProviderType: domain.ProviderOpenAI, ProviderBaseURL: "https://api.openai.com",
		ProviderModel: "gpt-test", PublicModel: "chat", ProjectName: "HA", BillingMode: domain.BillingModeFree,
	}, []byte("provider-secret"))
	if err != nil {
		t.Fatal(err)
	}
	standalone, err := OpenWithOptions(context.Background(), primaryConfig, slog.New(slog.NewTextHandler(io.Discard, nil)), OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := standalone.Close(); err != nil {
		t.Fatal(err)
	}

	replicaRoot := t.TempDir()
	replicaConfig := primaryConfig
	replicaConfig.Storage.DataDir = filepath.Join(replicaRoot, "data")
	replicaConfig.Storage.MasterKey.File = filepath.Join(replicaRoot, "master.key")
	copyTestTree(t, primaryConfig.Storage.DataDir, replicaConfig.Storage.DataDir)
	copyTestRegularFile(t, primaryConfig.Storage.MasterKey.File, replicaConfig.Storage.MasterKey.File)

	listenerPrimary, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listenerReplica, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		listenerPrimary.Close()
		t.Fatal(err)
	}
	ca, caKey := makeReplicationCertificate(t, nil, nil, true, "halro-test-ca")
	primaryCert, primaryKey := makeReplicationCertificate(t, ca, caKey, false, "halro-0")
	replicaCert, replicaKey := makeReplicationCertificate(t, ca, caKey, false, "halro-1")
	primaryTLS := writeReplicationTLSFiles(t, t.TempDir(), ca, primaryCert, primaryKey)
	replicaTLS := writeReplicationTLSFiles(t, t.TempDir(), ca, replicaCert, replicaKey)
	primaryPin := sha256.Sum256(primaryCert.RawSubjectPublicKeyInfo)
	replicaPin := sha256.Sum256(replicaCert.RawSubjectPublicKeyInfo)
	primaryConfig.Replication = &config.Replication{
		ClusterID: "production-a", NodeID: "halro-0", Listen: listenerPrimary.Addr().String(), TLS: primaryTLS,
		Peers: []config.ReplicationPeer{{Name: "halro-1", Address: listenerReplica.Addr().String(), SPKISHA256: "sha256:" + hex.EncodeToString(replicaPin[:])}},
	}
	// The bootstrap helper normalized a standalone file. Re-evaluate
	// the omitted WAL default with the membership now in place.
	primaryConfig.Usage.WALFlushInterval = 0
	if shape != nil {
		shape(&primaryConfig)
	}
	if err := primaryConfig.Normalize(); err != nil {
		t.Fatal(err)
	}
	replicaConfig.Replication = &config.Replication{
		ClusterID: "production-a", NodeID: "halro-1", Listen: listenerReplica.Addr().String(), TLS: replicaTLS,
		Peers: []config.ReplicationPeer{{Name: "halro-0", Address: listenerPrimary.Addr().String(), SPKISHA256: "sha256:" + hex.EncodeToString(primaryPin[:])}},
	}
	var thirdConfig config.Config
	if three {
		root := t.TempDir()
		thirdConfig = primaryConfig
		thirdConfig.Storage.DataDir = filepath.Join(root, "data")
		thirdConfig.Storage.MasterKey.File = filepath.Join(root, "master.key")
		copyTestTree(t, primaryConfig.Storage.DataDir, thirdConfig.Storage.DataDir)
		copyTestRegularFile(t, primaryConfig.Storage.MasterKey.File, thirdConfig.Storage.MasterKey.File)
		cert, key := makeReplicationCertificate(t, ca, caKey, false, "halro-2")
		pin := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
		thirdConfig.Replication = &config.Replication{
			ClusterID: "production-a", NodeID: "halro-2", Listen: unusedLoopbackAddress(t),
			TLS:   writeReplicationTLSFiles(t, root, ca, cert, key),
			Peers: []config.ReplicationPeer{replicaConfig.Replication.Peers[0], primaryConfig.Replication.Peers[0]},
		}
		peer := config.ReplicationPeer{Name: "halro-2", Address: thirdConfig.Replication.Listen, SPKISHA256: "sha256:" + hex.EncodeToString(pin[:])}
		primaryConfig.Replication.Peers = append(primaryConfig.Replication.Peers, peer)
		replicaConfig.Replication.Peers = append(replicaConfig.Replication.Peers, peer)
		if err := EstablishMemberState(context.Background(), thirdConfig, replication.RoleReplica, "inc_01", 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := EstablishMemberState(context.Background(), primaryConfig, replication.RolePrimary, "inc_01", 1); err != nil {
		t.Fatal(err)
	}
	if err := EstablishMemberState(context.Background(), replicaConfig, replication.RoleReplica, "inc_01", 1); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	primary, err := OpenWithOptions(context.Background(), primaryConfig, logger, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { primary.Close() })
	// This harness serves only the replication listeners; no HTTP listener can
	// own an admitted request. Production installs the real net/http drain in
	// RunWithReady before starting this same replication transport.
	primary.replication.plannedStepdownDrain = func() error { return nil }
	replica, err := OpenWithOptions(context.Background(), replicaConfig, logger, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { replica.Close() })
	var third *Runtime
	if three {
		third, err = OpenWithOptions(context.Background(), thirdConfig, logger, OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { third.Close() })
	}
	return &replicationPair{
		primaryConfig: primaryConfig, replicaConfig: replicaConfig, primary: primary, replica: replica,
		listenerPrimary: listenerPrimary, listenerReplica: listenerReplica, bootstrap: bootstrap,
		adminPassword: adminPassword, logger: logger,
	}, third
}

func TestPrimaryAndReplicaRuntimesReplicateAndApplyAnAuditFrame(t *testing.T) {
	pair := openReplicationPair(t)
	primaryConfig, replicaConfig := pair.primaryConfig, pair.replicaConfig
	primary, replica := pair.primary, pair.replica
	listenerPrimary, listenerReplica := pair.listenerPrimary, pair.listenerReplica
	bootstrap, adminPassword, logger := pair.bootstrap, pair.adminPassword, pair.logger
	beforeReplicaMetadata, err := os.ReadFile(replicaConfig.MetadataPath())
	if err != nil {
		t.Fatal(err)
	}
	beforeReplicaAudit, err := os.ReadFile(replicaConfig.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	replica.replicaAdminRouter().ServeHTTP(login, adminRequest(t, http.MethodPost, "/admin/api/v1/session/login", map[string]string{
		"username": "admin", "password": string(adminPassword),
	}))
	if login.Code != http.StatusOK || len(login.Result().Cookies()) == 0 {
		t.Fatalf("Replica admin login=%d body=%s", login.Code, login.Body.String())
	}
	afterReplicaMetadata, _ := os.ReadFile(replicaConfig.MetadataPath())
	afterReplicaAudit, _ := os.ReadFile(replicaConfig.AuditPath())
	if string(afterReplicaMetadata) != string(beforeReplicaMetadata) || string(afterReplicaAudit) != string(beforeReplicaAudit) {
		t.Fatal("Replica admin login mutated replicated metadata or Audit")
	}
	rejected := httptest.NewRecorder()
	replica.gatewayRouter().ServeHTTP(rejected, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if rejected.Code != http.StatusServiceUnavailable || rejected.Header().Get("Retry-After") != "1" {
		t.Fatalf("Replica gateway response=%d retry-after=%q body=%s", rejected.Code, rejected.Header().Get("Retry-After"), rejected.Body.String())
	}
	ready := httptest.NewRecorder()
	replica.gatewayRouter().ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
	if ready.Code != http.StatusOK {
		t.Fatalf("Replica readiness=%d body=%s", ready.Code, ready.Body.String())
	}

	primaryContext, primaryCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer primaryCancel()
	replicaContext, replicaCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer replicaCancel()
	primaryError := make(chan error, 1)
	replicaError := make(chan error, 1)
	go func() { primaryError <- primary.replication.serve(primaryContext, listenerPrimary) }()
	go func() { replicaError <- replica.replication.serve(replicaContext, listenerReplica) }()
	startupDeadline := time.Now().Add(8 * time.Second)
	for !primary.replication.startupReady.Load() {
		if time.Now().After(startupDeadline) {
			t.Fatal("Primary did not complete startup peer adjudication")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-primaryError:
		t.Fatalf("Primary replication transport stopped before object replication: %v", err)
	case err := <-replicaError:
		t.Fatalf("replication transport stopped before object replication: %v", err)
	default:
	}
	objectName := "file_runtime.content"
	objectBytes := []byte("sealed-runtime-provider-object")
	objectContext, objectCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer objectCancel()
	if err := primary.replication.replicateProviderObject(objectContext, objectName, objectBytes); err != nil {
		select {
		case transportErr := <-primaryError:
			t.Fatalf("replicate object: %v; Primary transport: %v", err, transportErr)
		case transportErr := <-replicaError:
			t.Fatalf("replicate object: %v; Replica transport: %v", err, transportErr)
		default:
			t.Fatal(err)
		}
	}
	replicatedObject, err := os.ReadFile(filepath.Join(replicaConfig.Storage.DataDir, "provider-objects", objectName))
	if err != nil || string(replicatedObject) != string(objectBytes) {
		t.Fatalf("replicated provider object=%q err=%v", replicatedObject, err)
	}
	key, err := primary.store.GetGatewayKey(context.Background(), bootstrap.KeyID)
	if err != nil {
		t.Fatal(err)
	}
	key.Enabled = false
	if _, err := primary.store.PutGatewayKey(context.Background(), key, key.Revision, nil); err != nil {
		t.Fatal(err)
	}
	if got := primary.replication.requiredWaits[requiredMetadata][0].Load(); got != 1 {
		t.Fatalf("revoking the Gateway key did not complete a required metadata confirmation: %d", got)
	}
	revocationDeadline := time.Now().Add(5 * time.Second)
	for {
		replicatedKey, readErr := replica.store.GetGatewayKey(context.Background(), bootstrap.KeyID)
		if readErr == nil && !replicatedKey.Enabled {
			break
		}
		if time.Now().After(revocationDeadline) {
			t.Fatalf("revoked Gateway Key did not survive replication: enabled=%v err=%v", replicatedKey.Enabled, readErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := primary.audit.Append(context.Background(), audit.Event{
		EventID: "evt_runtime_replication", OccurredAt: time.Now().UTC(), ActorType: "system",
		Action: "replication.integration", Outcome: "success",
	}); err != nil {
		t.Fatal(err)
	}
	request, err := primary.accounting.BeginRequestDetailed(context.Background(),
		bootstrap.ProjectID, bootstrap.KeyID, "req_runtime_usage_replication", "chat")
	if err != nil {
		t.Fatal(err)
	}
	_, err = primary.accounting.ReserveAttemptDetailed(context.Background(), request, 1_000, 100,
		budget.AttemptMetadata{RouteID: bootstrap.RouteID, ProviderID: bootstrap.ProviderID,
			ProviderModel: "gpt-test", AttemptNumber: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := primary.replication.requiredWaits[requiredLedger][0].Load(); got != 1 {
		t.Fatalf("reserving an attempt did not complete a required Ledger confirmation: %d", got)
	}
	ledgerHead := primary.usage.Watermark()
	deadline := time.Now().Add(8 * time.Second)
	for {
		primaryState := primary.replication.publisher.Snapshot()
		replicaState := replica.replication.publisher.Snapshot()
		if primaryState.ConfirmedIndex >= 2 && primaryState.DurableIndex == primaryState.ConfirmedIndex &&
			replicaState.DurableIndex == primaryState.ConfirmedIndex && replicaState.ConfirmedIndex == primaryState.ConfirmedIndex &&
			replicaState.AppliedIndex == primaryState.ConfirmedIndex &&
			replica.audit.Summary().Records == primary.audit.Summary().Records &&
			replica.usage != nil && replica.usage.Watermark().Sequence == ledgerHead.Sequence {
			break
		}
		if time.Now().After(deadline) {
			var replicaUsage uint64
			if replica.usage != nil {
				replicaUsage = replica.usage.Watermark().Sequence
			}
			t.Fatalf("replication did not converge: primary=%#v replica=%#v audit=%d/%d usage=%d/%d",
				primaryState, replicaState, primary.audit.Summary().Records, replica.audit.Summary().Records,
				replicaUsage, ledgerHead.Sequence)
		}
		time.Sleep(10 * time.Millisecond)
	}
	replicaCancel()
	if err := <-replicaError; err != nil {
		t.Fatalf("Replica replication serve shutdown: %v", err)
	}
	if err := replica.Close(); err != nil {
		t.Fatal(err)
	}
	// A Replica shuts down the way a Standalone does: its applied state goes
	// to a snapshot, so the promotion below resumes rather than replaying from
	// the first frame.
	if info, err := os.Stat(replicaConfig.LedgerStatePath()); err != nil || info.Size() == 0 {
		t.Fatalf("Replica wrote no state snapshot on shutdown: err=%v", err)
	}
	replicaState, err := ClusterStatus(context.Background(), replicaConfig)
	if err != nil {
		t.Fatal(err)
	}
	stepdownContext, stepdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stepdownCancel()
	promoted, err := StepdownMember(stepdownContext, replicaConfig, "halro-1", PromoteMemberOptions{
		ExpectedTerm: replicaState.Term, ExpectedAppliedIndex: replicaState.AppliedIndex,
		OldPrimaryNodeID: "halro-0", Username: "admin", Password: adminPassword,
	})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.State.Role != replication.RolePrimary || promoted.State.Term != replicaState.Term+1 {
		t.Fatalf("promoted state=%#v", promoted.State)
	}
	oldPrimaryState, err := ClusterStatus(context.Background(), primaryConfig)
	if err != nil {
		t.Fatal(err)
	}
	if oldPrimaryState.Role != replication.RoleReplica || oldPrimaryState.PromisedTerm != promoted.State.Term {
		t.Fatalf("old Primary did not durably step down: %#v", oldPrimaryState)
	}
	primaryCancel()
	if err := <-primaryError; err != nil {
		t.Fatalf("Primary replication serve shutdown: %v", err)
	}
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	rejoined, err := OpenWithOptions(context.Background(), primaryConfig, logger, OpenOptions{})
	if err != nil {
		t.Fatalf("former Primary could not reopen as Replica after planned handoff: %v", err)
	}
	if rejoined.replication.publisher.Snapshot().Role != replication.RoleReplica {
		t.Fatal("former Primary reopened with an unexpected role")
	}
	promotedMetadata, err := boltstore.OpenReadOnly(replicaConfig.MetadataPath())
	if err != nil {
		t.Fatal(err)
	}
	promotedKey, err := promotedMetadata.GetGatewayKey(context.Background(), bootstrap.KeyID)
	if err != nil || promotedKey.Enabled {
		t.Fatalf("revoked Gateway Key revived after promotion: key=%#v err=%v", promotedKey, err)
	}
	if err := promotedMetadata.Close(); err != nil {
		t.Fatal(err)
	}
	// Exercise the real server lifecycle after promotion. A clean Primary
	// shutdown must confirm its final audit while the Replica transport still
	// runs, leaving a prefix eligible for an offline seed approval.
	rejoined.config.Server.GatewayListen = unusedLoopbackAddress(t)
	rejoined.config.Server.AdminListen = unusedLoopbackAddress(t)
	replicaConfig.Server.GatewayListen = unusedLoopbackAddress(t)
	replicaConfig.Server.AdminListen = unusedLoopbackAddress(t)
	promotedRuntime, err := OpenWithOptions(context.Background(), replicaConfig, logger, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rejoinedContext, stopRejoined := context.WithCancel(context.Background())
	rejoinedError := make(chan error, 1)
	go func() { rejoinedError <- rejoined.RunWithReady(rejoinedContext, nil) }()
	promotedContext, stopPromoted := context.WithCancel(context.Background())
	promotedError := make(chan error, 1)
	go func() { promotedError <- promotedRuntime.RunWithReady(promotedContext, nil) }()
	startupDeadline = time.Now().Add(8 * time.Second)
	for !promotedRuntime.replication.startupReady.Load() {
		if time.Now().After(startupDeadline) {
			t.Fatal("promoted Primary did not become ready after former Primary rejoined")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A runtime-owned worker may append an ordered frame when cancellation
	// settles in-flight work. It must finish before system.shutdown is written
	// and the final prefix is confirmed, rather than writing after transport
	// cancellation in Close.
	backgroundAudit := make(chan error, 1)
	promotedRuntime.backgroundWait.Add(1)
	go func() {
		defer promotedRuntime.backgroundWait.Done()
		<-promotedRuntime.backgroundCtx.Done()
		backgroundAudit <- appendSystemAudit(promotedRuntime.audit, promotedRuntime.store, "system.shutdown.background.probe")
	}()
	stopPromoted()
	if err := <-promotedError; err != nil {
		t.Fatalf("promoted Primary graceful shutdown: %v", err)
	}
	if err := <-backgroundAudit; err != nil {
		t.Fatalf("background shutdown audit: %v", err)
	}
	var backgroundSequence, shutdownSequence uint64
	if _, err := promotedRuntime.audit.Replay(func(record audit.Record) error {
		switch record.Event.Action {
		case "system.shutdown.background.probe":
			backgroundSequence = record.Sequence
		case "system.shutdown":
			shutdownSequence = record.Sequence
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if backgroundSequence == 0 || shutdownSequence <= backgroundSequence {
		t.Fatalf("background audit must precede final shutdown audit: background=%d shutdown=%d", backgroundSequence, shutdownSequence)
	}
	if err := promotedRuntime.Close(); err != nil {
		t.Fatal(err)
	}
	stopped, err := ClusterStatus(context.Background(), replicaConfig)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.DurableIndex != stopped.ConfirmedIndex || stopped.AppliedIndex != stopped.ConfirmedIndex ||
		stopped.Projection.Index != stopped.AppliedIndex {
		t.Fatalf("cleanly stopped Primary has an unconfirmed or unprojected tail: %#v", stopped)
	}
	stopRejoined()
	if err := <-rejoinedError; err != nil {
		t.Fatalf("former Primary Replica shutdown: %v", err)
	}
	if err := rejoined.Close(); err != nil {
		t.Fatal(err)
	}
}

// A Replica that returns further behind than one session queue holds must
// still catch up. The Primary used to push the whole gap into the session's
// bounded queue before its writer ran, so the record past the queue capacity
// failed, the session closed, and every retry stopped at the same index.
// Writes keep arriving during the catch-up so the frames committed meanwhile
// have to be ordered after the gap rather than ahead of it.
func TestReplicaFurtherBehindThanTheSessionQueueCatchesUp(t *testing.T) {
	pair := openReplicationPair(t)
	primary, replica := pair.primary, pair.replica
	primaryContext, primaryCancel := context.WithCancel(context.Background())
	defer primaryCancel()
	primaryError := make(chan error, 1)
	go func() { primaryError <- primary.replication.serve(primaryContext, pair.listenerPrimary) }()
	replicaContext, replicaCancel := context.WithCancel(context.Background())
	replicaError := make(chan error, 1)
	go func() { replicaError <- replica.replication.serve(replicaContext, pair.listenerReplica) }()
	deadline := time.Now().Add(8 * time.Second)
	for !primary.replication.startupReady.Load() {
		if time.Now().After(deadline) {
			t.Fatal("Primary did not complete startup peer adjudication")
		}
		time.Sleep(10 * time.Millisecond)
	}
	replicaCancel()
	if err := <-replicaError; err != nil {
		t.Fatalf("Replica replication serve shutdown: %v", err)
	}
	if err := replica.Close(); err != nil {
		t.Fatal(err)
	}
	appendAudit := func(name string) {
		t.Helper()
		if _, err := primary.audit.Append(context.Background(), audit.Event{
			EventID: name, OccurredAt: time.Now().UTC(), ActorType: "system",
			Action: "replication.catch_up", Outcome: "success",
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Twice the default session queue capacity of 64 records.
	for i := range 128 {
		appendAudit(fmt.Sprintf("evt_gap_%03d", i))
	}
	replica, err := OpenWithOptions(context.Background(), pair.replicaConfig, pair.logger, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	behind := replica.replication.publisher.Snapshot().DurableIndex
	if head := primary.replication.publisher.Snapshot().DurableIndex; head < behind+128 {
		t.Fatalf("Primary head %d is not 128 frames past the Replica's %d", head, behind)
	}
	listener, err := net.Listen("tcp", pair.replicaConfig.Replication.Listen)
	if err != nil {
		t.Fatal(err)
	}
	replicaContext, replicaCancel = context.WithCancel(context.Background())
	defer replicaCancel()
	go func() { replicaError <- replica.replication.serve(replicaContext, listener) }()
	stopWriting := make(chan struct{})
	written := make(chan int, 1)
	go func() {
		count := 0
		defer func() { written <- count }()
		for {
			select {
			case <-stopWriting:
				return
			case <-time.After(2 * time.Millisecond):
			}
			if _, err := primary.audit.Append(context.Background(), audit.Event{
				EventID: fmt.Sprintf("evt_live_%04d", count), OccurredAt: time.Now().UTC(), ActorType: "system",
				Action: "replication.catch_up", Outcome: "success",
			}); err != nil {
				return
			}
			count++
		}
	}()
	time.Sleep(300 * time.Millisecond)
	close(stopWriting)
	if count := <-written; count == 0 {
		t.Fatal("no write landed while the Replica was catching up")
	}
	// Each replicated frame costs the Replica several fsyncs, so the bound is
	// on progress stopping rather than on the whole catch-up.
	progress, progressedAt := behind, time.Now()
	for {
		primaryState := primary.replication.publisher.Snapshot()
		replicaState := replica.replication.publisher.Snapshot()
		if replicaState.DurableIndex == primaryState.DurableIndex && replicaState.AppliedIndex == primaryState.DurableIndex &&
			replica.audit.Summary().Records == primary.audit.Summary().Records {
			break
		}
		if replicaState.DurableIndex > progress {
			progress, progressedAt = replicaState.DurableIndex, time.Now()
		}
		if time.Since(progressedAt) > 5*time.Second {
			t.Fatalf("Replica did not catch up: primary durable=%d replica durable=%d applied=%d (was %d) audit=%d/%d",
				primaryState.DurableIndex, replicaState.DurableIndex, replicaState.AppliedIndex, behind,
				primary.audit.Summary().Records, replica.audit.Summary().Records)
		}
		time.Sleep(10 * time.Millisecond)
	}
	replicaCancel()
	if err := <-replicaError; err != nil {
		t.Fatalf("Replica replication serve shutdown: %v", err)
	}
	primaryCancel()
	if err := <-primaryError; err != nil {
		t.Fatalf("Primary replication serve shutdown: %v", err)
	}
}

func unusedLoopbackAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func copyTestTree(t *testing.T, source, destination string) {
	t.Helper()
	if err := filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		copyTestRegularFile(t, path, target)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func copyTestRegularFile(t *testing.T, source, destination string) {
	t.Helper()
	payload, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeReplicationCertificate(t *testing.T, issuer *x509.Certificate, issuerKey *ecdsa.PrivateKey, isCA bool, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: isCA, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	if isCA {
		template.KeyUsage |= x509.KeyUsageCertSign
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	if issuer == nil {
		issuer, issuerKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key
}

func writeReplicationTLSFiles(t *testing.T, directory string, ca, certificate *x509.Certificate, key *ecdsa.PrivateKey) config.ReplicationTLS {
	t.Helper()
	caPath := filepath.Join(directory, "ca.pem")
	certPath := filepath.Join(directory, "tls.pem")
	keyPath := filepath.Join(directory, "tls-key.pem")
	writeReplicationPEM(t, caPath, "CERTIFICATE", ca.Raw)
	writeReplicationPEM(t, certPath, "CERTIFICATE", certificate.Raw)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writeReplicationPEM(t, keyPath, "PRIVATE KEY", keyDER)
	return config.ReplicationTLS{CAFile: caPath, CertFile: certPath, KeyFile: keyPath}
}

func writeReplicationPEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func serveReplicationMember(t *testing.T, member *Runtime, listener net.Listener) func() {
	t.Helper()
	if listener == nil {
		var err error
		listener, err = net.Listen("tcp", member.config.Replication.Listen)
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := member.replication.serve(ctx, listener); err != nil {
			t.Errorf("serve replication: %v", err)
		}
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func waitForReplicationCondition(t *testing.T, reason string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", reason)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Each member has its own authenticated stores and loopback mTLS listener.
// Stop only transports when testing partitions so the Primary remains live.
func TestThreeMemberWriteQuorumAndRestart(t *testing.T) {
	pair, third := openReplicationGroup(t, true)
	probe := func(member *Runtime, path string) int {
		response := httptest.NewRecorder()
		member.gatewayHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response.Code
	}
	primary := pair.primary
	stopPrimary := serveReplicationMember(t, primary, pair.listenerPrimary)
	stopFirst := serveReplicationMember(t, pair.replica, pair.listenerReplica)
	stopThird := serveReplicationMember(t, third, nil)
	waitForReplicationCondition(t, "initial quorum", func() bool { return probe(primary, "/health/writable") == 200 })
	if probe(pair.replica, "/health/writable") != 503 || probe(third, "/health/writable") != 503 {
		t.Fatal("Replica admitted as a writer")
	}
	stopThird()
	waitForReplicationCondition(t, "one remaining Replica", func() bool { return !primary.replication.manager.PeerConnections()["halro-2"] })
	write := func(name string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := primary.replication.replicateProviderObject(ctx, name, []byte("sealed test bytes")); err != nil {
			t.Fatal(err)
		}
	}
	write("quorum.content")
	stopPrimary()
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	reopen := func(cfg config.Config) *Runtime {
		t.Helper()
		member, err := OpenWithOptions(context.Background(), cfg, pair.logger, OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { member.Close() })
		return member
	}
	primary = reopen(pair.primaryConfig)
	stopPrimary = serveReplicationMember(t, primary, nil)
	waitForReplicationCondition(t, "established term restarts with one Replica", func() bool { return probe(primary, "/health/writable") == 200 })
	write("restarted.content")
	stopFirst()
	waitForReplicationCondition(t, "last Replica lost", func() bool { return probe(primary, "/health/writable") == 503 })
	if probe(primary, "/health/ready") != 503 || probe(primary, "/health/live") != 200 {
		t.Fatal("partitioned Primary health mismatch")
	}
	before := primary.replication.publisher.Snapshot().DurableIndex
	response := httptest.NewRecorder()
	primary.gatewayHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if response.Code != 503 || response.Header().Get("Retry-After") != "1" || !containsAll(response.Body.String(), "replication_unavailable") || primary.replication.publisher.Snapshot().DurableIndex != before {
		t.Fatalf("partition admission: %d %s", response.Code, response.Body)
	}
	thirdConfig := third.config
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
	returning := reopen(thirdConfig)
	stopReturning := serveReplicationMember(t, returning, nil)
	waitForReplicationCondition(t, "lagging peer replaces failed peer", func() bool {
		return probe(primary, "/health/writable") == 200 && returning.replication.publisher.Snapshot().AppliedIndex >= before
	})
	write("restored.content")
	for _, name := range []string{"quorum.content", "restarted.content", "restored.content"} {
		if b, err := os.ReadFile(filepath.Join(thirdConfig.Storage.DataDir, "provider-objects", name)); err != nil || string(b) != "sealed test bytes" {
			t.Fatalf("returning Replica lacks %s: %v", name, err)
		}
	}

	// Restore both Replicas before taking the old Primary fully offline.
	// This simulates external isolation inside the test environment.
	if err := pair.replica.Close(); err != nil {
		t.Fatal(err)
	}
	first := reopen(pair.replicaConfig)
	serveReplicationMember(t, first, nil)
	waitForReplicationCondition(t, "both Replicas applied the final write", func() bool {
		head := primary.replication.publisher.Snapshot().DurableIndex
		return first.replication.publisher.Snapshot().AppliedIndex == head && returning.replication.publisher.Snapshot().AppliedIndex == head
	})
	stopPrimary()
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	stopReturning()
	if err := returning.Close(); err != nil {
		t.Fatal(err)
	}
	candidate, err := ClusterStatus(context.Background(), thirdConfig)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	promoted, err := PromoteMember(ctx, thirdConfig, PromoteMemberOptions{
		ExpectedTerm: candidate.Term, ExpectedAppliedIndex: candidate.AppliedIndex,
		OldPrimaryNodeID: "halro-0", FencedBy: replication.FenceNodeIsolated,
		Username: "admin", Password: pair.adminPassword,
	})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.State.Term != candidate.Term+1 || len(promoted.Promises) != 1 || promoted.Promises[0].NodeID != "halro-1" {
		t.Fatal("missing surviving peer promise")
	}
	primary = reopen(thirdConfig)
	serveReplicationMember(t, primary, nil)
	waitForReplicationCondition(t, "fenced promotion with two survivors", func() bool { return probe(primary, "/health/writable") == 200 })
	write("promoted.content")
	if probe(first, "/health/writable") != 503 {
		t.Fatal("surviving Replica admitted writes after promotion")
	}
}

// Pause a connected member after the TLS handshake. No progress on
// this socket may be needed to complete a write through the other peer.
type pausedReplicaListener struct {
	net.Listener
	pause, blocked, release chan struct{}
}

func (l *pausedReplicaListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &pausedReplicaConn{c, l}, nil
}

type pausedReplicaConn struct {
	net.Conn
	listener *pausedReplicaListener
}

func (c *pausedReplicaConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		select {
		case <-c.listener.pause:
			select {
			case c.listener.blocked <- struct{}{}:
			default:
			}
			<-c.listener.release
		default:
		}
	}
	return n, err
}

func TestSlowReplicaDoesNotBlockQuorumAndCatchesUp(t *testing.T) {
	pair, third := openReplicationGroup(t, true)
	listener, err := net.Listen("tcp", third.config.Replication.Listen)
	if err != nil {
		t.Fatal(err)
	}
	gate := &pausedReplicaListener{listener, make(chan struct{}), make(chan struct{}, 1), make(chan struct{})}
	serveReplicationMember(t, third, gate)
	serveReplicationMember(t, pair.replica, pair.listenerReplica)
	serveReplicationMember(t, pair.primary, pair.listenerPrimary)
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	primary := pair.primary.replication
	waitForReplicationCondition(t, "both replicas caught up", func() bool {
		head := primary.publisher.Snapshot().DurableIndex
		return primary.startupReady.Load() && primary.manager.DataSessionCount() == 2 &&
			third.replication.publisher.Snapshot().AppliedIndex == head && pair.replica.replication.publisher.Snapshot().AppliedIndex == head
	})
	close(gate.pause)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	write := func(name string) {
		if err := primary.replicateProviderObject(ctx, name, []byte("sealed test payload")); err != nil {
			t.Fatal(err)
		}
	}
	write("first.content")
	select {
	case <-gate.blocked:
	case <-ctx.Done():
		t.Fatal("slow member did not receive data")
	}
	write("second.content")
	head := primary.publisher.Snapshot()
	if head.ConfirmedIndex != head.DurableIndex || pair.replica.replication.publisher.Snapshot().AppliedIndex != head.DurableIndex ||
		third.replication.publisher.Snapshot().AppliedIndex >= head.DurableIndex || primary.manager.DataSessionCount() != 2 {
		t.Fatal("healthy replica did not complete quorum independently")
	}
	release()
	waitForReplicationCondition(t, "slow member caught up", func() bool {
		return third.replication.publisher.Snapshot().AppliedIndex >= head.DurableIndex
	})
	for _, name := range []string{"first.content", "second.content"} {
		got, err := os.ReadFile(filepath.Join(third.config.Storage.DataDir, "provider-objects", name))
		if err != nil || string(got) != "sealed test payload" {
			t.Fatalf("catch-up %s: %q %v", name, got, err)
		}
	}
}
