package app

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akz142857/Halro/internal/adminauth"
	"github.com/akz142857/Halro/internal/alert"
	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/auth"
	"github.com/akz142857/Halro/internal/bearercred"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/buildinfo"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/failurecapture"
	gatewaycore "github.com/akz142857/Halro/internal/gateway"
	"github.com/akz142857/Halro/internal/gatewayapi"
	"github.com/akz142857/Halro/internal/governance"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/keylimit"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/modelcatalog"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/redaction"
	"github.com/akz142857/Halro/internal/replication"
	"github.com/akz142857/Halro/internal/routegate"
	"github.com/akz142857/Halro/internal/sourcelimit"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/tokenguard"
	"github.com/akz142857/Halro/internal/usage"
	"github.com/akz142857/Halro/internal/vault"
	"github.com/akz142857/Halro/internal/webui"
	"github.com/go-chi/chi/v5"
)

type Runtime struct {
	config     config.Config
	logger     *slog.Logger
	lock       *lock.Lock
	store      *boltstore.Store
	ledger     *ledger.Log
	state      *ledger.State
	status     *ledger.Status
	governance governanceRuntime
	vault      *vault.Vault
	// accountingState is the accounting state snapshot writer and the
	// reconciliation of the usage history against it.
	accountingState accountingStateRuntime
	// failureCapture holds the payloads of failed requests. Nil when the
	// operator has not switched it on, which is the default; every read path
	// treats nil as "the feature is off" rather than as an error.
	failureCapture *failurecapture.Store
	auth           *auth.Snapshot
	providers      *provider.Registry
	routes         *routegate.Gate
	providerEgress *providerEgressManager
	accounting     *budget.Manager
	gateway        *gatewayapi.Handler
	gatewayService *gatewaycore.Service
	sourceLimiter  *sourcelimit.Limiter
	tokenGuard     *tokenguard.Manager
	redactor       *redaction.Engine
	alerts         *alert.Dispatcher
	audit          *audit.Log
	// auditDeliveryFailures counts appends of a durable mutation's audit record
	// that did not land. It is the loud half of the signal the pending gauge
	// gives quietly.
	auditDeliveryFailures atomic.Uint64
	auditBatch            adminAuditBatcher
	gatewayHandlerOnce    sync.Once
	gatewayHandlerValue   http.Handler
	adminTopologyMu       sync.Mutex
	// activation records whether the live snapshots still reflect the store, so
	// a durable mutation that failed to activate refuses traffic instead of
	// being served from a snapshot known to be behind it.
	activation activationTracker
	// routeWithheld is what the live registry refused. It answers a question
	// the store cannot: a route is Enabled there whether or not it reached
	// routing.
	routeWithheld        routeWithholdingState
	capabilityResolution capabilityResolutionRuntime
	capabilityDetections capabilityDetectionRuntime
	adminProjectMu       sync.Mutex
	adminAlertMu         sync.Mutex
	adminSettingsMu      sync.Mutex
	adminIdentityMu      sync.Mutex
	metricsTokenHash     [32]byte
	metricsAuthorizer    *bearercred.Authorizer
	haStatus             haStatusRuntime
	haWriteResponses     [len(haWriteResponseOutcomes)]atomic.Uint64
	metricsScrapes       chan struct{}
	capabilityMetrics    *capabilityMetrics
	metricsAuthFailed    atomic.Uint64
	metricsBusy          atomic.Uint64
	metricsRenderErrs    atomic.Uint64
	startedAt            time.Time
	// now is the clock the admin rate limiter buckets requests into. Its window
	// is a wall-clock minute, so a test that sprays requests without pinning
	// this depends on whether the spray happens to straddle a minute boundary —
	// which is how the login-spray test failed roughly once in a hundred CI
	// runs while passing every time locally.
	now                 func() time.Time
	kmsRecoveryLastUsed time.Time
	adminSessions       *adminauth.Manager
	// adminLoginMu protects both rate accounting and the Replica TOTP replay
	// watermark transaction. allowAdminLogin releases it before credential
	// verification, so the two uses never nest; sharing also keeps Admin login
	// concurrency in one existing Runtime subsystem.
	adminLoginMu     sync.Mutex
	adminLogin       adminRateState
	adminSetupRateMu sync.Mutex
	adminSetupRate   adminRateState
	adminStepUp      credentialBudget
	// Kept in memory on purpose rather than on the session record: an elevation
	// that survived a restart would be one the operator never granted to the
	// process now holding it, and the durable session schema stays untouched.
	// Lock and map travel together in one field so this stays one entry in the
	// breadth this type is allowed, rather than two.
	adminElevation   adminElevationState
	setupMu          sync.Mutex
	setupToken       setupTokenState
	setupTokenNeeded bool
	backgroundCtx    context.Context
	backgroundCancel context.CancelFunc
	backgroundWait   sync.WaitGroup
	usage            *usage.Aggregate
	usageCollector   *usage.Collector
	usageExporter    *usage.Exporter
	periods          *budget.PeriodResolver
	closeOnce        sync.Once
	closeErr         error
	draining         atomic.Bool
	runtimeSettings  atomic.Pointer[domain.RuntimeSettings]
	uiSettings       atomic.Pointer[domain.InstanceUISettings]
	usageSettings    atomic.Pointer[domain.InstanceUsageSettings]
	instanceID       string
	anchorAuthorizer *bearercred.Authorizer
	anchorAuthFailed atomic.Uint64
	// Anchoring is fail-open on purpose: a witness that cannot be reached must
	// not stop the gateway. That makes it the one subsystem whose total
	// failure is indistinguishable from working, so these have to reach
	// /metrics or nobody finds out for months.
	anchorLastEmitUnix atomic.Int64
	anchorEmitFailures atomic.Uint64
	// reload owns everything SIGHUP may replace. It is one field rather than
	// five because the material, the sources it comes from, and the record of
	// what was applied are one subsystem, and Runtime is already wide.
	reload reloadRuntime
	// replication owns the authenticated member role, global ordering and peer
	// transport as one lifecycle. Nil is the unchanged Standalone contract.
	replication *replicationRuntime
}

type governanceRuntime struct {
	log     *governance.Log
	manager *governance.Manager
	rate    keylimit.Limiter
}

type capabilityResolutionRuntime struct {
	mu                sync.Mutex
	invocationTargets map[string]invocationTargetCatalogCache
	catalog           *modelcatalog.Manager
}

type OpenOptions struct {
	AllowGeneratedSetupToken bool
}

func Open(ctx context.Context, cfg config.Config, logger *slog.Logger) (*Runtime, error) {
	return OpenWithOptions(ctx, cfg, logger, OpenOptions{AllowGeneratedSetupToken: true})
}

func OpenWithOptions(ctx context.Context, cfg config.Config, logger *slog.Logger, options OpenOptions) (*Runtime, error) {
	member := cfg.Replication != nil
	guard := replication.GuardStandaloneAccess
	if member {
		guard = replication.RequireMemberRuntime
	}
	if err := guard(cfg.Storage.DataDir, member, "open runtime"); err != nil {
		return nil, err
	}
	dataLock, err := acquireConfiguredLock(cfg)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Runtime, error) {
		dataLock.Close()
		return nil, err
	}
	// Close the inspection-to-lock race. The first check avoids touching a
	// known member directory; this second check makes the decision stable while
	// the process owns the data directory.
	if err := guard(cfg.Storage.DataDir, member, "open runtime"); err != nil {
		return fail(err)
	}
	kmsAudit := &kmsAuditRecorder{}
	var masterKey []byte
	if member {
		masterKey, err = unlockMemberMasterKey(withKMSAuditRecorder(ctx, kmsAudit), cfg)
	} else {
		masterKey, err = unlockMasterKey(withKMSAuditRecorder(ctx, kmsAudit), cfg)
	}
	if err != nil {
		return fail(err)
	}
	defer clear(masterKey)
	var memberState replication.MemberState
	var clusterKey [sha256.Size]byte
	if member {
		memberState, clusterKey, err = readMemberState(cfg, masterKey)
		if err != nil {
			return fail(fmt.Errorf("open authenticated member state: %w", err))
		}
		defer clear(clusterKey[:])
		if memberState.Role == replication.RoleAwaitingDecision {
			return fail(errors.New("member is awaiting an explicit startup role decision"))
		}
	}
	adminSessionKey, err := vault.DeriveAdminSessionKey(masterKey)
	if err != nil {
		clear(masterKey)
		return fail(err)
	}
	defer clear(adminSessionKey)
	var metricsTokenHash [32]byte
	var metricsAuthorizer *bearercred.Authorizer
	if cfg.Metrics.Enabled && cfg.Metrics.RequireAuth {
		if cfg.Metrics.CredentialFile != "" {
			metricsAuthorizer, err = bearercred.NewAuthorizer(cfg.Metrics.CredentialFile)
			if err != nil {
				return fail(fmt.Errorf("load metrics credentials: %w", err))
			}
		} else {
			metricsToken, err := vault.DeriveMetricsBearerToken(masterKey)
			if err != nil {
				clear(masterKey)
				return fail(err)
			}
			metricsTokenHash = sha256.Sum256(metricsToken)
			clear(metricsToken)
		}
	}
	var anchorAuthorizer *bearercred.Authorizer
	var haStatusAuthorizer *bearercred.Authorizer
	if cfg.Metrics.HAStatus.Enabled {
		haStatusAuthorizer, err = bearercred.NewAuthorizer(cfg.Metrics.HAStatus.CredentialFile)
		if err != nil {
			return fail(fmt.Errorf("load HA status credentials: %w", err))
		}
	}
	if cfg.Audit.Anchor.Enabled && cfg.Audit.Anchor.Sink == config.AuditAnchorSinkDeadManPull {
		// Config validation already requires a credential file here — unlike
		// metrics, there is no zero-config derived-token fallback, since the
		// anchor endpoint is off by default and turning it on is already a
		// deliberate step.
		anchorAuthorizer, err = bearercred.NewAuthorizer(cfg.Audit.Anchor.CredentialFile)
		if err != nil {
			return fail(fmt.Errorf("load audit anchor credentials: %w", err))
		}
	}
	secretVault, err := vault.New(masterKey)
	if err != nil {
		return fail(err)
	}
	if memberState.Role == replication.RoleReplica {
		runtime, replicaErr := openReplicaApplication(
			ctx, cfg, logger, dataLock, secretVault, masterKey, adminSessionKey,
			metricsTokenHash, metricsAuthorizer, memberState, clusterKey,
		)
		if replicaErr != nil {
			secretVault.Close()
			return fail(fmt.Errorf("open Replica runtime: %w", replicaErr))
		}
		runtime.haStatus = haStatusRuntime{authorizer: haStatusAuthorizer, requests: make(chan struct{}, 2)}
		return runtime, nil
	}
	var metadata *boltstore.Store
	if member {
		metadata, err = boltstore.OpenPrimary(cfg.MetadataPath())
	} else if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		metadata, err = openLocalWriter(ctx, cfg, masterKey)
	} else {
		metadata, err = boltstore.OpenWithJournalRecovery(cfg.MetadataPath(), func(store *boltstore.Store) ([]byte, error) {
			if err := verifyVaultKeyCheck(store, secretVault); err != nil {
				return nil, err
			}
			return loadMetadataJournalHMACKey(store, secretVault, masterKey)
		})
	}
	if err != nil {
		secretVault.Close()
		return fail(err)
	}
	// Before anything reads or writes authoritative metadata: the journal is
	// where those writes are recorded, and bringing the projection level with
	// it is what turns a crash between a frame's fsync and its transaction's
	// commit back into a consistent database. A divergence it cannot close
	// stops the start rather than being papered over.
	var journalState boltstore.JournalState
	if !member {
		journalState, err = attachMetadataJournal(metadata, secretVault, masterKey, "start")
		if err != nil {
			metadata.Close()
			secretVault.Close()
			return fail(err)
		}
		if journalState.Replayed > 0 {
			logger.Warn("metadata journal replayed transactions the projection had not applied",
				"replayed", journalState.Replayed, "sequence", journalState.Sequence)
		}
		if journalState.StartedEpoch {
			logger.Info("metadata journal epoch published", "epoch", journalState.Epoch)
		}
	}
	adminCount, err := metadata.AdminUserCount(ctx)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("inspect admin setup state: %w", err))
	}
	setupTokenNeeded := adminCount == 0 && setupRequiresToken(cfg)
	var setupToken setupTokenState
	if setupTokenNeeded {
		var token []byte
		var source setupTokenSource
		var expiresAt time.Time
		if cfg.Admin.SetupTokenFile != "" {
			token, expiresAt, err = readSetupTokenFile(cfg.Admin.SetupTokenFile)
			source = setupTokenSourceFile
			if err != nil {
				metadata.Close()
				secretVault.Close()
				return fail(fmt.Errorf("load admin setup token from configured file: %w", err))
			}
		} else if options.AllowGeneratedSetupToken {
			token, err = generateSetupToken()
			source = setupTokenSourceGenerated
			expiresAt = time.Now().Add(cfg.Admin.SetupTokenTTL.Value())
			if err != nil {
				metadata.Close()
				secretVault.Close()
				return fail(err)
			}
		} else {
			metadata.Close()
			secretVault.Close()
			return fail(errors.New("admin setup requires admin.setup_token_file or an offline administrator bootstrap"))
		}
		if source == setupTokenSourceFile && expiresAt.After(time.Now().Add(cfg.Admin.SetupTokenTTL.Value())) {
			clear(token)
			metadata.Close()
			secretVault.Close()
			return fail(errors.New("load admin setup token from configured file: expiry exceeds admin.setup_token_ttl"))
		}
		setupToken = newSetupTokenState(source, token, expiresAt)
		logger.Info("admin setup token configured", "setup_token_source", source.String())
	}
	setupTokenOwned := true
	defer func() {
		if setupTokenOwned {
			setupToken.clear()
		}
	}()
	adminSessions, err := adminauth.NewManager(
		metadata,
		adminSessionKey,
		cfg.Admin.SessionTTL.Value(),
		cfg.Admin.IdleTimeout.Value(),
	)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	cleanupAdminSessions := true
	defer func() {
		if cleanupAdminSessions {
			adminSessions.Close()
		}
	}()
	if err := verifyVaultKeyCheck(metadata, secretVault); err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	auditKey, err := loadAuditHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	defer clear(auditKey)
	ledgerKey, err := loadLedgerHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	defer clear(ledgerKey)
	governanceKey, err := vault.DeriveGovernanceHMACKey(ledgerKey)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	defer clear(governanceKey)
	metadataJournalKey, err := loadMetadataJournalHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	defer clear(metadataJournalKey)
	var memberReplication *replicationRuntime
	memberReplicationOwned := false
	defer func() {
		if memberReplicationOwned {
			_ = memberReplication.close()
		}
	}()
	if member {
		memberReplication, err = openPrimaryReplication(
			cfg, logger, memberState, clusterKey, ledgerKey, auditKey, governanceKey, metadataJournalKey,
		)
		if err != nil {
			metadata.Close()
			secretVault.Close()
			return fail(fmt.Errorf("open Primary replication runtime: %w", err))
		}
		memberReplicationOwned = true
		journalState, err = metadata.AttachMetadataJournal(metadataJournalKey, "Primary start")
		if err == nil {
			err = memberReplication.installMetadataHook(metadata)
		}
		if err != nil {
			metadata.Close()
			secretVault.Close()
			return fail(fmt.Errorf("attach Primary metadata journal: %w", err))
		}
	}
	// The gate only guarantees "at least" a reader version, not an exact one:
	// the accounting-timezone work (schema v16) shipped frame epoch 3 without
	// ever moving this gate off epoch 2 (docs/review/260805/progress.md
	// P2-16), which is exactly the bug a strict equality check produces. Migration 17
	// jumped straight to epoch 4 to retroactively cover that gap; requiring
	// only a floor here means the next epoch bump does not need to repeat it.
	compatibilityGate, err := metadata.LedgerCompatibilityGate()
	if err != nil || compatibilityGate.FeatureEpoch < 4 ||
		compatibilityGate.MinimumReaderVersion != fmt.Sprintf("v%d", compatibilityGate.FeatureEpoch) {
		metadata.Close()
		secretVault.Close()
		if err == nil {
			err = fmt.Errorf("unsupported Ledger compatibility gate: %#v", compatibilityGate)
		}
		return fail(err)
	}
	accountingStatus := ledger.NewStatus()
	ledgerOptions := ledger.Options{
		QueueCapacity: cfg.Usage.WALQueueCapacity,
		MaxBatch:      cfg.Usage.WALMaxBatch,
		FlushInterval: cfg.Usage.WALFlushInterval.Value(),
		ChainKey:      ledgerKey,
	}
	if memberReplication != nil {
		memberReplication.ledgerHooks(&ledgerOptions)
		ledgerOptions.IdleFlushInterval = config.Default().Usage.WALFlushInterval.Value()
	}
	if cfg.Usage.Durability == "strict" {
		ledgerOptions.MaxBatch = 1
		ledgerOptions.FlushInterval = 0
	}
	ledgerLog, err := ledger.OpenWithOptions(cfg.LedgerPath(), accountingStatus, ledgerOptions)
	if err != nil {
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	ledgerStateKey, err := vault.DeriveLedgerStateMACKey(ledgerKey)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	archiveStore, err := openArchive(cfg, ledgerKey, logger)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	closeArchive := true
	defer func() {
		if closeArchive {
			archiveStore.Close()
		}
	}()
	openedState, err := openLedgerState(ledgerLog, cfg.LedgerStatePath(), ledgerStateKey, archiveStore, logger)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("replay ledger: %w", err))
	}
	ledgerState, ledgerHead := openedState.state, openedState.head
	logger.Info("accounting state opened", "from_snapshot", openedState.fromSnapshot, "head_sequence", ledgerHead.Sequence)
	governanceState := governance.NewState()
	var governanceLog *governance.Log
	var governanceOpenErr error
	if memberReplication != nil {
		governanceLog, governanceOpenErr = governance.OpenWithOptions(cfg.GovernancePath(), governanceKey, memberReplication.governanceOptions())
	} else {
		governanceLog, governanceOpenErr = governance.Open(cfg.GovernancePath(), governanceKey)
	}
	var governanceManager *governance.Manager
	if governanceOpenErr != nil {
		if memberReplication != nil {
			ledgerLog.Close()
			metadata.Close()
			secretVault.Close()
			return fail(fmt.Errorf("open Primary governance journal: %w", governanceOpenErr))
		}
		logger.Error("Governance Journal unavailable; ordinary inference remains available", "error", governanceOpenErr)
		governanceManager = governance.NewUnavailable(governanceOpenErr)
		governanceLog = nil
	} else {
		governanceState, governanceOpenErr = restoreGovernanceState(metadata, governanceLog, governanceKey, archiveStore)
		replayErr := governanceOpenErr
		if replayErr != nil {
			logger.Error("Governance Journal replay failed; ordinary inference remains available", "error", replayErr)
			governanceLog.Close()
			governanceLog = nil
			governanceManager = governance.NewUnavailable(replayErr)
		} else {
			governanceManager = governance.NewManager(governanceLog, governanceState, ledgerState, metadata, metadata)
		}
	}
	if err := reconcileLedgerChainCheckpoint(metadata, ledgerLog); err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	usageHistory, usageAggregate, err := openUsageHistory(cfg, ledgerKey, ledgerHead, logger)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	closeUsageHistory := true
	defer func() {
		if closeUsageHistory {
			usageHistory.Close()
		}
	}()
	usageExporter, err := usage.NewExporterWithOptions(cfg.UsagePath(), usage.Options{Format: cfg.Usage.ExportFormat})
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("create usage exporter: %w", err))
	}
	authSnapshot := auth.NewSnapshot()
	if err := authSnapshot.Refresh(ctx, metadata); err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("load auth snapshot: %w", err))
	}
	// config.yaml seeds the accounting timezone the first time and has no say
	// afterwards: the stored setting is versioned and audited, and a later edit
	// of the file must not move a boundary out from under a deliberate change.
	accountingSettings, err := metadata.SeedInstanceAccountingSettings(cfg.Usage.Timezone, time.Now())
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("load accounting settings: %w", err))
	}
	periods, err := budget.NewPeriodResolver(accountingSettings)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("resolve accounting timezone: %w", err))
	}
	accounting, err := budget.NewWithOptions(ledgerLog, ledgerState, periods, budget.Options{MaxHotStateBytes: cfg.Ledger.MaxHotStateBytes})
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("create accounting manager: %w", err))
	}
	usageCollector, err := usage.NewCollector(usageAggregate, ledgerLog, cfg.Usage.AnalyticsQueueCapacity)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("create usage collector: %w", err))
	}
	accounting.AddObserver(usageCollector.Observe)
	if err := metadata.RecoverDeploymentPricePins(ctx, openedState.lease, openedState.checkedThrough); err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover deployment price pins: %w", err))
	}
	if err := accounting.RecoverPendingLeasesWithResources(ctx, func(event ledger.Event) (budget.ResourceLeaseRecovery, error) {
		resource, err := metadata.ProviderResource(ctx, event.ProjectID, event.ProviderResourceID)
		if errors.Is(err, boltstore.ErrNotFound) {
			return budget.ResourceLeaseOutcomeUnknown, nil
		}
		if err != nil {
			return budget.ResourceLeaseOutcomeUnknown, err
		}
		if resource.AttemptID == event.AttemptID && resource.UpstreamID != "" && resource.CreationStatus == "completed" {
			return budget.ResourceLeaseRetain, nil
		}
		if resource.CreationStatus == "reserved" {
			return budget.ResourceLeaseNotDispatched, nil
		}
		return budget.ResourceLeaseOutcomeUnknown, nil
	}); err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover pending accounting leases: %w", err))
	}
	catalogManager, catalogErr := modelcatalog.NewManager(modelcatalog.ManagerOptions{
		Enabled: cfg.ModelCatalog.Enabled, PinnedRevision: cfg.ModelCatalog.PinnedRevision,
		RefreshInterval: cfg.ModelCatalog.RefreshInterval.Value(), DataDir: cfg.Storage.DataDir,
		TrustRoots:          modelcatalog.ProductionTrustRoots(),
		ConnectTimeout:      cfg.Gateway.AttemptConnectTimeout.Value(),
		ResponseTimeout:     probeTimeout(cfg),
		MaxDownloadBytes:    cfg.ModelCatalog.MaxDownloadBytes,
		MaxDecodedBytes:     cfg.ModelCatalog.MaxDecodedBytes,
		MaxCompressionRatio: cfg.ModelCatalog.MaxCompressionRatio,
		MaxEntries:          cfg.ModelCatalog.MaxEntries, Now: time.Now,
	})
	if catalogErr != nil {
		logger.Error("initialize signed model catalog", "error", catalogErr)
	}
	effectiveCatalog := modelcatalog.Builtin()
	if catalogManager != nil {
		effectiveCatalog = catalogManager.Current()
	}
	catalogUnavailable := catalogManager == nil || catalogManager.Status().State != modelcatalog.CatalogStateCurrent
	providerEgressRegistry, err := newProviderEgressRegistry(ctx, metadata, secretVault)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	cleanupProviderEgress := true
	defer func() {
		if cleanupProviderEgress {
			providerEgressRegistry.Close()
		}
	}()
	providerRegistry, loaded, err := loadProviderRegistryWithCatalogAndEgress(ctx, cfg, metadata, secretVault, effectiveCatalog, catalogUnavailable, providerEgressRegistry)
	if err != nil {
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	// Starting with a route withheld is a state an operator has to be told
	// about: the process is up and every other route works, so nothing else
	// would say that this one is gone.
	logCapabilityWithholdings(logger, loaded)
	tokenGuard, err := loadTokenGuard(ctx, metadata, logger)
	if err != nil {
		providerRegistry.Close()
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	redactor, err := loadRedaction(ctx, metadata)
	if err != nil {
		providerRegistry.Close()
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	alertDispatcher, err := loadAlertDispatcher(ctx, cfg, metadata, secretVault)
	if err != nil {
		providerRegistry.Close()
		ledgerLog.Close()
		metadata.Close()
		secretVault.Close()
		return fail(err)
	}
	// The failure capture store, when the operator has asked for one. It is
	// opened before the gateway because the gateway holds it: an install with
	// capture off gets a nil here and a gateway that never touches it.
	// Opened whenever the directory exists, not only when capture is enabled.
	// Switching the feature off is the security-conscious action, and it used
	// to stop the retention sweep — so an operator who turned it off after an
	// incident stopped *deleting* the prompts they had collected rather than
	// stopping their collection, and nothing would ever have removed them.
	// What `enabled` decides is whether the gateway writes; expiring what is
	// already on disk is not optional.
	captureStore, err := openFailureCapture(cfg, secretVault)
	if err != nil {
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(err)
	}
	// One gate, two faces: candidate resolution asks it to filter, and the
	// gateway asks it to admit. It is built before either so both hold the same
	// one, and it deliberately outlives a registry reload — a reload changes
	// which targets exist, not what is known about the upstreams behind them.
	routeGate := routegate.New(routegate.Config{
		AvailabilityThreshold: cfg.Routing.AvailabilityFailures,
		AvailabilityWindow:    cfg.Routing.SuspendFor.Value(),
		MaxAvailabilityWindow: cfg.Routing.MaxSuspendFor.Value(),
		HalfOpenMaxRequests:   cfg.Routing.ProbeRequests,
	})
	// The long refusals outlive the process. A write failure here is logged and
	// dropped rather than failing anything: the gate's own state is already
	// correct, and what is lost is one suspension's survival across a restart.
	routeGate.UsePersistence(metadata, func(err error) {
		logger.Error("a route suspension could not be made durable", "error", err)
	})
	if stored, err := metadata.ListRouteSuspensions(ctx); err != nil {
		// Derived, node-local state: an unreadable bucket costs one relearned
		// refusal per target, which is not worth refusing to start over.
		logger.Error("stored route suspensions could not be read", "error", err)
	} else {
		routeGate.Restore(stored)
	}
	providerRegistry.SetEligibility(routeGate)
	var resourceObjectReplicator func(context.Context, string, []byte) error
	if memberReplication != nil {
		resourceObjectReplicator = memberReplication.replicateProviderObject
	}
	gatewayService, err := gatewaycore.NewServiceWithOptions(
		authSnapshot,
		providerRegistry,
		accounting,
		gatewaycore.ServiceOptions{
			MaxAttempts:                   cfg.Gateway.MaxTotalAttempts,
			MaxAttemptsPerTarget:          cfg.Retry.MaxAttemptsPerTarget,
			RetryBaseDelay:                cfg.Retry.BaseDelay.Value(),
			RetryMaxDelay:                 cfg.Retry.MaxDelay.Value(),
			RetryJitter:                   cfg.Retry.Jitter,
			RouteGate:                     routeGate,
			TokenGuard:                    tokenGuard,
			Redactor:                      redactor,
			Resources:                     metadata,
			ResourceObjectDir:             filepath.Join(cfg.Storage.DataDir, "provider-objects"),
			ResourceObjectSealer:          secretVault,
			ResourceObjectReplicator:      resourceObjectReplicator,
			DeferredExecutionTimeout:      cfg.Gateway.RouteTotalTimeout.Value(),
			DeferredResponseWorkers:       cfg.Gateway.DeferredResponseWorkers,
			Pricing:                       metadata,
			PricingClockRollbackTolerance: cfg.Gateway.PricingClockRollbackTolerance.Value(),
			PricingClockForwardTolerance:  cfg.Gateway.PricingClockForwardTolerance.Value(),
			PricingUnknownPolicy:          cfg.Gateway.PricingUnknownPolicy,
			FailureCapture:                captureFor(cfg.Gateway.FailureCapture.Enabled, captureStore),
			Logger:                        logger,
		},
	)
	if err != nil {
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("create gateway service: %w", err))
	}
	trustedProxies, err := parsePrefixes(cfg.Security.TrustedProxyCIDRs)
	if err != nil {
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(err)
	}
	sourceLimiter := sourcelimit.New(
		cfg.Gateway.SourceRateLimit.SourceRequestsPerMinute(),
		cfg.Gateway.SourceRateLimit.MaxTrackedSources,
	)
	gatewayHandler, err := gatewayapi.NewWithOptions(gatewayService, gatewayapi.Options{
		MaxRequestBytes:   cfg.Server.MaxRequestBytes,
		RouteTimeout:      cfg.Gateway.RouteTotalTimeout.Value(),
		StreamTimeout:     cfg.Gateway.StreamMaxDuration.Value(),
		WriteTimeout:      cfg.Gateway.DownstreamWriteTimeout.Value(),
		TrustProxyHeaders: cfg.Security.TrustProxyHeaders,
		TrustedProxyCIDRs: trustedProxies,
		SourceLimiter:     sourceLimiter,
		// The same snapshot the service authenticates against, so the guard
		// cannot turn away a request the service would have accepted.
		AuthorizeKey: func(plaintextKey string) (int64, error) {
			principal, err := authSnapshot.Authenticate(plaintextKey, time.Now())
			if err != nil {
				return 0, err
			}
			return principal.Project.MaxRequestBytes, nil
		},
	})
	if err != nil {
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("create gateway handler: %w", err))
	}
	var auditLog *audit.Log
	if memberReplication != nil {
		auditLog, err = audit.OpenWithOptions(cfg.AuditPath(), auditKey, memberReplication.auditOptions())
	} else {
		auditLog, err = audit.Open(cfg.AuditPath(), auditKey)
	}
	if err != nil {
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("open audit log: %w", err))
	}
	if err := reconcileAuditCheckpoint(metadata, auditLog.Summary()); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(err)
	}
	if err := drainKeySlotAuditIntent(ctx, metadata, auditLog); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover pending Key Slot audit: %w", err))
	}
	if err := drainMasterKeyRotationAuditIntent(ctx, metadata, auditLog); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover pending Master Key rotation audit: %w", err))
	}
	if err := appendKMSProviderAudit(ctx, auditLog, metadata, kmsAudit); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("append KMS provider audit: %w", err))
	}
	if err := appendSystemAudit(auditLog, metadata, "system.startup"); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(err)
	}
	kmsRecoveryLastUsed, err := lastKMSRecoveryUse(auditLog, cfg.Storage.MasterKey.RecoverySlot)
	if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("inspect Recovery Slot audit history: %w", err))
	}
	// A candidate is generated on every start; SeedInstanceID only accepts it
	// the first time and returns whatever is already stored on every call
	// after that. An anchor names the instance that emitted it (ADR 0015),
	// and generating that name here — rather than asking an operator to
	// coordinate one across a fleet in config — costs nothing on instances
	// that will never turn anchoring on.
	instanceIDCandidate, err := id.New("ins")
	if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(err)
	}
	instanceID, err := metadata.SeedInstanceID(instanceIDCandidate)
	if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("seed instance ID: %w", err))
	}
	runtime := &Runtime{
		config:              cfg,
		logger:              logger,
		lock:                dataLock,
		store:               metadata,
		ledger:              ledgerLog,
		state:               ledgerState,
		accountingState:     accountingStateRuntime{fromSnapshot: openedState.fromSnapshot, snapshots: ledgerStateSnapshots{key: ledgerStateKey}, archive: archiveStore},
		status:              accountingStatus,
		governance:          governanceRuntime{log: governanceLog, manager: governanceManager},
		vault:               secretVault,
		failureCapture:      captureStore,
		auth:                authSnapshot,
		providers:           providerRegistry,
		routes:              routeGate,
		providerEgress:      newProviderEgressManager(providerEgressRegistry),
		accounting:          accounting,
		gateway:             gatewayHandler,
		gatewayService:      gatewayService,
		sourceLimiter:       sourceLimiter,
		tokenGuard:          tokenGuard,
		redactor:            redactor,
		alerts:              alertDispatcher,
		audit:               auditLog,
		replication:         memberReplication,
		metricsTokenHash:    metricsTokenHash,
		metricsAuthorizer:   metricsAuthorizer,
		haStatus:            haStatusRuntime{authorizer: haStatusAuthorizer, requests: make(chan struct{}, 2)},
		metricsScrapes:      make(chan struct{}, cfg.Metrics.MaxConcurrentScrapes),
		capabilityMetrics:   newCapabilityMetrics(),
		instanceID:          instanceID,
		anchorAuthorizer:    anchorAuthorizer,
		startedAt:           time.Now(),
		kmsRecoveryLastUsed: kmsRecoveryLastUsed,
		adminSessions:       adminSessions,
		adminLogin:          adminRateState{windows: make(map[string]adminLoginWindow)},
		adminSetupRate:      adminRateState{windows: make(map[string]adminLoginWindow)},
		adminElevation:      adminElevationState{grants: make(map[[32]byte]adminElevationGrant)},
		setupToken:          setupToken,
		setupTokenNeeded:    setupTokenNeeded,
		usage:               usageAggregate,
		usageCollector:      usageCollector,
		usageExporter:       usageExporter,
		periods:             periods,
		now:                 time.Now,
		activation:          activationTracker{wake: make(chan struct{}, 1)},
		capabilityDetections: capabilityDetectionRuntime{
			cancels:   make(map[string]context.CancelFunc),
			global:    make(chan struct{}, cfg.Admin.ModelCapabilityDetection.GlobalConcurrency),
			providers: make(map[string]chan struct{}),
			rate:      adminRateState{windows: make(map[string]adminLoginWindow)},
		},
	}
	// The start-up load never passes through the activation path, so without
	// this the console would show every withheld route as Enabled until the
	// first topology mutation happened to republish them.
	runtime.publishRouteWithholdings(loaded)
	if memberReplication != nil {
		memberReplication.unconfirmedMetadata = runtime.noteUnconfirmedMetadataCommit
	}
	if catalogManager != nil {
		catalogManager.SetObserver(runtime.observeModelCatalogRefresh)
		catalogManager.SetActivationPreparer(runtime.prepareModelCatalogActivation)
		runtime.capabilityResolution.catalog = catalogManager
		runtime.capabilityMetrics.setSignedCatalogState(catalogManager.Status())
		runtime.auditModelCatalogConfiguration()
	}
	detectionRecoveryAt := time.Now().UTC()
	recoveredDetections, err := metadata.InterruptModelCapabilityDetections(ctx, detectionRecoveryAt)
	if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover model capability detections: %w", err))
	}
	if recoveredDetections > 0 {
		items, listErr := metadata.ListModelCapabilityDetections(ctx)
		if listErr != nil {
			auditLog.Close()
			alertDispatcher.Close()
			ledgerLog.Close()
			metadata.Close()
			providerRegistry.Close()
			secretVault.Close()
			return fail(fmt.Errorf("list recovered model capability detections: %w", listErr))
		}
		for _, detection := range items {
			if detection.Status != domain.DetectionInterrupted || detection.CompletedAt == nil || !detection.CompletedAt.Equal(detectionRecoveryAt) {
				continue
			}
			_ = runtime.appendAdminAuditWithMetadata("system", "halro", "model_capability_detection.failed", "model_capability_detection", detection.ID, "success", "", detectionAuditMetadata(detection))
		}
	}
	if err := runtime.drainAdminMFAAuditIntents(ctx); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover pending Admin MFA audit: %w", err))
	}
	if err := runtime.drainPricingAuditIntents(ctx); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover pending pricing audit: %w", err))
	}
	// An admin mutation is durable together with its audit record, so anything
	// still pending here is a crash between that commit and the append. It is
	// delivered before the instance serves, which is what makes "the mutation
	// happened but nothing recorded it" unreachable rather than merely rare.
	if err := runtime.drainAdminAuditIntents(ctx); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("recover pending admin audit: %w", err))
	}
	if err := runtime.auditProviderEgressRegistry(providerEgressRegistry); err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("audit Provider egress registry: %w", err))
	}
	// Emitted here rather than at the load itself: the audit log only exists
	// once the runtime is assembled, and a deployment that came up withheld is
	// exactly the state §4.4 wants a durable record of.
	runtime.auditCapabilityWithholdings(ctx, loaded)
	settings, err := metadata.RuntimeSettings()
	if errors.Is(err, boltstore.ErrNotFound) {
		settings = domain.RuntimeSettings{
			HealthProbeIntervalSeconds: int64(cfg.Gateway.HealthProbeInterval.Value() / time.Second),
			UpdatedAt:                  time.Now().UTC(),
		}
		settings, err = metadata.PutRuntimeSettings(settings, 0)
		if err != nil {
			auditLog.Close()
			alertDispatcher.Close()
			ledgerLog.Close()
			metadata.Close()
			providerRegistry.Close()
			secretVault.Close()
			return fail(fmt.Errorf("initialize runtime settings: %w", err))
		}
	} else if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("load runtime settings: %w", err))
	}
	runtime.runtimeSettings.Store(&settings)
	uiSettings, err := metadata.InstanceUISettings()
	if errors.Is(err, boltstore.ErrNotFound) {
		uiSettings = domain.InstanceUISettings{
			DefaultLocale: domain.LocaleZhCN,
			UpdatedAt:     time.Now().UTC(),
		}
		uiSettings, err = metadata.PutInstanceUISettings(uiSettings, 0)
	}
	if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("initialize UI settings: %w", err))
	}
	runtime.uiSettings.Store(&uiSettings)
	// config.yaml seeds the console window once and has no say afterwards.
	// Shortening it destroys the attempt history it trims, so the value that
	// decides it is versioned and audited rather than whatever the file happened
	// to say at the last restart.
	usageSettings, err := metadata.SeedInstanceUsageSettings(cfg.Usage.ConsoleWindowDays, time.Now())
	if err != nil {
		auditLog.Close()
		alertDispatcher.Close()
		ledgerLog.Close()
		metadata.Close()
		providerRegistry.Close()
		secretVault.Close()
		return fail(fmt.Errorf("initialize usage settings: %w", err))
	}
	runtime.usageSettings.Store(&usageSettings)
	cleanupAdminSessions = false
	closeUsageHistory = false
	closeArchive = false
	backgroundContext, backgroundCancel := context.WithCancel(context.Background())
	runtime.backgroundCtx = backgroundContext
	runtime.backgroundCancel = backgroundCancel
	runtime.alerts.SetObserver(runtime.auditAlertDelivery)
	runtime.alerts.Start()
	runtime.backgroundWait.Add(13)
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.usageCollector.Run(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runLedgerStateSnapshots(backgroundContext)
	}()
	// The index resumes from its own watermark. Replaying the suffix happens
	// here rather than on the start path, so a long gap — the first start
	// after an upgrade builds the whole index — does not hold back ready.
	go func() {
		defer runtime.backgroundWait.Done()
		if err := runtime.usageCollector.Build(backgroundContext); err != nil && backgroundContext.Err() == nil {
			runtime.logger.Warn("usage history catch-up failed; it is retried on the next maintenance tick", "error", err)
		}
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runAuditAnchorMaintenance(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		forwardTokenGuardAlerts(
			backgroundContext, runtime.tokenGuard.Events(), runtime.alerts,
			runtime.auditAlertSubmission,
		)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runUsageMaintenance(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runActiveDeploymentProbes(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runCapabilityDetectionMaintenance(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runProviderResourceMaintenance(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runProviderResourceBilling(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.gatewayService.RunDeferredResponses(backgroundContext)
	}()
	go func() {
		defer runtime.backgroundWait.Done()
		runtime.runActivationRecovery(backgroundContext, activationRetryInterval)
	}()
	// Read the manager here, on the goroutine that installed it, rather than
	// inside the worker. The field is written once during Open and never again
	// in production, but reading it from the worker leaves the only unguarded
	// access to Runtime state after Open returns — enough for the race detector
	// to fire against anything that reaches in afterwards.
	catalogWorker := runtime.capabilityResolution.catalog
	go func() {
		defer runtime.backgroundWait.Done()
		if catalogWorker != nil {
			catalogWorker.Run(backgroundContext)
		}
	}()
	cleanupProviderEgress = false
	setupTokenOwned = false
	memberReplicationOwned = false
	return runtime, nil
}

var (
	errGovernanceAnchorMismatch  = errors.New("governance journal does not match its authenticated terminal anchor")
	errGovernanceArchiveMismatch = errors.New("archive does not match its governance journal record")
)

// outcomeFlushThreshold is how many Outcomes a replay queues before writing
// them to the archive; tests lower it.
var outcomeFlushThreshold = 1024

func restoreGovernanceState(metadata *boltstore.Store, governanceLog *governance.Log, governanceKey []byte, archive governance.Archive) (*governance.State, error) {
	journalSummary := governanceLog.Summary()
	anchor, anchorErr := metadata.GovernanceJournalAnchor()
	hasAnchor := anchorErr == nil
	if anchorErr != nil && !errors.Is(anchorErr, boltstore.ErrNotFound) {
		return nil, fmt.Errorf("load governance journal anchor: %w", anchorErr)
	}
	if !hasAnchor && journalSummary.Records > 0 {
		return nil, errGovernanceAnchorMismatch
	}
	if hasAnchor {
		if !governance.VerifyJournalAnchorAuth(governanceKey, anchor.Sequence, anchor.Offset, anchor.Hash, anchor.Authentication) ||
			anchor.Sequence > journalSummary.Records || anchor.Offset > journalSummary.Bytes {
			return nil, errGovernanceAnchorMismatch
		}
	}

	// Nothing writes a Governance checkpoint any more: the state it held is
	// now in the archive. One left by an earlier build is discarded unread.
	if _, err := metadata.LoadGovernanceCheckpoint(); err == nil || !errors.Is(err, boltstore.ErrNotFound) {
		_ = metadata.ResetGovernanceCheckpoint()
	}

	// The archive already holds the Outcomes up to the position it records,
	// and says which journal record that was. A position past the journal, or
	// a record there with another hash, means the archive came from another
	// journal: it is emptied and filled again from this one.
	//
	// Without an archive — the backup's check of the journal — the state
	// keeps every Outcome, for as long as the check runs.
	var through uint64
	var throughHash [32]byte
	if archive != nil {
		var err error
		through, throughHash, err = archive.OutcomesThrough()
		if err != nil {
			return nil, fmt.Errorf("read the archive position: %w", err)
		}
		if through > journalSummary.Records {
			if err := archive.ResetOutcomes(); err != nil {
				return nil, err
			}
			through = 0
		}
	}
	replay := func(through uint64) (*governance.State, error) {
		state := governance.NewState()
		if archive != nil {
			state.SetArchive(archive, through)
		}
		anchorMatched := !hasAnchor
		_, err := governanceLog.Replay(func(record governance.Record) error {
			if hasAnchor && record.Sequence == anchor.Sequence {
				if record.Offset != anchor.Offset || record.Hash != anchor.Hash {
					return errGovernanceAnchorMismatch
				}
				anchorMatched = true
			}
			if through > 0 && record.Sequence == through && record.Hash != throughHash {
				return errGovernanceArchiveMismatch
			}
			if err := state.Apply(record); err != nil {
				return err
			}
			if archive != nil && state.QueueLen() >= outcomeFlushThreshold {
				return state.FlushOutcomes()
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !anchorMatched {
			return nil, errGovernanceAnchorMismatch
		}
		return state, state.FlushOutcomes()
	}
	state, err := replay(through)
	if archive != nil && errors.Is(err, errGovernanceArchiveMismatch) {
		if err := archive.ResetOutcomes(); err != nil {
			return nil, err
		}
		state, err = replay(0)
	}
	if err != nil {
		return nil, err
	}

	if journalSummary.Records > 0 {
		head, authentication := governanceLog.AuthenticatedHead()
		if err := metadata.PutGovernanceJournalAnchor(head.Records, head.Bytes, head.LastHash, authentication); err != nil {
			return nil, fmt.Errorf("advance governance journal anchor: %w", err)
		}
	}
	return state, nil
}

// openUsageHistory opens the usage history index and resumes the aggregate
// from it.
//
// The index is a derivative of the Ledger, so every doubt about it ends in a
// rebuild rather than a refusal to start: another format version or another
// key (OpenHistory replaces it), unreadable state, or a watermark past the
// Ledger head — an index that claims more of the WAL than the WAL holds
// describes a log that has since shrunk, and resuming from it would seek past
// the real data. Rows and the watermark they describe are written in one
// transaction, so an index that is merely behind is resumed, never doubled.
func openUsageHistory(
	cfg config.Config,
	ledgerKey []byte,
	head ledger.Watermark,
	logger *slog.Logger,
) (*usage.HistoryStore, *usage.Aggregate, error) {
	historyKey, err := vault.DeriveHistoryHMACKey(ledgerKey)
	if err != nil {
		return nil, nil, err
	}
	defer clear(historyKey)
	if err := os.MkdirAll(filepath.Dir(cfg.HistoryPath()), 0o700); err != nil {
		return nil, nil, fmt.Errorf("create usage history directory: %w", err)
	}
	store, rebuilt, err := usage.OpenHistory(cfg.HistoryPath(), historyKey)
	if err != nil {
		return nil, nil, err
	}
	if rebuilt {
		logger.Warn("usage history rebuilt from the ledger", "reason", "format version or key changed")
	}
	aggregate, err := usage.RestoreAggregate(store)
	reason := ""
	switch {
	case err != nil:
		reason = fmt.Sprintf("usage history state unreadable: %v", err)
	case aggregate.Watermark().After(head):
		reason = "usage history is ahead of the ledger head"
	}
	if reason == "" {
		return store, aggregate, nil
	}
	logger.Warn("usage history rebuilt from the ledger", "reason", reason)
	if err := store.Close(); err != nil {
		return nil, nil, fmt.Errorf("close usage history before replacing it: %w", err)
	}
	if store, err = usage.CreateHistory(cfg.HistoryPath(), historyKey); err != nil {
		return nil, nil, fmt.Errorf("replace usage history: %w", err)
	}
	return store, usage.NewAggregate(store), nil
}

func (r *Runtime) runUsageMaintenance(ctx context.Context) {
	checkpointTicker := time.NewTicker(r.config.Usage.CheckpointInterval.Value())
	parquetTicker := time.NewTicker(r.config.Usage.ParquetInterval.Value())
	defer checkpointTicker.Stop()
	defer parquetTicker.Stop()
	for {
		select {
		case <-checkpointTicker.C:
			r.reopenHistoryFiles(true)
			r.catchUpUsageHistory()
			r.advanceLedgerChainCheckpoint()
			r.saveTokenGuardCheckpoint()
			// Settles the stored record once a scheduled timezone change is
			// due. The resolver already reports the new zone from the effective
			// instant, so lateness here changes no boundary — only when the
			// audit event lands.
			if err := r.applyDueAccountingTimezoneChange(time.Now()); err != nil {
				r.logger.Warn("scheduled accounting timezone change not applied", "error", err)
			}
		case <-parquetTicker.C:
			r.exportUsageParquet()
			// After the export, so a partition is only ever removed once its
			// successor has been written.
			r.pruneUsageArchive()
			// Retention is swept on the same tick rather than on a timer of its
			// own: this store's promise is that captured caller material is
			// gone after the window, and a promise kept by a goroutine nobody
			// notices stopping is not one.
			r.purgeFailureCaptures()
			r.reconcileUsageHistory(time.Now())
			// Compaction rides the same tick and comes last, after both
			// derivatives have advanced: it is bounded by how far the export
			// and the history have got, and reading those before advancing
			// them would hold a generation uncompressed for an extra interval
			// for no reason. The roll itself is bounded by size alone and is
			// checked every few seconds beside the state snapshot.
			r.compactLedgerSegments()
			// Same tick, same shape: a size threshold on an append-only file
			// whose prefix is already held somewhere else. The journal's
			// prefix is held by bbolt, which is what makes the applied
			// sequence a safe cut under Standalone.
			r.trimMetadataJournal()
			r.reopenHistoryFiles(false)
		case <-ctx.Done():
			r.saveTokenGuardCheckpoint()
			r.exportUsageParquet()
			// A process whose uptime never reaches one export interval — a
			// crash loop, a restart per config change, a long interval — would
			// otherwise never sweep at all.
			r.purgeFailureCaptures()
			return
		}
	}
}

func (r *Runtime) saveTokenGuardCheckpoint() {
	payload, err := r.tokenGuard.MarshalCheckpoint()
	if err != nil {
		r.logger.Warn("Token Guard checkpoint encode failed", "error", err)
		return
	}
	if err := r.store.PutTokenGuardCheckpoint(payload); err != nil {
		r.logger.Warn("Token Guard checkpoint save failed", "error", err)
	}
}

// reopenHistoryFiles closes history.db and archive.db and opens them again,
// giving back what bbolt's freelist accumulates with every write; on the hourly
// tick this bounds it by an hour of writes instead of the uptime. A file busy
// with a read is left for the next tick. One that fails to reopen stays closed
// — its writes fail, and the collector and the snapshot retry them from the
// Ledger — and failedOnly, on the minute tick, tries it again.
func (r *Runtime) reopenHistoryFiles(failedOnly bool) {
	files := []struct {
		name   string
		failed *bool
		reopen func() (bool, error)
	}{
		{"usage history", &r.accountingState.reopenFailed.history, r.usage.History().Reopen},
		{"archive", &r.accountingState.reopenFailed.archive, r.accountingState.archive.Reopen},
	}
	for _, file := range files {
		if failedOnly && !*file.failed {
			continue
		}
		reopened, err := file.reopen()
		if err != nil {
			*file.failed = true
			r.logger.Error("bolt file reopen failed; it stays closed until a reopen succeeds", "file", file.name, "error", err)
			continue
		}
		if reopened && *file.failed {
			*file.failed = false
			r.logger.Info("bolt file reopened after a failed reopen", "file", file.name)
		}
	}
}

// catchUpUsageHistory closes any gap the collector opened by dropping live
// records under load, by replaying them from the Ledger into the index.
//
// While the opening build runs it does nothing: the build is that same
// catch-up, holding the collector's lock until it reaches the head, and it
// takes in whatever was dropped meanwhile. Waiting behind it ran out the
// timeout on every tick of a first start after an upgrade and logged a
// failure for a build that was going fine.
func (r *Runtime) catchUpUsageHistory() {
	if r.usageCollector.Building() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.usageCollector.CatchUp(ctx); err != nil {
		r.logger.Warn("usage history catch-up failed", "error", err)
	}
}

// advanceLedgerChainCheckpoint moves the trusted chain head forward while the
// process runs. Startup reconciliation alone left the checkpoint pinned to
// whatever the last restart saw, so an instance up for a month protected only
// the frames written before it started: everything since could be truncated
// back to that point and still reconcile cleanly on the next boot. Riding the
// checkpoint ticker bounds that window to one interval for a small bbolt
// write.
func (r *Runtime) advanceLedgerChainCheckpoint() {
	head, hash, ok := r.ledger.ChainHead()
	if !ok {
		return
	}
	checkpoint, err := r.store.LedgerChainCheckpoint()
	if err != nil {
		r.logger.Warn("ledger chain checkpoint load failed", "error", err)
		return
	}
	if checkpoint.Sequence > head.Sequence ||
		(checkpoint.Sequence == head.Sequence && checkpoint.Generation >= head.Generation) {
		return
	}
	if err := r.store.PutLedgerChainCheckpoint(boltstore.LedgerChainCheckpoint{
		Generation: head.Generation, Sequence: head.Sequence, Offset: head.Offset, Hash: hash,
	}); err != nil {
		r.logger.Warn("ledger chain checkpoint save failed", "error", err)
	}
}

func (r *Runtime) exportUsageParquet() {
	if err := r.usage.Flush(); err != nil {
		r.logger.Warn("usage parquet export skipped; history write failed", "error", err)
		return
	}
	if _, err := r.usageExporter.Export(r.usage.History()); err != nil {
		r.logger.Warn("usage parquet export failed", "error", err)
	}
}

// parsePrefixes refuses the whole list rather than skipping what it cannot
// parse. Configuration validation rejects a malformed CIDR before this runs, but
// silently dropping one here would mean the set of addresses Halro trusts as
// proxies differs from the set the operator wrote down — and the difference
// decides whose X-Forwarded-For is believed.
func parsePrefixes(raw []string) ([]netip.Prefix, error) {
	result := make([]netip.Prefix, 0, len(raw))
	for _, value := range raw {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy CIDR %q: %w", value, err)
		}
		result = append(result, prefix)
	}
	return result, nil
}

func verifyVaultKeyCheck(store *boltstore.Store, secretVault *vault.Vault) error {
	envelope, err := store.VaultKeyCheck()
	if err != nil {
		return fmt.Errorf("load vault key check: %w", err)
	}
	plaintext, err := secretVault.DecryptCredential(vaultKeyCheckID, vaultKeyCheckProvider, vaultKeyCheckAudience, envelope)
	if err != nil {
		return errors.New("master key does not authenticate the metadata store")
	}
	defer clear(plaintext)
	if string(plaintext) != vaultKeyCheckPlaintext {
		return errors.New("metadata vault key check is invalid")
	}
	return nil
}

func (r *Runtime) Run(ctx context.Context) error {
	return r.RunWithReady(ctx, nil)
}

// warnAboutReachableWorkbench says once, at startup, that the Admin listener is
// carrying data-plane traffic on an address other machines can reach. The
// workbench costs nothing on a loopback-only instance — that is the quickstart,
// and it is where the first-run guidance sends people — but on a listener bound
// to a routable address it means whatever network controls guard the Gateway
// listener (firewall, WAF, mTLS, IP allowlists) do not cover this path. It is
// still an authenticated administrator holding a valid Gateway Key on the other
// end; this is a lateral capability, not an open door, so it warns rather than
// refuses.
func (r *Runtime) warnAboutReachableWorkbench() {
	if !r.developerWorkbenchEnabled() {
		return
	}
	host, _, err := net.SplitHostPort(r.config.Server.AdminListen)
	if err != nil || config.ListenerHostIsLoopback(host) {
		return
	}
	r.logger.Warn(
		"developer workbench serves Gateway calls on a non-loopback Admin listener; "+
			"network controls applied only to the Gateway listener do not cover this path",
		"admin_listen", r.config.Server.AdminListen,
		"remedy", "set admin.developer_workbench to disabled",
	)
}

// RunWithReady binds every configured listener before calling ready. This
// keeps startup guidance and service-manager readiness signals from claiming
// success when one of the ports cannot actually be opened.
func (r *Runtime) RunWithReady(ctx context.Context, ready func() error) error {
	if r.replication == nil || r.replication.role != replication.RoleReplica {
		r.warnAboutReachableWorkbench()
		r.warnAboutMissingAnchorSink()
		// A Replica never seals; the Primary decides when a generation rolls.
		r.warnAboutUnsealedLedger(r.ledger.ActiveBytes())
	}
	// Certificates are loaded before any listener binds. A keypair that cannot
	// be read is a refusal to start, not a listener that comes up in the clear.
	if err := r.openTLSMaterial(); err != nil {
		return err
	}
	servers := []*http.Server{
		r.server("gateway", r.config.Server.GatewayListen, r.gatewayRouter()),
		r.server("admin", r.config.Server.AdminListen, r.adminRouter()),
	}
	if r.config.Metrics.Enabled {
		servers = append(servers, r.server("metrics", r.config.Server.MetricsListen, r.metricsRouter()))
	}
	shutdownServers := make([]shutdownHTTPServer, len(servers))
	for index, server := range servers {
		shutdownServers[index] = server
	}

	type boundServer struct {
		name     string
		server   *http.Server
		listener net.Listener
	}
	bound := make([]boundServer, 0, len(servers))
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			for _, item := range bound {
				_ = item.listener.Close()
			}
			return fmt.Errorf("bind listener %s: %w", server.Addr, err)
		}
		name := "gateway"
		if server.Addr == r.config.Server.AdminListen {
			name = "admin"
		} else if server.Addr == r.config.Server.MetricsListen {
			name = "metrics"
		}
		bound = append(bound, boundServer{name: name, server: server, listener: listener})
	}
	var replicationListener net.Listener
	if r.replication != nil {
		var err error
		replicationListener, err = net.Listen("tcp", r.config.Replication.Listen)
		if err != nil {
			for _, item := range bound {
				_ = item.listener.Close()
			}
			return fmt.Errorf("bind replication listener %s: %w", r.config.Replication.Listen, err)
		}
		r.installPlannedStepdownDrain(shutdownServers)
	}
	if ready != nil {
		if err := ready(); err != nil {
			for _, item := range bound {
				_ = item.listener.Close()
			}
			if replicationListener != nil {
				_ = replicationListener.Close()
			}
			return err
		}
	}

	errs := make(chan error, len(bound)+2)
	for _, item := range bound {
		item := item
		go func() {
			r.logger.Info("listener started", "address", item.server.Addr)
			var err error
			// ServeTLS with empty file names uses the server's own TLSConfig,
			// which is where the reloadable certificate source lives. It also
			// keeps net/http's HTTP/2 setup, which a hand-rolled tls.NewListener
			// would have to reproduce.
			if item.server.TLSConfig != nil {
				err = item.server.ServeTLS(item.listener, "", "")
			} else {
				err = item.server.Serve(item.listener)
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}
	var replicationDone chan struct{}
	var replicationCancel context.CancelFunc
	if replicationListener != nil {
		// A normal process cancellation starts HTTP drain, but replication
		// must outlive it long enough to confirm the shutdown audit below.
		// Every RunWithReady exit path explicitly cancels this child context.
		replicationCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		replicationCancel = cancel
		replicationDone = make(chan struct{})
		go func() {
			defer close(replicationDone)
			r.logger.Info("replication listener started", "address", r.config.Replication.Listen, "role", r.replication.role)
			if err := r.replication.serve(replicationCtx, replicationListener); err != nil {
				errs <- fmt.Errorf("replication listener: %w", err)
			}
		}()
	}
	var replicationFatal <-chan error
	if r.replication != nil {
		replicationFatal = r.replication.fatalErrors()
	}
	var maintenanceRequested <-chan error
	var stopMaintenanceWatch context.CancelFunc
	if r.replication != nil && r.replication.role == replication.RoleReplica {
		watchCtx, cancel := context.WithCancel(ctx)
		stopMaintenanceWatch = cancel
		requests := make(chan error, 1)
		maintenanceRequested = requests
		go func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-watchCtx.Done():
					return
				case <-ticker.C:
					requested, err := memberMaintenanceRequested(r.config)
					if err != nil {
						requests <- err
						return
					}
					if requested {
						requests <- ErrMaintenanceRequested
						return
					}
				}
			}
		}()
	}
	if stopMaintenanceWatch != nil {
		defer stopMaintenanceWatch()
	}

	select {
	case <-ctx.Done():
		// Continue to graceful shutdown.
	case err := <-errs:
		r.draining.Store(true)
		if replicationCancel != nil {
			replicationCancel()
		}
		if replicationListener != nil {
			_ = replicationListener.Close()
		}
		runErr := fmt.Errorf("listener failed: %w", err)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), r.config.Server.ShutdownTimeout.Value())
		defer cancel()
		shutdownErrors := r.shutdownHTTPServers(shutdownCtx, shutdownServers)
		if replicationDone != nil {
			<-replicationDone
		}
		return errors.Join(runErr, errors.Join(shutdownErrors...))
	case err := <-replicationFatal:
		r.draining.Store(true)
		if replicationCancel != nil {
			replicationCancel()
		}
		if replicationListener != nil {
			_ = replicationListener.Close()
		}
		runErr := fmt.Errorf("replication role invalidated: %w", err)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), r.config.Server.ShutdownTimeout.Value())
		defer cancel()
		shutdownErrors := r.shutdownHTTPServers(shutdownCtx, shutdownServers)
		if replicationDone != nil {
			<-replicationDone
		}
		return errors.Join(runErr, errors.Join(shutdownErrors...))
	case err := <-maintenanceRequested:
		r.draining.Store(true)
		if replicationCancel != nil {
			replicationCancel()
		}
		if replicationListener != nil {
			_ = replicationListener.Close()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), r.config.Server.ShutdownTimeout.Value())
		defer cancel()
		shutdownErrors := r.shutdownHTTPServers(shutdownCtx, shutdownServers)
		if replicationDone != nil {
			<-replicationDone
		}
		return errors.Join(err, errors.Join(shutdownErrors...))
	}

	r.draining.Store(true)
	// Startup logs a line per listener. Without its counterpart, a log that
	// simply stops reads the same whether the process drained or was killed.
	r.logger.Info("draining listeners", "drain_budget", r.config.Server.ShutdownTimeout.Value().String())
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.config.Server.ShutdownTimeout.Value())
	defer cancel()
	shutdownErrors := r.shutdownHTTPServers(shutdownCtx, shutdownServers)
	// HTTP drain stops new requests, but deferred settlements and alert-delivery
	// observers can still append ordered frames. Stop and join those producers
	// while replication is available, before choosing the final audit index.
	r.stopBackgroundWork(shutdownCtx)
	if err := shutdownCtx.Err(); err != nil && len(shutdownErrors) == 0 {
		// A slow background worker can exhaust the budget after HTTP drain has
		// succeeded. Do not report a clean stop when final confirmation is skipped.
		shutdownErrors = append(shutdownErrors, fmt.Errorf("finish background shutdown: %w", err))
	}
	// Keep the replication channel alive until the Primary's final audit and
	// metadata checkpoint are confirmed. Close runs after this channel stops;
	// appending there would leave a durable but unconfirmed tail on every clean
	// shutdown and make an otherwise caught-up snapshot ineligible for seeding.
	if shutdownCtx.Err() == nil && r.replication != nil && r.replication.role == replication.RolePrimary &&
		r.replication.publisher.Snapshot().Role == replication.RolePrimary {
		r.advanceLedgerChainCheckpoint()
		if err := appendSystemAudit(r.audit, r.store, "system.shutdown"); err != nil {
			shutdownErrors = append(shutdownErrors, err)
		} else {
			shutdownIndex := r.replication.publisher.Snapshot().DurableIndex
			if err := r.replication.coordinator.WaitConfirmed(shutdownCtx, shutdownIndex); err != nil {
				shutdownErrors = append(shutdownErrors, fmt.Errorf("confirm shutdown audit: %w", err))
			}
		}
	}
	if replicationCancel != nil {
		replicationCancel()
	}
	if replicationListener != nil {
		_ = replicationListener.Close()
	}
	if replicationDone != nil {
		<-replicationDone
	}
	return errors.Join(shutdownErrors...)
}

func (r *Runtime) installPlannedStepdownDrain(servers []shutdownHTTPServer) {
	if r.replication == nil || r.replication.role != replication.RolePrimary {
		return
	}
	r.replication.plannedStepdownDrain = func() error {
		// Readiness changes before listeners close so an external load balancer
		// stops routing new work during net/http's drain window. Shutdown then
		// waits for every handler already admitted through those listeners.
		r.draining.Store(true)
		r.replication.startupReady.Store(false)
		drainCtx, cancel := context.WithTimeout(context.Background(), r.config.Server.ShutdownTimeout.Value())
		defer cancel()
		return errors.Join(r.shutdownHTTPServers(drainCtx, servers)...)
	}
}

type shutdownHTTPServer interface {
	Shutdown(context.Context) error
	Close() error
}

func (r *Runtime) shutdownHTTPServers(ctx context.Context, servers []shutdownHTTPServer) []error {
	return gracefullyShutdownHTTPServers(ctx, servers, r.activeProviderAttemptCount, r.recordShutdownTruncatedAttempts)
}

func gracefullyShutdownHTTPServers(
	ctx context.Context,
	servers []shutdownHTTPServer,
	activeProviderAttempts func() uint64,
	recordTruncatedAttempts func(uint64) error,
) []error {
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Add(1)
		go func(idx int, srv shutdownHTTPServer) {
			defer wg.Done()
			errs[idx] = srv.Shutdown(ctx)
		}(i, server)
	}
	wg.Wait()
	var shutdownErrors []error
	for _, err := range errs {
		if err != nil {
			shutdownErrors = append(shutdownErrors, err)
		}
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return shutdownErrors
	}

	// The grace budget is exhausted. Persist the count before forcing the
	// sockets closed so Prometheus can observe the terminal event after the
	// next start instead of losing an in-memory counter with this process.
	if truncated := activeProviderAttempts(); truncated > 0 {
		if err := recordTruncatedAttempts(truncated); err != nil {
			shutdownErrors = append(shutdownErrors, fmt.Errorf("record shutdown-truncated Provider attempts: %w", err))
		}
	}
	for _, server := range servers {
		if err := server.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			shutdownErrors = append(shutdownErrors, err)
		}
	}
	return shutdownErrors
}

func (r *Runtime) activeProviderAttemptCount() uint64 {
	if r.gatewayService == nil {
		return 0
	}
	var total uint64
	for _, active := range r.gatewayService.ActiveProviderRequests() {
		if active > 0 {
			total += uint64(active)
		}
	}
	return total
}

func (r *Runtime) recordShutdownTruncatedAttempts(delta uint64) error {
	total, err := r.store.AddShutdownTruncatedAttempts(delta)
	if err != nil {
		return err
	}
	r.logger.Warn("graceful shutdown budget expired with active Provider attempts", "truncated_attempts", delta, "total", total)
	return nil
}

func (r *Runtime) stopBackgroundWork(ctx context.Context) {
	if r.alerts != nil {
		// Stop and join alert workers before backgroundCancel wakes retired
		// endpoint cleaners, and bound draining so a blackholed webhook cannot
		// consume the whole ShutdownTimeout before HA shutdown confirmation.
		alertBudget := r.config.Alerts.Timeout.Value()
		if alertBudget <= 0 {
			alertBudget = 5 * time.Second
		}
		if ctx != nil {
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					alertBudget = 0
				} else if half := remaining / 2; half < alertBudget {
					alertBudget = half
				}
			}
			alertCtx, cancel := context.WithTimeout(ctx, alertBudget)
			r.alerts.CloseContext(alertCtx)
			cancel()
		} else {
			r.alerts.Close()
		}
	}
	if r.backgroundCancel != nil {
		r.backgroundCancel()
	}
	r.backgroundWait.Wait()
}

func (r *Runtime) Close() error {
	r.closeOnce.Do(func() {
		// Listeners have already drained by the time Close runs — Serve does
		// that and logs it. This pair brackets the rest: the ledger, audit,
		// vault and data lock being closed in order, which is what decides
		// whether the next start finds a clean directory.
		r.logger.Info("closing runtime")
		r.draining.Store(true)
		r.closeAdminAuditBatches()
		if r.replication != nil && r.replication.role == replication.RoleReplica {
			r.stopBackgroundWork(context.Background())
			// The same as a Standalone shutdown: what the collector applied
			// goes to the index and the applied state to a snapshot, so the
			// next start — or a promotion — resumes from here.
			historyErr := r.usage.Flush()
			r.writeLedgerStateSnapshot()
			r.closeErr = errors.Join(
				historyErr,
				r.usage.History().Close(),
				r.accountingState.archive.Close(),
				func() error {
					if r.adminSessions != nil {
						r.adminSessions.Close()
					}
					return nil
				}(),
				r.ledger.Close(),
				func() error {
					if r.governance.log != nil {
						return r.governance.log.Close()
					}
					return nil
				}(),
				r.audit.Close(),
				r.store.Close(),
				r.replication.close(),
				func() error { r.vault.Close(); return nil }(),
				r.lock.Close(),
			)
			return
		}
		r.clearSetupToken()
		r.stopBackgroundWork(context.Background())
		// The collector has stopped; whatever it applied but had not yet
		// written goes to the index now, so the next start resumes from here
		// rather than replaying it.
		historyErr := r.usage.Flush()
		// Accounting has stopped with the listeners, so the state is final:
		// the next start resumes from here rather than from the last tick.
		r.writeLedgerStateSnapshot()
		authorityInvalidated := r.replication != nil && r.replication.publisher.Snapshot().Role != replication.RolePrimary
		captureCtx, cancelCapture := context.WithTimeout(context.Background(), r.config.Server.ShutdownTimeout.Value())
		captureErr := r.gatewayService.ShutdownFailureCapture(captureCtx)
		cancelCapture()
		// Frames written since the last tick would otherwise sit outside the
		// checkpoint until the next start, which is precisely the window a
		// shutdown-then-truncate would use.
		var auditErr error
		if !authorityInvalidated && r.replication == nil {
			r.advanceLedgerChainCheckpoint()
			auditErr = appendSystemAudit(r.audit, r.store, "system.shutdown")
		}
		r.closeErr = errors.Join(
			auditErr,
			captureErr,
			historyErr,
			r.usage.History().Close(),
			r.accountingState.archive.Close(),
			func() error {
				r.providers.Close()
				return nil
			}(),
			func() error {
				r.providerEgress.Close()
				return nil
			}(),
			r.ledger.Close(),
			func() error {
				if r.governance.log != nil {
					return r.governance.log.Close()
				}
				return nil
			}(),
			r.audit.Close(),
			func() error {
				r.adminSessions.Close()
				return nil
			}(),
			r.store.Close(),
			func() error {
				if r.replication != nil {
					return r.replication.close()
				}
				return nil
			}(),
			func() error {
				r.vault.Close()
				return nil
			}(),
			r.lock.Close(),
		)
		if r.closeErr != nil {
			r.logger.Error("runtime closed with errors", "error", r.closeErr.Error())
		} else {
			r.logger.Info("runtime closed")
		}
	})
	return r.closeErr
}

func appendSystemAudit(log *audit.Log, store *boltstore.Store, action string) error {
	eventID, err := id.New("aud")
	if err != nil {
		return err
	}
	_, err = log.Append(context.Background(), audit.Event{
		EventID: eventID, OccurredAt: time.Now().UTC(), ActorType: "system",
		Action: action, TargetType: "gateway", TargetID: "local", Outcome: "success",
	})
	if err != nil {
		return fmt.Errorf("append %s audit event: %w", action, err)
	}
	return checkpointAudit(store, log.Summary())
}

func checkpointAudit(store *boltstore.Store, summary audit.Summary) error {
	if err := store.PutAuditCheckpoint(boltstore.AuditCheckpoint{
		Records: summary.Records, Bytes: summary.Bytes, LastHash: summary.LastHash,
	}); err != nil {
		return fmt.Errorf("checkpoint audit log: %w", err)
	}
	return nil
}

func reconcileAuditCheckpoint(store *boltstore.Store, summary audit.Summary) error {
	checkpoint, err := store.AuditCheckpoint()
	if err != nil {
		return fmt.Errorf("load audit checkpoint: %w", err)
	}
	if checkpoint.Records > summary.Records ||
		(checkpoint.Records == summary.Records &&
			(checkpoint.Bytes != summary.Bytes || checkpoint.LastHash != summary.LastHash)) {
		return errors.New("audit log does not match its trusted checkpoint")
	}
	if checkpoint.Records < summary.Records {
		return checkpointAudit(store, summary)
	}
	return nil
}

// reconcileLedgerChainCheckpoint is the ledger's counterpart to
// reconcileAuditCheckpoint: a chain that has gone backwards, or that
// disagrees with a previously observed head at the same sequence, means the
// WAL was truncated or rewritten since the last trusted checkpoint — exactly
// the "log is shorter today" case per-frame MAC verification alone cannot
// catch (ADR 0016). A ledger that has never written an epoch-4 frame (a
// brand new instance, or one still entirely on legacy epochs) has nothing to
// reconcile yet; the checkpoint stays at its seeded zero value until the
// first epoch-4 append advances it.
//
// The checkpoint is loaded unconditionally, mirroring reconcileAuditCheckpoint.
// "No epoch-4 frame in the file" and "the file was deleted" are the same
// observation from ChainHead, and only the checkpoint tells them apart: a
// non-zero checkpoint against an empty chain is the most complete truncation
// there is, not a fresh install. Returning early on ok == false read that
// case as brand new and let a wiped WAL start clean.
func reconcileLedgerChainCheckpoint(store *boltstore.Store, ledgerLog *ledger.Log) error {
	head, hash, ok := ledgerLog.ChainHead()
	checkpoint, err := store.LedgerChainCheckpoint()
	if err != nil {
		return fmt.Errorf("load ledger chain checkpoint: %w", err)
	}
	if !ok {
		if checkpoint.Sequence > 0 {
			return errors.New("ledger chain does not match its trusted checkpoint")
		}
		return nil
	}
	if checkpoint.Sequence > head.Sequence || checkpoint.Generation > head.Generation {
		return errors.New("ledger chain does not match its trusted checkpoint")
	}
	if checkpoint.Sequence == head.Sequence {
		// The offset is only comparable inside one generation. A roll leaves
		// the sequence and the chain head exactly where they were and moves the
		// head into a fresh file at offset zero, which is the one case where a
		// changed offset is not a changed history.
		if checkpoint.Hash != hash ||
			(checkpoint.Generation == head.Generation && checkpoint.Offset != head.Offset) {
			return errors.New("ledger chain does not match its trusted checkpoint")
		}
	}
	if checkpoint.Sequence < head.Sequence || checkpoint.Generation < head.Generation {
		if err := store.PutLedgerChainCheckpoint(boltstore.LedgerChainCheckpoint{
			Generation: head.Generation, Sequence: head.Sequence, Offset: head.Offset, Hash: hash,
		}); err != nil {
			return fmt.Errorf("checkpoint ledger chain: %w", err)
		}
	}
	return nil
}

func (r *Runtime) server(name, address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: r.config.Server.ReadHeaderTimeout.Value(),
		ReadTimeout:       r.config.Server.ReadBodyTimeout.Value(),
		MaxHeaderBytes:    r.config.Server.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(r.logger.Handler(), slog.LevelError),
		TLSConfig:         r.listenerTLSConfig(name),
	}
}

// listenerTLSConfig returns nil for a listener that serves plaintext, which is
// what RunWithReady reads to decide between ServeTLS and Serve.
func (r *Runtime) listenerTLSConfig(name string) *tls.Config {
	// Dedicated Metrics material wins where it is configured: it is mutually
	// authenticated against a client CA the other listeners know nothing about.
	if name == "metrics" && r.reload.metricsTLS != nil {
		return r.reload.metricsTLS.serverConfig()
	}
	// Otherwise the Metrics listener falls back to the server certificate, the
	// same as Gateway and Admin. Without this, enabling tls without also
	// enabling metrics.tls would quietly move /metrics back to plaintext — and
	// `halro stats` would still be addressing it as https.
	if r.reload.serving == nil {
		return nil
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: r.reload.serving.getCertificate}
}

// openTLSMaterial loads every configured keypair once, before the first bind.
func (r *Runtime) openTLSMaterial() error {
	if r.config.TLS.Enabled && r.reload.serving == nil {
		holder, err := newCertificateHolder(r.config.TLS.Certificates, r.logger)
		if err != nil {
			return err
		}
		r.reload.serving = holder
	}
	if r.config.Metrics.Enabled && r.config.Metrics.TLS.Enabled && r.reload.metricsTLS == nil {
		holder, err := newMetricsTLSHolder(r.config.Metrics.TLS, r.logger)
		if err != nil {
			return err
		}
		r.reload.metricsTLS = holder
	}
	return nil
}

// gatewayHandler reuses one route tree. gatewayRouter builds a fresh one, which is fine
// at startup but wasteful on the per-request developer proxy path.
func (r *Runtime) gatewayHandler() http.Handler {
	r.gatewayHandlerOnce.Do(func() { r.gatewayHandlerValue = r.gatewayRouter() })
	return r.gatewayHandlerValue
}

func (r *Runtime) gatewayRouter() http.Handler {
	if r.replication != nil && r.replication.role == replication.RoleReplica {
		return r.replicaGatewayRouter()
	}
	router := chi.NewRouter()
	router.Use(r.recoverPanics)
	router.Use(r.requireMemberStartup)
	// Before the source limiter and the key guard: the first-byte clock has to
	// start when the request arrived, not when a handler finally got it.
	router.Use(r.gateway.WithArrival)
	router.Use(r.gateway.WithWriteDeadline)
	// Health stays outside the per-source limiter on purpose: an orchestrator
	// probes from one address on a fixed interval, so limiting by source would
	// eventually mark a healthy instance unready rather than shed any load.
	router.Get("/health/live", r.live)
	router.Get("/health/ready", r.ready)
	router.Get("/health/writable", r.writable)
	// A key that cannot authenticate is turned away before its body is read.
	// Without this the request is parsed first and only then authenticated, so
	// an anonymous caller sets the parsing cost and the per-project limiter
	// that would bound it does not yet apply.
	router.Group(func(guarded chi.Router) {
		guarded.Use(withRunAttribution)
		guarded.Use(r.refuseWhileSnapshotsStale(staleErrorOpenAI))
		guarded.Use(r.gateway.LimitOpenAI)
		guarded.Use(r.gateway.GuardOpenAI)
		guarded.Post("/v1/chat/completions", r.gateway.ChatCompletions)
		guarded.Post("/v1/responses", r.gateway.Responses)
		guarded.Get("/v1/responses/{responseID}", r.gateway.GetDeferredResponse)
		guarded.Post("/v1/responses/{responseID}/cancel", r.gateway.CancelDeferredResponse)
		guarded.Delete("/v1/responses/{responseID}", r.gateway.DeleteDeferredResponse)
		guarded.Post("/v1/embeddings", r.gateway.Embeddings)
		guarded.Get("/v1/models", r.gateway.ListModels)
		guarded.Get("/v1/models/*", r.gateway.GetModel)
		guarded.Post("/v1/moderations", r.gateway.Moderations)
		guarded.Post("/v1/images/generations", r.gateway.Images)
		guarded.Post("/v1/audio/speech", r.gateway.Speech)
		guarded.Post("/v1/audio/transcriptions", r.gateway.Transcriptions)
		guarded.Post("/v1/rerank", r.gateway.Rerank)
		guarded.Post("/v1/async/invocations", r.gateway.StartAsyncInvoke)
		guarded.Get("/v1/async/invocations/{asyncID}", r.gateway.GetAsyncInvoke)
		guarded.Post("/v1/async/invocations/{asyncID}/cancel", r.gateway.CancelAsyncInvoke)
		guarded.Post("/v1/files", r.gateway.CreateFile)
		guarded.Get("/v1/files/{fileID}", r.gateway.GetFile)
		guarded.Get("/v1/files/{fileID}/content", r.gateway.DownloadFile)
		guarded.Delete("/v1/files/{fileID}", r.gateway.DeleteFile)
		guarded.Post("/v1/batches", r.gateway.CreateBatch)
		guarded.Get("/v1/batches/{batchID}", r.gateway.GetBatch)
		guarded.Post("/v1/batches/{batchID}/cancel", r.gateway.CancelBatch)
	})
	router.Group(func(guarded chi.Router) {
		guarded.Use(withRunAttribution)
		guarded.Use(r.refuseWhileSnapshotsStale(staleErrorAnthropic))
		guarded.Use(r.gateway.LimitAnthropic)
		guarded.Use(r.gateway.GuardAnthropic)
		guarded.Post("/v1/messages", r.gateway.Messages)
		guarded.Post("/v1/messages/count_tokens", r.gateway.CountTokens)
	})
	router.Group(func(governance chi.Router) {
		governance.Use(r.refuseWhileSnapshotsStale(staleErrorOpenAI))
		governance.Use(r.gateway.LimitOpenAI)
		governance.Use(r.gateway.GuardOpenAI)
		governance.Use(r.gateway.WithSourceIPOpenAI)
		governance.Use(r.withGovernanceRequestID)
		governance.Post("/halro/v1/work-units", r.createWorkUnit)
		governance.Get("/halro/v1/work-units/{workUnitID}", r.getWorkUnit)
		governance.Post("/halro/v1/work-units/{workUnitID}/close", r.closeWorkUnit)
		governance.Post("/halro/v1/work-units/{workUnitID}/outcomes", r.reportOutcome)
		governance.Post("/halro/v1/runs", r.createRun)
		governance.Get("/halro/v1/runs/{runID}", r.getRun)
		governance.Post("/halro/v1/runs/{runID}/close", r.closeRun)
	})
	router.Get("/", func(writer http.ResponseWriter, _ *http.Request) {
		body := map[string]any{
			"name":    "halro",
			"version": buildinfo.Current(),
		}
		if r.replication != nil {
			body["role"] = string(r.replication.role)
			if r.replication.publisher != nil {
				body["cluster_id"] = r.replication.publisher.Snapshot().ClusterID
			}
		}
		writeJSON(writer, http.StatusOK, body)
	})
	router.NotFound(r.gateway.NotFound)
	router.MethodNotAllowed(r.gateway.MethodNotAllowed)
	if r.replication != nil {
		return r.trackHAWriteResponses(router)
	}
	return router
}

func (r *Runtime) adminRouter() http.Handler {
	if r.replication != nil && r.replication.role == replication.RoleReplica {
		return r.replicaAdminRouter()
	}
	router := chi.NewRouter()
	router.Use(r.recoverPanics)
	router.Use(adminSecurityHeaders)
	router.Use(r.requireMemberStartup)
	router.Get("/health/live", r.live)
	router.Get("/health/ready", r.ready)
	router.With(r.requireAdmin).Get("/admin/api/v1/cluster/status", r.adminClusterStatus)
	router.Get("/admin/api/v1/setup/status", r.getAdminSetupStatus)
	router.Get("/admin/api/v1/ui/bootstrap", r.getAdminUIBootstrap)
	router.Post("/admin/api/v1/setup/admin", r.setupAdmin)
	router.Post("/admin/api/v1/session/login", r.loginAdmin)
	router.Post("/admin/api/v1/session/mfa/totp", r.completeAdminMFATOTP)
	router.Post("/admin/api/v1/session/mfa/recovery-code", r.completeAdminMFARecovery)
	router.Delete("/admin/api/v1/session/mfa/challenge", r.cancelAdminMFAChallenge)
	router.With(r.requireAdminBase).Get("/admin/api/v1/session", r.getAdminSession)
	router.With(r.requireAdminSelfSetupMutation).Post("/admin/api/v1/session/logout", r.logoutAdmin)
	router.With(r.requireAdminSelfMutation).Post("/admin/api/v1/session/password", r.changeAdminPassword)
	router.With(r.requireAdminBase).Get("/admin/api/v1/security/mfa", r.getAdminMFA)
	router.With(r.requireAdminSelfSetupMutation).Post("/admin/api/v1/security/mfa/authenticators", r.createAdminMFAAuthenticator)
	router.With(r.requireAdminSelfSetupMutation).Post("/admin/api/v1/security/mfa/authenticators/{id}/confirm", r.confirmAdminMFAAuthenticator)
	router.With(r.requireAdminSelfSetupMutation).Delete("/admin/api/v1/security/mfa/authenticators/{id}/pending", r.cancelPendingAdminMFAAuthenticator)
	router.With(r.requireAdminSelfMutation).Patch("/admin/api/v1/security/mfa/authenticators/{id}", r.renameAdminMFAAuthenticator)
	router.With(r.requireAdminSelfMutation).Delete("/admin/api/v1/security/mfa/authenticators/{id}", r.deleteAdminMFAAuthenticator)
	router.With(r.requireAdminSelfMutation).Post("/admin/api/v1/security/mfa/recovery-codes/regenerate", r.regenerateAdminMFARecoveryCodes)
	router.With(r.requireAdminSelfMutation).Delete("/admin/api/v1/security/mfa", r.disableAdminMFA)
	router.With(r.requireAdmin).Get("/admin/api/v1/admin-users", r.listAdminUsers)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/admin-users", r.createAdminUser)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/admin-users/{username}", r.deleteAdminUser)
	router.With(r.requireAdmin).Get("/admin/api/v1/dashboard", r.adminDashboard)
	router.With(r.requireAdmin).Get("/admin/api/v1/onboarding/readiness", r.getAdminOnboardingReadiness)
	router.With(r.requireAdmin).Get("/admin/api/v1/master-key/custody", r.adminMasterKeyCustody)
	router.With(r.requireAdmin).Get("/admin/api/v1/master-key/runbooks/lifecycle", r.adminMasterKeyLifecycleRunbook)
	router.With(r.requireAdmin).Get("/admin/api/v1/master-key/runbooks/recovery", r.adminMasterKeyRecoveryRunbook)
	router.With(r.requireAdmin).Get("/admin/api/v1/runbooks/gateway-key-compromise", r.adminGatewayKeyCompromiseRunbook)
	router.With(r.requireAdmin).Get("/admin/api/v1/runbooks/configuration-stale", r.adminConfigurationStaleRunbook)
	router.With(r.requireAdmin).Get("/admin/api/v1/runbooks/file-master-key-rotation", r.adminFileMasterKeyRotationRunbook)
	router.With(r.requireAdmin).Get("/admin/api/v1/usage", r.adminUsage)
	router.With(r.requireAdmin).Get("/admin/api/v1/usage/summary", r.adminUsageSummary)
	router.With(r.requireAdmin).Get("/admin/api/v1/usage/failures", r.adminUsageFailures)
	router.With(r.requireAdmin).Get("/admin/api/v1/usage/failures/{requestID}/payload", r.adminUsageFailurePayload)
	router.With(r.requireAdmin).Get("/admin/api/v1/usage/requests/{requestID}", r.adminUsageRequest)
	router.With(r.requireAdmin).Get("/admin/api/v1/system/status", r.adminSystemStatus)
	router.With(r.requireAdmin).Get("/admin/api/v1/system/config", r.adminSystemConfig)
	router.With(r.requireAdmin).Get("/admin/api/v1/developer/config", r.getAdminDeveloperConfig)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/developer/execute/{endpoint}", r.executeAdminDeveloperRequest)
	router.With(r.requireAdmin).Get("/admin/api/v1/settings", r.getAdminSettings)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/settings", r.updateAdminSettings)
	router.With(r.requireAdmin).Get("/admin/api/v1/settings/ui", r.getAdminUISettings)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/settings/ui", r.updateAdminUISettings)
	router.With(r.requireAdmin).Get("/admin/api/v1/settings/usage", r.getAdminUsageSettings)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/settings/usage", r.updateAdminUsageSettings)
	router.With(r.requireAdmin).Get("/admin/api/v1/settings/accounting", r.getAdminAccountingSettings)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/settings/accounting", r.updateAdminAccountingSettings)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/settings/accounting/pending", r.cancelAdminAccountingTimezoneChange)
	router.With(r.requireAdmin).Get("/admin/api/v1/preferences", r.getAdminPreferences)
	router.With(r.requireAdminSelfMutation).Put("/admin/api/v1/preferences", r.updateAdminPreferences)
	router.With(r.requireAdmin).Get("/admin/api/v1/configuration/export", r.exportAdminConfiguration)
	router.With(r.requireAdmin).Get("/admin/api/v1/skill.md", r.exportAdminConfigurationSkill)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/configuration/ai/preview", r.previewAdminAIConfiguration)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/configuration/ai/apply", r.applyAdminAIConfiguration)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/configuration/import/preview", r.previewAdminConfigurationImport)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/configuration/import", r.applyAdminConfigurationImport)
	router.With(r.requireAdmin).Get("/admin/api/v1/projects", r.listAdminProjects)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/projects", r.createAdminProject)
	router.With(r.requireAdmin).Get("/admin/api/v1/projects/{id}", r.getAdminProject)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/projects/{id}", r.updateAdminProject)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/projects/{id}", r.deleteAdminProject)
	router.With(r.requireAdmin).Get("/admin/api/v1/projects/{id}/outcome-definitions", r.listAdminOutcomeDefinitions)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/projects/{id}/outcome-definitions", r.createAdminOutcomeDefinition)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/projects/{id}/outcome-definitions/{definitionID}/versions", r.createAdminOutcomeDefinitionVersion)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/projects/{id}/unblock", r.unblockAdminProject)
	router.With(r.requireAdmin).Get("/admin/api/v1/projects/{id}/keys", r.listAdminProjectKeys)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/projects/{id}/keys", r.createAdminProjectKey)
	router.With(r.requireAdmin).Get("/admin/api/v1/projects/{id}/keys/{keyID}", r.getAdminProjectKey)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/projects/{id}/keys/{keyID}", r.updateAdminProjectKey)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/projects/{id}/keys/{keyID}", r.deleteAdminProjectKey)
	router.With(r.requireAdmin).Get("/admin/api/v1/run-governance/work-units", r.listAdminWorkUnits)
	router.With(r.requireAdmin).Get("/admin/api/v1/run-governance/work-units/{workUnitID}", r.getAdminWorkUnit)
	router.With(r.requireAdmin).Get("/admin/api/v1/run-governance/runs", r.listAdminRuns)
	router.With(r.requireAdmin).Get("/admin/api/v1/run-governance/runs/{runID}", r.getAdminRun)
	router.With(r.requireAdmin).Get("/admin/api/v1/governance/outcomes", r.listAdminOutcomes)
	router.With(r.requireAdmin).Get("/admin/api/v1/governance/summary", r.adminGovernanceSummary)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/governance/export", r.createAdminGovernanceExport)
	router.With(r.requireAdmin).Get("/admin/api/v1/credentials", r.listAdminCredentials)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/credentials", r.createAdminCredential)
	router.With(r.requireAdmin).Get("/admin/api/v1/credentials/{id}", r.getAdminCredential)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/credentials/{id}", r.updateAdminCredential)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/credentials/{id}", r.deleteAdminCredential)
	router.With(r.requireAdmin).Get("/admin/api/v1/providers", r.listAdminProviders)
	router.With(r.requireAdmin).Get("/admin/api/v1/provider-egress-proxies", r.listAdminProviderEgressProxies)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/provider-egress-proxies", r.createAdminProviderEgressProxy)
	router.With(r.requireAdmin).Get("/admin/api/v1/provider-egress-proxies/{id}", r.getAdminProviderEgressProxy)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/provider-egress-proxies/{id}", r.updateAdminProviderEgressProxy)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/provider-egress-proxies/{id}", r.deleteAdminProviderEgressProxy)
	// Compile-time metadata about what this build can serve. Same bar as the
	// other Admin reads — a read_only role may fetch it, since it is what any
	// connection form needs before it can offer anything.
	router.With(r.requireAdmin).Get("/admin/api/v1/provider-profiles", r.getAdminProviderProfiles)
	router.With(r.requireAdmin).Get("/admin/api/v1/model-catalog", r.getAdminModelCatalog)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/model-catalog/refresh", r.refreshAdminModelCatalog)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/providers", r.createAdminProvider)
	router.With(r.requireAdmin).Get("/admin/api/v1/providers/{id}", r.getAdminProvider)
	router.With(r.requireAdmin).Get("/admin/api/v1/providers/{id}/invocation-targets", r.listAdminInvocationTargets)
	// Both of these reach a Provider with the operator's credential, so they are
	// mutations of the outside world and carry a CSRF token. See
	// refreshAdminInvocationTargets for why an Origin check on a GET is not an
	// option here.
	router.With(r.requireAdminMutation).Post("/admin/api/v1/providers/{id}/invocation-targets", r.refreshAdminInvocationTargets)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/providers/{id}/invocation-targets/*", r.resolveAdminInvocationTarget)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/providers/{id}", r.updateAdminProvider)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/providers/{id}", r.deleteAdminProvider)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/providers/{id}/test", r.testAdminProvider)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/providers/{id}/model-capability-detections", r.createAdminModelCapabilityDetection)
	router.With(r.requireAdmin).Get("/admin/api/v1/model-capability-detections/{id}", r.getAdminModelCapabilityDetection)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/model-capability-detections/{id}", r.cancelAdminModelCapabilityDetection)
	router.With(r.requireAdmin).Get("/admin/api/v1/deployments", r.listAdminDeployments)
	router.With(r.requireAdmin).Get("/admin/api/v1/advisor-findings", r.listAdminAdvisorFindings)
	router.With(r.requireAdmin).Get("/admin/api/v1/route-suspensions", r.listAdminRouteSuspensions)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/route-suspensions/{scopeID}", r.clearAdminRouteSuspension)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments", r.createAdminDeployment)
	router.With(r.requireAdmin).Get("/admin/api/v1/deployments/{id}", r.getAdminDeployment)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/deployments/{id}", r.updateAdminDeployment)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/deployments/{id}", r.deleteAdminDeployment)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/test", r.testAdminDeployment)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/capabilities/preflight", r.preflightAdminDeploymentCapabilities)
	router.With(r.requireAdmin).Get("/admin/api/v1/deployments/{id}/prices", r.listAdminDeploymentPrices)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/prices", r.createAdminDeploymentPrice)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/prices/preview", r.previewAdminDeploymentPrice)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/prices/restore-confirm", r.confirmRestoredDeploymentPricing)
	router.With(r.requireAdmin).Get("/admin/api/v1/deployments/{id}/prices/clock-confirm", r.reviewClockDeploymentPricing)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/prices/clock-confirm", r.confirmClockDeploymentPricing)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/prices/{priceID}/cancel", r.cancelAdminDeploymentPrice)
	router.With(r.requireAdmin).Get("/admin/api/v1/deployments/{id}/price-proposals", r.listAdminDeploymentPriceProposals)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/price-proposals", r.createAdminDeploymentPriceProposal)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/price-proposals/{proposalID}/adopt", r.adoptAdminDeploymentPriceProposal)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/deployments/{id}/price-proposals/{proposalID}/reject", r.rejectAdminDeploymentPriceProposal)
	router.With(r.requireAdmin).Get("/admin/api/v1/routes", r.listAdminRoutes)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/routes", r.createAdminRoute)
	router.With(r.requireAdmin).Get("/admin/api/v1/routes/{id}", r.getAdminRoute)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/routes/{id}", r.updateAdminRoute)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/routes/{id}", r.deleteAdminRoute)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/routes/{id}/test", r.testAdminRoute)
	router.With(r.requireAdmin).Get("/admin/api/v1/token-guard-policies", r.listAdminTokenGuardPolicies)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/token-guard-policies", r.createAdminTokenGuardPolicy)
	router.With(r.requireAdmin).Get("/admin/api/v1/token-guard-policies/{id}", r.getAdminTokenGuardPolicy)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/token-guard-policies/{id}", r.updateAdminTokenGuardPolicy)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/token-guard-policies/{id}", r.deleteAdminTokenGuardPolicy)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/token-guard-policies/{id}/test", r.testAdminTokenGuardPolicy)
	router.With(r.requireAdmin).Get("/admin/api/v1/redaction-policies", r.listAdminRedactionPolicies)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/redaction-policies", r.createAdminRedactionPolicy)
	router.With(r.requireAdmin).Get("/admin/api/v1/redaction-policies/{id}", r.getAdminRedactionPolicy)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/redaction-policies/{id}", r.updateAdminRedactionPolicy)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/redaction-policies/{id}", r.deleteAdminRedactionPolicy)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/redaction-policies/{id}/test", r.testAdminRedactionPolicy)
	router.With(r.requireAdmin).Get("/admin/api/v1/alerts", r.listAdminAlerts)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/alerts", r.createAdminAlert)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/alerts/test", r.testAdminAlertSelection)
	router.With(r.requireAdmin).Get("/admin/api/v1/alerts/{id}", r.getAdminAlert)
	router.With(r.requireAdminMutation).Put("/admin/api/v1/alerts/{id}", r.updateAdminAlert)
	router.With(r.requireAdminMutation).Delete("/admin/api/v1/alerts/{id}", r.deleteAdminAlert)
	router.With(r.requireAdminMutation).Post("/admin/api/v1/alerts/{id}/test", r.testAdminAlert)
	router.With(r.requireAdmin).Get("/admin/api/v1/audit", r.listAdminAudit)
	ui := webui.Handler()
	router.Handle("/admin", ui)
	router.Handle("/admin/*", ui)
	return router
}

func adminSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Content-Security-Policy",
			"default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "+
				"img-src 'self' data:; object-src 'none'; base-uri 'none'; "+
				"frame-ancestors 'none'; form-action 'self'")
		writer.Header().Set("Referrer-Policy", "no-referrer")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("Permissions-Policy",
			"camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		next.ServeHTTP(writer, request)
	})
}

func (r *Runtime) metricsRouter() http.Handler {
	if r.replication != nil && r.replication.role == replication.RoleReplica {
		return r.replicaMetricsRouter()
	}
	router := chi.NewRouter()
	router.Use(r.recoverPanics)
	router.Get("/health/live", r.live)
	if r.config.Metrics.HAStatus.Enabled && r.replication != nil {
		router.Get("/ha/status", r.haMemberStatus)
		router.Get("/ha/transitions", r.haMemberTransitions)
	}
	if r.config.Audit.Anchor.Enabled && r.config.Audit.Anchor.Sink == config.AuditAnchorSinkDeadManPull {
		router.Get("/audit/anchors", r.adminAuditAnchors)
	}
	router.Get("/metrics", func(writer http.ResponseWriter, request *http.Request) {
		if r.config.Metrics.RequireAuth && !r.authorizeMetrics(request) {
			r.metricsAuthFailed.Add(1)
			writer.Header().Set("WWW-Authenticate", `Bearer realm="halro-metrics"`)
			writeJSON(writer, http.StatusUnauthorized, map[string]any{
				"error": "metrics authentication required",
			})
			return
		}
		select {
		case r.metricsScrapes <- struct{}{}:
			defer func() { <-r.metricsScrapes }()
		default:
			r.metricsBusy.Add(1)
			writeJSON(writer, http.StatusServiceUnavailable, map[string]any{
				"error": "metrics scrape concurrency limit reached",
			})
			return
		}
		controller := http.NewResponseController(writer)
		if err := controller.SetWriteDeadline(time.Now().Add(r.config.Metrics.WriteTimeout.Value())); err != nil {
			r.logger.Warn("metrics response write deadline unavailable", "error", err)
		}
		if err := r.writeMetrics(request.Context(), writer); err != nil {
			r.metricsRenderErrs.Add(1)
			r.logger.Warn("metrics response write failed", "error", err)
		}
	})
	return router
}

func (r *Runtime) live(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, map[string]string{"status": "live"})
}

// writable is the Gateway load-balancer probe. Member readiness also
// admits healthy Replicas for maintenance and disruption budgets.
func (r *Runtime) writable(writer http.ResponseWriter, request *http.Request) {
	if r.isReplica() {
		r.writeNotPrimary(writer, request)
		return
	}
	r.ready(writer, request)
}

func (r *Runtime) ready(writer http.ResponseWriter, request *http.Request) {
	if r.draining.Load() {
		writeJSON(writer, http.StatusServiceUnavailable, map[string]string{
			"status": "draining",
		})
		return
	}
	if r.replication != nil && r.replication.role == replication.RoleReplica {
		state := r.replication.publisher.Snapshot()
		if state.DurableIndex != state.ConfirmedIndex || state.ConfirmedIndex != state.AppliedIndex ||
			r.replication.receiver == nil || r.replication.receiver.HealthError() != nil {
			writeJSON(writer, http.StatusServiceUnavailable, map[string]any{
				"status": "not_ready", "role": "replica", "replication": "not_candidate",
				"durable_index": state.DurableIndex, "confirmed_index": state.ConfirmedIndex,
				"applied_index": state.AppliedIndex,
			})
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"status": "ready", "role": "replica", "durable_index": state.DurableIndex,
			"confirmed_index": state.ConfirmedIndex, "applied_index": state.AppliedIndex,
		})
		return
	}
	if r.replication != nil && !r.replication.startupReady.Load() {
		writeJSON(writer, http.StatusServiceUnavailable, map[string]string{
			"status": "not_ready", "replication": "awaiting_peer_adjudication",
		})
		return
	}
	if r.replication != nil && (r.replication.coordinator == nil || !r.replication.coordinator.Available()) {
		writer.Header().Set("Retry-After", "1")
		writeJSON(writer, http.StatusServiceUnavailable, map[string]string{
			"status": "not_ready", "replication": "replication_unavailable",
		})
		return
	}
	if r.status.Load() != ledger.AccountingHealthy {
		writeJSON(writer, http.StatusServiceUnavailable, map[string]any{
			"status":     "not_ready",
			"accounting": r.status.Load(),
		})
		return
	}
	if err := r.store.PricingReadiness(request.Context()); err != nil {
		writeJSON(writer, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready", "pricing": "quarantined",
		})
		return
	}
	// A durable configuration change that has not reached the snapshots is not
	// a ready instance: the data plane is refusing requests, so an orchestrator
	// that keeps sending them is the only one who does not know.
	if activation := r.activation.status(); activation.Stale {
		writeJSON(writer, http.StatusServiceUnavailable, map[string]any{
			"status": "not_ready", "activation": activation,
		})
		return
	}
	writeJSON(writer, http.StatusOK, map[string]string{
		"status":     "ready",
		"accounting": "healthy",
	})
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
