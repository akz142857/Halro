package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/akz142857/Halro/internal/advisor"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/masterkey"
	"github.com/akz142857/Halro/internal/safetransport"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/timezone"
	"github.com/akz142857/Halro/internal/usage"
	"github.com/akz142857/Halro/internal/vault"
)

type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type DoctorReport struct {
	Healthy             bool          `json:"healthy"`
	VaultStatus         string        `json:"vault_status"`
	ExternalAuditEvents bool          `json:"external_audit_events"`
	CheckedAt           time.Time     `json:"checked_at"`
	Checks              []DoctorCheck `json:"checks"`
	// Findings is what Halro's own numbers say about each other. It is
	// deliberately not folded into Checks: a check answers "is this instance
	// intact", and every one of them that fails makes Healthy false, whereas a
	// finding describes a configuration Halro accepts and runs. Putting advice
	// in a prose Detail was how this was done three times before it was done
	// once properly, and a Detail cannot carry the two numbers a finding is
	// supposed to show. The advisor states; the operator decides.
	Findings []advisor.Finding `json:"findings"`
}

type DoctorOptions struct {
	NoKMS      bool
	ConfigPath string
}

// Doctor performs only read operations against application data. It acquires
// the normal data lock to obtain one consistent offline view, but never opens
// bbolt or the Ledger in repair/write mode.
func Doctor(ctx context.Context, cfg config.Config) (DoctorReport, error) {
	return DoctorWithOptions(ctx, cfg, DoctorOptions{})
}

func DoctorWithOptions(ctx context.Context, cfg config.Config, options DoctorOptions) (DoctorReport, error) {
	report := DoctorReport{Healthy: true, VaultStatus: "unknown", CheckedAt: time.Now().UTC()}
	failedChecks := 0
	add := func(name, status, detail string) {
		report.Checks = append(report.Checks, DoctorCheck{Name: name, Status: status, Detail: detail})
		if status == "fail" {
			report.Healthy = false
			failedChecks++
		}
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := cfg.Validate(config.LoadOptions{}); err != nil {
		add("config", "fail", err.Error())
		return report, errors.New("doctor found an invalid configuration")
	}
	add("config", "pass", "configuration schema and safety policy are valid")
	// The two rules that read only configuration are answered before the data
	// lock, and the rest are filled in below once the store is open. Everything
	// past this point needs exclusive offline access, which a running instance
	// holds — so without this a `halro doctor` run against a live process would
	// print no findings at all, which is exactly when an operator is asking.
	report.Findings = advisor.Evaluate(advisorConfigInput(cfg))
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		add("local_custody", "warn", "Local preview for isolated testing only. Primary unlock does not verify offline Recovery availability. Verify a separate backup and an isolated restore before use.")
	}
	if FileKeyRisk(cfg, options.ConfigPath) {
		add("master_key_location", "warn", FileKeyWarning)
	}

	// A config file written before this setting existed decodes to zero, which
	// is a disabled limiter. That is a legitimate choice but a poor accident,
	// so it is reported rather than assumed.
	if cfg.Gateway.SourceRateLimit.SourceRequestsPerMinute() > 0 {
		add("source_rate_limit", "pass", fmt.Sprintf("%d requests per minute per source, up to %d tracked sources",
			cfg.Gateway.SourceRateLimit.SourceRequestsPerMinute(), cfg.Gateway.SourceRateLimit.MaxTrackedSources))
	} else {
		add("source_rate_limit", "warn",
			"gateway.source_rate_limit.requests_per_minute is 0, so anonymous request volume is unbounded before authentication")
	}

	// Certificates are checked before the data lock, so this still answers on an
	// instance that is currently serving: "is the keypair on disk one the server
	// would accept, and when does it expire" is exactly the question an operator
	// asks while the process is up. It uses the same builder the listener does,
	// so a pass here means the running process would accept the same files.
	checkDoctorCertificates(cfg, add)

	dataLock, err := lock.AcquireExistingReadOnly(cfg.Storage.DataDir)
	if err != nil {
		add("data_lock", "fail", doctorDataLockFailure(cfg.Storage.DataDir, err))
		return report, errors.New("doctor requires exclusive offline access")
	}
	defer dataLock.Close()
	add("data_lock", "pass", "exclusive offline snapshot acquired")

	for name, path := range map[string]string{
		"data_permissions":     cfg.Storage.DataDir,
		"metadata_permissions": cfg.MetadataPath(),
		"ledger_permissions":   cfg.LedgerPath(),
		"audit_permissions":    cfg.AuditPath(),
	} {
		info, statErr := os.Stat(path)
		if statErr != nil {
			add(name, "fail", statErr.Error())
			continue
		}
		if info.Mode().Perm()&0o077 != 0 {
			add(name, "fail", fmt.Sprintf("permissions %04o expose owner data", info.Mode().Perm()))
			continue
		}
		add(name, "pass", fmt.Sprintf("permissions %04o", info.Mode().Perm()))
	}

	store, err := openConfiguredReadOnly(cfg)
	if err != nil {
		add("metadata", "fail", err.Error())
	} else {
		defer store.Close()
		version, _ := store.SchemaVersion()
		add("metadata", "pass", fmt.Sprintf("bbolt schema v%d", version))
	}
	// Filled in below when the Ledger chain could actually be authenticated.
	// Reported alongside the WAL scan rather than on its own, because "the frames
	// parse" and "the frames are the ones we wrote" are the same question to an
	// operator, and only one of them used to be answered.
	chainStatus := "unverified"
	chainDetail := "cryptographic verification was skipped; run `halro ledger verify`"
	var doctorVault *vault.Vault
	// Kept alongside the Vault so the journal check can derive its own key. It
	// is the same buffer unlockMasterKey returned and is cleared with it.
	var doctorMasterKey []byte
	staticKMS := options.NoKMS && cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots
	if staticKMS {
		if store == nil {
			add("key_slots", "fail", "metadata is unavailable for static Key Slot validation")
		} else if staticErr := validateDoctorKeySlots(ctx, cfg, store); staticErr != nil {
			add("key_slots", "fail", staticErr.Error())
		} else {
			add("key_slots", "pass", "descriptor, Keyring, configured Slots, and KMS allowlist references are structurally valid")
		}
		report.Healthy = false
		report.VaultStatus = "vault_unverified"
		add("master_key", "unverified", "KMS unwrap was explicitly disabled; Vault recovery is not verified")
	} else {
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots {
			report.ExternalAuditEvents = true
		}
		masterKey, keyErr := unlockMasterKey(ctx, cfg, store)
		if keyErr != nil {
			add("master_key", "fail", keyErr.Error())
		} else {
			defer clear(masterKey)
			if store == nil {
				add("master_key", "warn", "key file is valid; metadata key check was skipped")
			} else if secretVault, vaultErr := vault.New(masterKey); vaultErr != nil {
				add("master_key", "fail", vaultErr.Error())
			} else {
				if verifyErr := verifyVaultKeyCheck(store, secretVault); verifyErr != nil {
					add("master_key", "fail", "master key does not decrypt the metadata key check")
					secretVault.Close()
				} else {
					doctorVault, doctorMasterKey = secretVault, masterKey
					defer secretVault.Close()
					report.VaultStatus = "verified"
					add("master_key", "pass", "mode and encrypted metadata key check are valid")
					chainStatus, chainDetail = inspectLedgerChain(store, secretVault, masterKey, cfg.LedgerPath())
				}
			}
		}
	}

	ledgerState := ledger.NewState()
	recoveredReleased, recoveredSettled := 0, 0
	watermark, partial, walErr := ledger.InspectReplay(cfg.LedgerPath(), func(record ledger.Record) error {
		if record.Event.Outcome == "recovered_not_started" {
			recoveredReleased++
		} else if record.Event.Outcome == "recovered_started_unknown_result" {
			recoveredSettled++
		}
		return ledgerState.Apply(record)
	})
	if walErr != nil {
		add("ledger", "fail", walErr.Error())
	} else if partial {
		add("ledger", "fail", fmt.Sprintf("partial WAL tail after committed offset %d; doctor did not truncate it", watermark.Offset))
	} else if chainStatus == "fail" {
		add("ledger", "fail", chainDetail)
	} else {
		add("ledger", chainStatus, fmt.Sprintf("committed sequence %d at offset %d; %s", watermark.Sequence, watermark.Offset, chainDetail))
		pending, providerJobs, oldestAge := ledgerState.PendingLeaseStats(time.Now())
		status := "pass"
		if pending > 0 {
			status = "warn"
		}
		add("accounting_leases", status, fmt.Sprintf("pending=%d pending_provider_jobs=%d oldest_age=%s recovered_released=%d recovered_settled=%d", pending, providerJobs, oldestAge.Round(time.Second), recoveredReleased, recoveredSettled))
	}

	exporter, exportErr := usage.NewExporter(cfg.UsagePath())
	if exportErr != nil {
		add("parquet", "fail", exportErr.Error())
	} else if _, manifestErr := exporter.LoadManifest(); errors.Is(manifestErr, os.ErrNotExist) {
		add("parquet", "warn", "no usage manifest yet")
	} else if manifestErr != nil {
		add("parquet", "fail", manifestErr.Error())
	} else if verifyErr := exporter.Verify(nil); verifyErr != nil {
		add("parquet", "fail", verifyErr.Error())
	} else {
		add("parquet", "pass", "manifest, checksums, schemas, and summaries are valid")
	}

	// The stored setting decides the boundary; config.yaml only seeded it. An
	// operator who edited the file and restarted would otherwise have no way to
	// discover that the edit did nothing.
	accountingZone := cfg.Usage.Timezone
	configInEffect := true
	if store != nil {
		switch settings, settingsErr := store.InstanceAccountingSettings(); {
		case errors.Is(settingsErr, boltstore.ErrNotFound):
			add("accounting_timezone", "warn", "no stored accounting timezone yet; the next start seeds it from usage.timezone")
		case settingsErr != nil:
			add("accounting_timezone", "fail", settingsErr.Error())
		default:
			accountingZone = settings.Timezone
			configInEffect = settings.Timezone == cfg.Usage.Timezone
			detail := fmt.Sprintf("stored=%s version=%d", settings.Timezone, settings.TimezoneVersion)
			if settings.HasPendingChange() {
				detail += fmt.Sprintf(" pending=%s effective=%s",
					settings.PendingTimezone, settings.PendingEffectiveAt.UTC().Format(time.RFC3339))
			}
			if configInEffect {
				add("accounting_timezone", "pass", detail)
			} else {
				add("accounting_timezone", "warn", detail+fmt.Sprintf(
					"; config.yaml says %s and is no longer applied", cfg.Usage.Timezone))
			}
		}
	}
	zone, zoneErr := time.LoadLocation(accountingZone)
	if zoneErr != nil {
		add("clock", "fail", zoneErr.Error())
	} else {
		now := time.Now()
		period, periodErr := budget.PeriodAt(now, zone)
		if periodErr != nil {
			add("clock", "fail", periodErr.Error())
		} else {
			add("clock", "pass", fmt.Sprintf("system UTC=%s accounting timezone=%s current period %s=[%s,%s)",
				now.UTC().Format(time.RFC3339), zone.String(), period.ID,
				period.Start.Format(time.RFC3339), period.End.Format(time.RFC3339)))
		}
	}
	// tzdata drift between nodes moves period boundaries without any other
	// symptom, so the fingerprint is reported whether or not it looks healthy —
	// it only means something when compared against another node.
	if database, tzErr := timezone.Describe(accountingZone); tzErr != nil {
		add("tzdata", "fail", tzErr.Error())
	} else {
		add("tzdata", "pass", fmt.Sprintf("source=%s version=%s fingerprint=%s", database.Source, database.Version, database.Fingerprint))
	}
	var stats syscall.Statfs_t
	if statErr := syscall.Statfs(cfg.Storage.DataDir, &stats); statErr != nil {
		add("disk", "fail", statErr.Error())
	} else {
		free := stats.Bavail * uint64(stats.Bsize)
		status := "pass"
		if free < 1<<30 {
			status = "warn"
		}
		add("disk", status, fmt.Sprintf("%d bytes available", free))
	}

	checkDoctorMetadataJournal(store, doctorVault, doctorMasterKey, add)
	if store != nil {
		checkDoctorProviderEgress(ctx, store, doctorVault, add)
		checkDoctorTopology(ctx, cfg, store, add)
		checkDoctorAdminBootstrap(ctx, store, add)
		if credentials, credentialErr := store.ListCredentials(ctx); credentialErr != nil {
			add("credential_product", "fail", credentialErr.Error())
		} else {
			visible := credentials[:0]
			for _, credential := range credentials {
				if !internalCredentialType(credential.Type) {
					visible = append(visible, credential)
				}
			}
			checkDoctorCredentialProducts(visible, add)
		}
		if err := store.PricingReadiness(ctx); err != nil {
			add("pricing_clock", "fail", err.Error())
		} else {
			add("pricing_clock", "pass", "pricing high-water marks are coherent and not quarantined")
		}
	}
	add("provider_connectivity", "warn", "network probes skipped by read-only offline doctor; use Admin connection tests")
	report.Findings = advisor.Evaluate(doctorAdvisorInput(ctx, cfg, store))
	if failedChecks > 0 {
		return report, errors.New("doctor found one or more failed checks")
	}
	return report, nil
}

// checkDoctorAdminBootstrap exposes the durable completion marker to offline
// operators. In particular, a Kubernetes Job being Complete is not evidence
// that its intended administrator transaction committed; the marker and its
// target identity are the evidence. Older installations can legitimately have
// administrators without a marker, so that state is a warning rather than a
// fabricated success or an upgrade-blocking failure.
func checkDoctorAdminBootstrap(ctx context.Context, store *boltstore.Store, add func(string, string, string)) {
	users, err := store.ListAdminUsers(ctx)
	if err != nil {
		add("admin_bootstrap_completion", "fail", err.Error())
		return
	}
	completion, err := store.AdminBootstrapCompletion(ctx)
	if errors.Is(err, boltstore.ErrNotFound) {
		if len(users) == 0 {
			add("admin_bootstrap_completion", "pass", "bootstrap has not completed and no administrator exists")
		} else {
			add("admin_bootstrap_completion", "warn", fmt.Sprintf("%d administrator(s) exist without a bootstrap completion marker; treat this as legacy or manually created state", len(users)))
		}
		return
	}
	if err != nil {
		add("admin_bootstrap_completion", "fail", err.Error())
		return
	}
	fullAdministrators := 0
	for _, user := range users {
		if user.Role == domain.AdminRoleAdministrator {
			fullAdministrators++
		}
		if user.Username == completion.Username && user.Role == domain.AdminRoleAdministrator {
			add("admin_bootstrap_completion", "pass", fmt.Sprintf("operation_id=%s target=%s committed_at=%s", completion.OperationID, completion.Username, completion.CommittedAt.UTC().Format(time.RFC3339Nano)))
			return
		}
	}
	if fullAdministrators > 0 {
		add("admin_bootstrap_completion", "warn", fmt.Sprintf("operation_id=%s is durable but original target %q is no longer a full administrator; %d replacement full administrator(s) remain, so review the audit chain for the rotation", completion.OperationID, completion.Username, fullAdministrators))
		return
	}
	add("admin_bootstrap_completion", "fail", fmt.Sprintf("operation_id=%s is durable but no full administrator remains", completion.OperationID))
}

// checkDoctorProviderEgress validates only the static inputs the serving
// process consumes at startup. It deliberately performs no DNS lookup, TCP
// dial, CONNECT exchange, or Provider request; live reachability belongs to the
// authenticated Admin connection test.
func checkDoctorProviderEgress(ctx context.Context, store *boltstore.Store, secretVault *vault.Vault, add func(string, string, string)) {
	if secretVault == nil {
		add("provider_egress", "unverified", "Vault authentication was unavailable; proxy credentials were not decrypted")
		return
	}
	registry, err := newProviderEgressRegistry(ctx, store, secretVault)
	if err != nil {
		add("provider_egress", "fail", err.Error())
		return
	}
	defer registry.Close()
	providers, err := store.ListProviders(ctx)
	if err != nil {
		add("provider_egress", "fail", err.Error())
		return
	}
	bound := 0
	for _, item := range providers {
		if item.DeletedAt != nil || item.EgressProxyID == "" {
			continue
		}
		bound++
		if _, ok := registry.connector(item.EgressProxyID); !ok {
			add("provider_egress", "fail", fmt.Sprintf(
				"provider %q is excluded from routing: egress proxy %q is not configured", item.ID, item.EgressProxyID))
			return
		}
	}
	add("provider_egress", "pass", fmt.Sprintf(
		"%d managed proxies passed static definition and encrypted-authentication checks; %d providers are proxy-bound; network probes skipped",
		len(registry.entries), bound))
}

func doctorDataLockFailure(dataDir string, err error) string {
	switch {
	case errors.Is(err, lock.ErrAlreadyLocked), errors.Is(err, syscall.EWOULDBLOCK):
		return "data directory is locked by another Halro process or offline command; find the holder and do not delete the lock file"
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		parent := filepath.Dir(filepath.Clean(dataDir))
		return fmt.Sprintf("cannot access the data lock: data_dir %q and its parent %q must be accessible to the Halro user; initialization and publication require a writable parent, so mount a writable parent and use a child data_dir", dataDir, parent)
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOENT):
		// The lock lives in the parent, and the read-only open that produced
		// this error only happens once the directory has been initialized. So
		// "no such file" here means there is nothing to inspect yet, which is
		// the state an operator lands in when a container start failed before
		// writing anything. Saying "cannot acquire the lock" sends them
		// looking for a holder that does not exist.
		parent := filepath.Dir(filepath.Clean(dataDir))
		return fmt.Sprintf("data_dir %q has not been initialized: run `halro init --config <file>` with a writable parent %q, then re-run doctor", dataDir, parent)
	default:
		return fmt.Sprintf("cannot acquire the offline data lock for %q: %v", dataDir, err)
	}
}

func checkDoctorCertificates(cfg config.Config, add func(string, string, string)) {
	if cfg.TLS.Enabled {
		sources := make([]certificateSource, 0, len(cfg.TLS.Certificates))
		for _, entry := range cfg.TLS.Certificates {
			sources = append(sources, certificateSource{certFile: entry.CertFile, keyFile: entry.KeyFile})
		}
		bundle, err := buildCertificateBundle(sources)
		if err != nil {
			add("tls_certificates", "fail", err.Error())
		} else {
			status, detail := describeCertificateLifetimes(bundle.describe)
			add("tls_certificates", status, detail)
		}
	}
	if !cfg.Metrics.Enabled || !cfg.Metrics.TLS.Enabled {
		return
	}
	// The check's own verdict is the output here, so the holder is built
	// without a log: repeating it as a record would duplicate what doctor is
	// about to print, and doctor is not the serving process.
	holder, err := newMetricsTLSHolder(cfg.Metrics.TLS, nil)
	if err != nil {
		add("metrics_tls_certificate", "fail", err.Error())
		return
	}
	status, detail := describeCertificateLifetimes(holder.describe())
	add("metrics_tls_certificate", status, detail)
}

func describeCertificateLifetimes(descriptions []certificateDescription) (string, string) {
	if len(descriptions) == 0 {
		return "fail", "no certificate was loaded"
	}
	now := time.Now()
	status := "pass"
	parts := make([]string, 0, len(descriptions))
	for _, description := range descriptions {
		remaining := description.NotAfter.Sub(now)
		switch {
		case remaining <= 0:
			status = "fail"
			parts = append(parts, fmt.Sprintf("%s expired on %s", description.Name, description.NotAfter.UTC().Format(time.RFC3339)))
		case remaining < certificateExpiryWarning:
			if status != "fail" {
				status = "warn"
			}
			parts = append(parts, fmt.Sprintf("%s expires in %d days", description.Name, int(remaining.Hours()/24)))
		default:
			parts = append(parts, fmt.Sprintf("%s valid for %d more days", description.Name, int(remaining.Hours()/24)))
		}
	}
	return status, strings.Join(parts, "; ")
}

func validateDoctorKeySlots(ctx context.Context, cfg config.Config, store *boltstore.Store) error {
	descriptor, err := store.KeySlotDescriptor(ctx)
	if err != nil {
		return err
	}
	if !descriptor.ProductionReady() {
		return errors.New("Key Slot descriptor is not production-ready")
	}
	keyring, err := store.VaultKeyring()
	if err != nil {
		return err
	}
	if keyring.ActiveFingerprint != descriptor.MasterKeyFingerprint {
		return errors.New("Key Slot descriptor and Vault Keyring fingerprints differ")
	}
	for _, target := range []struct {
		id      string
		purpose masterkey.KeySlotPurpose
	}{
		{id: cfg.Storage.MasterKey.PrimarySlot, purpose: masterkey.KeySlotPrimary},
		{id: cfg.Storage.MasterKey.RecoverySlot, purpose: masterkey.KeySlotRecovery},
	} {
		slot, ok := keySlotByID(descriptor, target.id)
		if !ok || slot.Purpose != target.purpose || slot.State != masterkey.KeySlotActive || slot.VerifiedAt == nil {
			return fmt.Errorf("configured %s Slot is not active and verified", target.purpose)
		}
		if _, err := trustedAllowedKMSKey(cfg.Storage.MasterKey, slot); err != nil {
			return err
		}
	}
	return nil
}

func checkDoctorTopology(ctx context.Context, cfg config.Config, store *boltstore.Store, add func(string, string, string)) {
	providers, providerErr := store.ListProviders(ctx)
	deployments, deploymentErr := store.ListDeployments(ctx)
	routes, routeErr := store.ListRoutes(ctx)
	if err := errors.Join(providerErr, deploymentErr, routeErr); err != nil {
		add("topology", "fail", err.Error())
		return
	}
	providerEnabled := make(map[string]bool, len(providers))
	// An endpoint that was legal when the provider was created stops being legal
	// the moment the operator tightens allow_private_provider_endpoints, and the
	// loader then excludes that provider rather than refusing to start. That is
	// the right call — tightening a security setting must not brick the
	// instance — but it means the exclusion is silent unless doctor says it.
	endpointPolicy := providerEndpointPolicy(cfg)
	for _, item := range providers {
		if !item.Enabled || item.DeletedAt != nil {
			continue
		}
		policy := endpointPolicy
		policy.AllowedHosts = item.AllowedHosts
		if _, err := safetransport.ValidateURL(item.BaseURL, policy); err != nil {
			add("topology", "fail", fmt.Sprintf(
				"provider %q is excluded from routing: its endpoint does not satisfy the current policy: %v", item.ID, err))
			return
		}
	}
	// A binding that is switched off produces no adapter, so a route reaching it
	// is withheld from the routing candidates rather than served. Checking only
	// the provider and the deployment made that invisible here: the loader is
	// deliberately tolerant now, which is exactly why doctor has to be the place
	// the exclusion shows up.
	bindingEnabled := make(map[string]bool)
	providerByID := make(map[string]domain.ProviderInstance, len(providers))
	for _, item := range providers {
		providerEnabled[item.ID] = item.Enabled && item.DeletedAt == nil
		providerByID[item.ID] = item
		for _, binding := range item.EffectiveProfileBindings() {
			bindingEnabled[item.ID+"\x00"+binding.ID] = binding.Enabled
		}
	}
	deploymentBinding := make(map[string]string, len(deployments))
	deploymentByID := make(map[string]domain.Deployment, len(deployments))
	for _, item := range deployments {
		deploymentByID[item.ID] = item
	}
	deploymentEnabled := make(map[string]bool, len(deployments))
	pricingSelectedAt := time.Now().UTC()
	for _, item := range deployments {
		bindingID := item.BindingID
		if bindingID == "" {
			bindingID = domain.DefaultProviderProfileBindingID(item.ProviderID, item.ProfileID)
		}
		deploymentBinding[item.ID] = bindingID
		deploymentEnabled[item.ID] = item.Enabled && item.DeletedAt == nil && providerEnabled[item.ProviderID]
		if item.Enabled && item.DeletedAt == nil {
			price, err := store.SelectDeploymentPriceVersion(ctx, item.ID, pricingSelectedAt)
			if err != nil {
				add("pricing_readiness", "fail", fmt.Sprintf("enabled deployment %q has no effective versioned price: %v", item.ID, err))
				return
			}
			// A price that bills by time of day needs its provider's zone at
			// request time. Losing it does not stop billing — the attempt is
			// charged at the dearest rung instead — so nothing else would
			// report it, and the deployment would quietly over-bill until
			// someone reconciled an invoice.
			if price.Schedule != nil {
				if _, zoneErr := time.LoadLocation(price.Schedule.Timezone); zoneErr != nil {
					add("pricing_schedule_zone", "fail", fmt.Sprintf("deployment %q prices by time of day in %q, which this binary cannot resolve; attempts are being billed at the dearest rate", item.ID, price.Schedule.Timezone))
					return
				}
			}
		}
	}
	add("pricing_readiness", "pass", "all enabled deployments have an effective versioned price")
	add("pricing_schedule_zone", "pass", "every time-of-day price schedule resolves its provider timezone")
	checkDoctorCapabilityDrift(providers, deployments, add)
	active := 0
	for _, item := range routes {
		if !item.Enabled || item.DeletedAt != nil {
			continue
		}
		active++
		if !deploymentEnabled[item.DeploymentID] {
			add("topology", "fail", "an enabled route references an unavailable deployment or provider")
			return
		}
		deployment, ok := deploymentByID[item.DeploymentID]
		if !ok {
			add("topology", "fail", fmt.Sprintf("route %q references a deployment that does not exist", item.ID))
			return
		}
		if !bindingEnabled[deployment.ProviderID+"\x00"+deploymentBinding[item.DeploymentID]] {
			add("topology", "fail", fmt.Sprintf(
				"route %q is withheld: deployment %q uses capability interface %q, which is switched off on provider %q",
				item.ID, deployment.ID, deploymentBinding[item.DeploymentID], deployment.ProviderID))
			return
		}
	}
	detail := fmt.Sprintf("%d active routes; all references are available", active)
	add("topology", "pass", detail)
	// An admin mutation is durable together with its audit record, and delivery
	// happens afterwards. A backlog here is the audit log refusing appends, not
	// a cosmetic lag: mutations are still being accepted while their records
	// pile up undelivered.
	if pending, err := store.PendingAdminAuditIntentCount(ctx); err != nil {
		add("admin_audit_backlog", "fail", err.Error())
	} else if pending > 0 {
		add("admin_audit_backlog", "warn", fmt.Sprintf("%d admin mutations are durable with audit records not yet in the log", pending))
	} else {
		add("admin_audit_backlog", "pass", "no administrator audit intents await delivery; run `halro audit verify` to authenticate the chain and checkpoint")
	}
}

// inspectLedgerChain authenticates the Ledger chain and reconciles it against
// the trusted checkpoint, which is the check doctor was documented to perform
// and did not: it scanned the WAL without a key, so a file whose frames had
// been rewritten by anyone holding the data directory reported "pass". doctor
// has already unlocked the Master Key by this point, so the only thing that was
// missing is the call.
func inspectLedgerChain(store *boltstore.Store, secretVault *vault.Vault, masterKey []byte, path string) (string, string) {
	ledgerKey, err := loadLedgerHMACKey(store, secretVault, masterKey)
	if err != nil {
		return "unverified", "ledger chain key is unavailable: " + err.Error()
	}
	defer clear(ledgerKey)
	// Sealed generations first. Verifying only the active file would report a
	// clean chain after every roll while checking almost none of the ledger —
	// and right after a roll, none of it at all.
	sealed, err := ledger.VerifySegments(filepath.Dir(path), ledgerKey, 0)
	if err != nil {
		return "fail", "ledger chain verification failed: " + err.Error()
	}
	report, partial, err := ledger.VerifyChain(path, ledgerKey)
	if err != nil {
		return "fail", "ledger chain verification failed: " + err.Error()
	}
	for _, segment := range sealed {
		report.SealedGenerations++
		report.SealedAuthenticated += segment.Authenticated
		report.ChecksumOnly += segment.ChecksumOnly
	}
	if partial {
		return "unverified", "ledger has a partial tail; start Halro to repair it before verifying"
	}
	checkpoint, err := store.LedgerChainCheckpoint()
	if err != nil {
		return "unverified", "ledger chain checkpoint is unavailable: " + err.Error()
	}
	// The offset is only comparable inside one generation: a roll leaves the
	// sequence and the chain head where they were and moves the head into a
	// fresh file at offset zero.
	if checkpoint.Sequence > report.ChainSequence || checkpoint.Generation > report.Head.Generation {
		return "fail", "ledger chain does not match its trusted checkpoint"
	}
	if checkpoint.Sequence == report.ChainSequence &&
		(checkpoint.Hash != report.ChainHash ||
			(checkpoint.Generation == report.Head.Generation && checkpoint.Offset != report.ChainOffset)) {
		return "fail", "ledger chain does not match its trusted checkpoint"
	}
	if !report.ChainVerified {
		if checkpoint.Sequence > 0 {
			return "fail", "ledger chain does not match its trusted checkpoint"
		}
		return "unverified", fmt.Sprintf("no authenticated frames yet (%d checksum-only)", report.ChecksumOnly)
	}
	if report.SealedGenerations > 0 {
		return "pass", fmt.Sprintf("chain authenticated (%d frames across %d sealed generations, %d in the active one, %d checksum-only)",
			report.SealedAuthenticated+report.Authenticated, report.SealedGenerations,
			report.Authenticated, report.ChecksumOnly)
	}
	return "pass", fmt.Sprintf("chain authenticated (%d frames, %d checksum-only)", report.Authenticated, report.ChecksumOnly)
}

// checkDoctorCapabilityDrift reports deployments whose stored capability
// snapshot no longer matches the running profile or the catalog. The registry
// already refuses to route them; doctor is where an operator finds out why
// without having to read a start-up failure.
func checkDoctorCapabilityDrift(providers []domain.ProviderInstance, deployments []domain.Deployment, add func(string, string, string)) {
	instances := make(map[string]domain.ProviderInstance, len(providers))
	for _, item := range providers {
		instances[item.ID] = item
	}
	drifted, review := 0, 0
	for _, deployment := range deployments {
		if deployment.DeletedAt != nil {
			continue
		}
		instance, ok := instances[deployment.ProviderID]
		if !ok {
			continue
		}
		binding, bound := instance.ProfileBinding(deployment.BindingID)
		if !bound {
			binding = domain.ProviderProfileBinding{ProfileID: deployment.ProfileID, Capabilities: instance.Capabilities}
		}
		switch evaluateCapabilityReview(deployment, binding, instance.Type) {
		case domain.CapabilityReviewDrifted:
			drifted++
		case domain.CapabilityReviewAvailable:
			review++
		}
	}
	switch {
	case drifted > 0:
		// Named as a count rather than a list: deployment IDs are the kind of
		// specific object that belongs in audit and controlled logs.
		add("capability_drift", "fail", fmt.Sprintf(
			"%d deployment(s) claim capabilities their profile or the catalog no longer supports and will not serve; review and retest them (%d more have capabilities available for review)",
			drifted, review))
	case review > 0:
		add("capability_drift", "warn", fmt.Sprintf(
			"%d deployment(s) have catalog capabilities available for review; they keep serving what they already declare", review))
	default:
		add("capability_drift", "pass", "every deployment matches its capability snapshot")
	}
}

// checkDoctorCredentialProducts reports credentials whose stored product
// identity contradicts the endpoint they are bound to.
//
// This exists because of a defect this build shipped. A credential stores an
// Access Surface, which is what says which upstream product it belongs to, and
// until the Offering model landed the console never sent one: the server filled
// it in from the provider type's default profile. For every vendor with one
// product that was right. For BigModel it was not — mainland and global are
// separate products with separate balances and different capability sets — so a
// key bound to api.z.ai was sealed to the mainland surface and its connections
// declared embeddings the global endpoint does not serve.
//
// Reported, never repaired. Re-pointing the surface would silently change what
// the connections built on it claim to do, and narrowing a capability takes a
// deployment out of service until it is retested; that is the operator's call,
// and the runbook is docs/prd/provider-offering-subscription-access-plan.zh-CN.md
// §8.3. An endpoint the tables do not recognise says nothing at all — fronting
// an upstream with a proxy is ordinary — so only a host recognised as belonging
// to a *different* surface of the same provider type is a finding.
func checkDoctorCredentialProducts(credentials []domain.Credential, add func(string, string, string)) {
	mismatched := 0
	for _, credential := range credentials {
		// The endpoint a credential is sealed to is its audience with the
		// provider type appended, which is the same value the Admin listing
		// shows as bound_base_url.
		endpoint := credentialOrigin(credential.Audience, credential.Type)
		surface, surfaceKnown := domain.SurfaceForEndpoint(credential.Type, endpoint)
		if surfaceKnown && surface != credential.AccessSurface {
			mismatched++
			continue
		}
		identity, identityKnown := domain.IdentityForSurface(credential.AccessSurface)
		region, regionKnown := domain.RegionForProviderEndpoint(credential.Type, endpoint)
		if !identityKnown || !regionKnown || identity.Region == domain.RegionNone || region == identity.Region {
			continue
		}
		mismatched++
	}
	if mismatched > 0 {
		// A count and not a list, like capability_drift above: credential
		// identifiers are the kind of specific object that belongs in the audit
		// trail rather than in a health report.
		//
		// "fail" and not "warn", at the same bar capability_drift uses: some
		// deployment will not serve. A connection on the mainland surface bound
		// to the global host declares embeddings that endpoint does not have, and
		// those requests fail upstream after the budget is reserved. It does mean
		// an upgrade gate that ran green before this check existed can go red on
		// data it already held — which is the check working, not a regression.
		add("credential_product", "fail", fmt.Sprintf(
			"%d credential(s) are sealed to one upstream product and bound to another product's endpoint;"+
				" their connections carry the wrong capability set and must be recreated on the right"+
				" product rather than re-pointed", mismatched))
		return
	}
	add("credential_product", "pass", "every credential's endpoint agrees with the product it is sealed to")
}
