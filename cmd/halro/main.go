package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	// Embeds the IANA database so zone resolution is a property of this binary
	// rather than of whatever the host happens to ship. Daily budget periods are
	// derived from these rules; nodes disagreeing on them would place the same
	// instant in different periods without anything surfacing the divergence.
	_ "time/tzdata"

	"github.com/akz142857/Halro/configs"
	"github.com/akz142857/Halro/internal/app"
	backuppkg "github.com/akz142857/Halro/internal/backup"
	"github.com/akz142857/Halro/internal/bearercred"
	"github.com/akz142857/Halro/internal/buildinfo"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/diagnostics"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/hostsecurity"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/logging"
	"github.com/akz142857/Halro/internal/masterkey"
	"github.com/akz142857/Halro/internal/replication"
	"github.com/akz142857/Halro/internal/safelog"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	storelock "github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/timezone"
	"github.com/akz142857/Halro/internal/usage"
)

func main() {
	logger := logging.Bootstrap()
	if err := run(os.Args[1:], logger); err != nil && !errors.Is(err, flag.ErrHelp) {
		// A command that already laid out why it refused sets the exit status
		// without a second, flatter copy of the same thing.
		if !errors.Is(err, errSilentRefusal) {
			reportCommandFailure(os.Stderr, err)
		}
		os.Exit(1)
	}
}

// reportCommandFailure writes the exit reason for someone at a terminal. A
// running instance keeps its structured logs, but this is the command's verdict
// — and config validation reports every problem it found in one error, so
// routing it through the JSON handler flattened twenty findings into a single
// line of escaped newlines. That threw away the one thing the validator does
// unusually well.
//
// Redaction still applies: it came free with the logger, and an error can quote
// a value from the configuration it was reading.
func reportCommandFailure(out io.Writer, err error) {
	// A retired configuration key is laid out rather than flattened: the whole
	// point of the retirement table is that the operator reads which key
	// replaced theirs and why, which one line per finding cannot carry.
	var retired *config.RetiredKeyError
	if errors.As(err, &retired) {
		reportRetiredKeys(out, retired)
		return
	}
	problems := strings.Split(strings.TrimSpace(safelog.Redact(err.Error())), "\n")
	if len(problems) == 1 {
		fmt.Fprintf(out, "halro: %s\n", problems[0])
		return
	}
	fmt.Fprintf(out, "halro: %d problems found:\n", len(problems))
	for _, problem := range problems {
		fmt.Fprintf(out, "  - %s\n", strings.TrimSpace(problem))
	}
}

func reportRetiredKeys(out io.Writer, retired *config.RetiredKeyError) {
	if len(retired.Found) == 1 {
		fmt.Fprintln(out, "halro: the configuration holds a retired key:")
	} else {
		fmt.Fprintf(out, "halro: the configuration holds %d retired keys:\n", len(retired.Found))
	}
	for _, found := range retired.Found {
		if found.ReplacedBy == "" {
			fmt.Fprintf(out, "  - %s was removed: %s\n", found.Path, safelog.Redact(found.Why))
		} else {
			fmt.Fprintf(out, "  - %s is now %s: %s\n", found.Path, found.ReplacedBy, safelog.Redact(found.Why))
		}
		if found.Judgement != "" {
			fmt.Fprintf(out, "    decide this one by hand — %s\n", safelog.Redact(found.Judgement))
		}
	}
	fmt.Fprintf(out, "%s\n", retired.Remedy())
}

const adminPasswordInputLimit = 1024

// readPasswordInput reads exactly one bounded password source. A file-backed
// invocation never probes stdin, which keeps unattended Jobs from hanging.
// Only a conventional final line ending is removed; spaces are password data.
func readPasswordInput(input io.Reader, passwordFile string) ([]byte, error) {
	var reader io.Reader = input
	var file *os.File
	if passwordFile != "" {
		if !filepath.IsAbs(passwordFile) {
			return nil, errors.New("--password-file must be an absolute path")
		}
		opened, err := os.Open(passwordFile)
		if err != nil {
			return nil, errors.New("administrator password file is not readable")
		}
		file = opened
		defer file.Close()
		reader = file
	}
	payload, err := io.ReadAll(io.LimitReader(reader, adminPasswordInputLimit+3))
	if err != nil {
		clear(payload)
		if passwordFile != "" {
			return nil, errors.New("administrator password file is not readable")
		}
		return nil, errors.New("administrator password could not be read from stdin")
	}
	if passwordFile == "" {
		// Preserve the historical stdin contract for interactive callers and
		// pipelines. File input is deliberately stricter so an accidentally
		// multi-line projected Secret cannot silently change meaning.
		payload = bytes.TrimRight(payload, "\r\n")
	} else if len(payload) >= 2 && payload[len(payload)-2] == '\r' && payload[len(payload)-1] == '\n' {
		payload = payload[:len(payload)-2]
	} else if len(payload) >= 1 && payload[len(payload)-1] == '\n' {
		payload = payload[:len(payload)-1]
	}
	if len(payload) > adminPasswordInputLimit {
		clear(payload)
		return nil, errors.New("administrator password exceeds 1024 bytes")
	}
	if len(payload) == 0 {
		return nil, errors.New("administrator password is empty")
	}
	return payload, nil
}

// versionReport extends the build stamp with the time zone rules this process
// resolves against. Both belong to the same question — "which artefact is this
// node running" — and tzdata drift between nodes is otherwise invisible.
func versionReport() map[string]any {
	report := map[string]any{"build": buildinfo.Current()}
	database, err := timezone.Describe()
	if err != nil {
		report["tzdata"] = map[string]string{"error": err.Error()}
		return report
	}
	report["tzdata"] = database
	return report
}

// printMasterKeyCustodyNotice is the one moment this can usefully be said. The
// key was just created, it is not in the encrypted backups, and losing it makes
// every stored provider credential permanently unrecoverable — but until now
// the first run said nothing about it at all, and the place that explains it
// properly is a document the operator has no reason to open yet. The risk
// window opens in the first minute; the warning belongs there.
func printMasterKeyCustodyNotice(out io.Writer, cfg config.Config) {
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeFile {
		return
	}
	location := cfg.Storage.MasterKey.File
	if absolute, err := filepath.Abs(location); err == nil {
		location = absolute
	}
	fmt.Fprintf(out, `
  Master key created at %s (permissions 0600).

  Every provider credential is encrypted with it. Encrypted backups do NOT
  contain it, by design, so a backup alone cannot restore this instance.
  Keep a durable copy outside the work, configuration and data directories. If it
  is lost, the credentials it protects cannot be recovered by any means.

  See docs/guides/backup-restore.md.

`, location)
}

var (
	initializeCommand      = app.Initialize
	verifyRecoveryCommand  = app.VerifyRecoverySlot
	rotateKMSCommand       = app.RotateKMSMasterKey
	rewrapKMSCommand       = app.RewrapKMSKey
	revokeKMSCommand       = app.RevokeKMSKeySlot
	inspectKMSSlotsCommand = app.InspectKMSKeySlots
	doctorCommand          = app.DoctorWithOptions
	restoreBackupCommand   = app.RestoreBackupWithOptions
	hardenRuntimeCommand   = hostsecurity.Harden
)

const recoveryNextStepMessage = "Recovery Slot verified and audited; rewrap and verify a replacement Primary first, then revoke temporary AWS recovery authorization before cold start."

type commandDescriptor struct {
	name        string
	synopsis    string
	description string
}

const configSynopsis = "halro config <check|migrate> [--config <path>] | halro config reference"

var topLevelCommands = []commandDescriptor{
	{"start", "halro start [--config <path>]", "start the Gateway and Admin services"},
	{"init", "halro init [--config <path>] [--if-needed | --recovery-key-file <path>]", "initialize an offline data directory"},
	{"bootstrap", "halro bootstrap [flags]", "bootstrap the first provider, route, project, and Gateway key"},
	{"admin", "halro admin <bootstrap|reset-password|reset-mfa|setup-token> [flags]", "manage administrator access offline"},
	{"key", "halro key <create|disable|rotate|rewrap|recover|slot|migrate|recover-device> [flags]", "manage API and Master Key state"},
	{"backup", "halro backup <create|verify|restore> [flags]", "create, verify, or restore encrypted backups"},
	{"restore", "halro restore [flags]", "restore an encrypted backup (legacy alias)"},
	{"pricing", "halro pricing <migrate|recover-clock> [flags]", "migrate pricing or recover a reviewed clock quarantine offline"},
	{"usage", "halro usage <compact|verify|prune|rebuild-summary> [flags]", "maintain durable usage data"},
	{"ledger", "halro ledger <verify|seal> [flags]", "verify or seal the accounting Ledger"},
	{"route", "halro route <suspensions|clear-suspension> [flags]", "inspect or clear durable route suspensions"},
	{"audit", "halro audit <verify|verify-anchor> [flags]", "verify the Audit chain and anchors"},
	{"metrics", "halro metrics <token|rotate|revoke|list|verify-audit> [flags]", "manage metrics credentials and audit state"},
	{"ha-status", "halro ha-status <rotate|revoke|list|verify-audit> [flags]", "manage machine-only HA status credentials"},
	{"stats", "halro stats [--config <path>] [--interval <duration>]", "summarize the running durable write path"},
	{"doctor", "halro doctor [flags]", "run read-only offline diagnostics"},
	{"serve", "halro serve [flags]", "serve a prepared data directory"},
	{"healthcheck", "halro healthcheck [flags]", "check loopback readiness"},
	{"config", configSynopsis, "validate or migrate configuration, or print the annotated reference"},
	{"cluster", "halro cluster <establish|seed-approve|seed-install|status|migrate-transitions|verify-transition-snapshot|verify-seed-approval-snapshot|verify-member-seed-origin|verify-seed-source-origin|promote|stepdown|report-backup|maintenance|leave> [flags]", "seed, inspect, migrate and verify HA transition evidence, promote, hand off, maintain, report backup evidence, or leave an authenticated HA member"},
	{"version", "halro version", "print build and time-zone database identity"},
}

func topLevelHelp(command string) (string, error) {
	if command != "" {
		for _, descriptor := range topLevelCommands {
			if descriptor.name == command {
				return fmt.Sprintf("Usage: %s\n\n%s.\n", descriptor.synopsis, descriptor.description), nil
			}
		}
		return "", fmt.Errorf("unknown help topic %q", command)
	}
	var output strings.Builder
	output.WriteString("Usage: halro <command> [options]\n\nCommands:\n")
	for _, descriptor := range topLevelCommands {
		fmt.Fprintf(&output, "  %-13s %s\n", descriptor.name, descriptor.description)
	}
	output.WriteString("\nRun 'halro help <command>' for a command synopsis.\n")
	return output.String(), nil
}

func run(arguments []string, logger *slog.Logger) error {
	if len(arguments) == 0 {
		help, _ := topLevelHelp("")
		return errors.New(strings.TrimSpace(help))
	}
	if arguments[0] == "--help" || arguments[0] == "-h" || arguments[0] == "help" {
		topic := ""
		if arguments[0] == "help" && len(arguments) > 1 {
			topic = arguments[1]
		}
		if (arguments[0] == "--help" || arguments[0] == "-h") && len(arguments) > 1 || len(arguments) > 2 {
			return errors.New("usage: halro help [command]")
		}
		help, err := topLevelHelp(topic)
		if err != nil {
			return err
		}
		fmt.Fprint(os.Stdout, help)
		return nil
	}
	switch arguments[0] {
	case "cluster":
		if len(arguments) < 2 {
			return errors.New("usage: halro cluster <establish|seed-approve|seed-install|status|migrate-transitions|verify-transition-snapshot|verify-seed-approval-snapshot|verify-member-seed-origin|verify-seed-source-origin|promote|stepdown|report-backup|maintenance|leave> [flags]")
		}
		switch arguments[1] {
		case "establish":
			flags := flag.NewFlagSet("cluster establish", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			roleValue := flags.String("role", "", "initial role: primary or replica")
			incarnation := flags.String("incarnation", "", "shared cluster incarnation")
			term := flags.Uint64("term", 1, "initial positive term")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if *incarnation == "" {
				return errors.New("cluster establish requires --incarnation")
			}
			if replication.Role(*roleValue) == replication.RoleReplica {
				return errors.New("Replica establishment requires cluster seed-install so the approved staging snapshot is verified")
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			if err := app.EstablishMemberState(context.Background(), cfg, replication.Role(*roleValue), *incarnation, *term); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "Established %s member %s in cluster %s incarnation %s at term %d\n",
				*roleValue, cfg.Replication.NodeID, cfg.Replication.ClusterID, *incarnation, *term)
			return nil
		case "seed-approve":
			flags := flag.NewFlagSet("cluster seed-approve", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "source Primary configuration file")
			target := flags.String("target", "", "configured target Replica node ID")
			output := flags.String("output", "", "absolute output path for the approved seed manifest")
			username := flags.String("username", "admin", "local administrator username")
			passwordFile := flags.String("password-file", "", "absolute path to the administrator password; otherwise read stdin")
			totpFile := flags.String("totp-file", "", "absolute path to a current TOTP code when MFA is active")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			password, err := readPasswordInput(os.Stdin, *passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			var totpCode string
			if *totpFile != "" {
				if !filepath.IsAbs(*totpFile) {
					return errors.New("--totp-file must be an absolute path")
				}
				payload, readErr := os.ReadFile(*totpFile)
				if readErr != nil {
					return readErr
				}
				totpCode = strings.TrimSpace(string(payload))
				clear(payload)
			}
			manifest, err := app.CreateSeedManifest(context.Background(), cfg, *target, *output, *username, password, totpCode)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(manifest)
		case "seed-install":
			flags := flag.NewFlagSet("cluster seed-install", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "target Replica configuration file")
			staging := flags.String("staging", "", "absolute sibling staging data directory")
			manifestPath := flags.String("manifest", "", "absolute approved seed manifest path")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			state, err := app.InstallSeedSnapshot(context.Background(), cfg, *staging, *manifestPath)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"cluster_id": state.ClusterID, "incarnation": state.Incarnation, "node_id": state.NodeID,
				"role": state.Role, "term": state.Term, "applied_index": state.AppliedIndex,
			})
		case "status":
			flags := flag.NewFlagSet("cluster status", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			state, err := app.ClusterStatus(context.Background(), cfg)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"cluster_id": state.ClusterID, "incarnation": state.Incarnation, "node_id": state.NodeID,
				"state_version": state.Version, "transition_journal_id": state.Transition.JournalID,
				"role": state.Role, "term": state.Term, "promised_term": state.PromisedTerm,
				"durable_index": state.DurableIndex, "confirmed_index": state.ConfirmedIndex,
				"applied_index": state.AppliedIndex, "projection": state.Projection, "peers": state.Peers,
			})
		case "verify-transition-snapshot":
			flags := flag.NewFlagSet("cluster verify-transition-snapshot", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration matching the frozen member")
			snapshotDir := flags.String("snapshot-dir", "", "clean absolute path to a frozen member data directory")
			archiveReadbackDir := flags.String("archive-readback-dir", "", "separately retrieved frozen member data directory to re-authenticate and compare with --snapshot-dir")
			afterJournalID := flags.String("after-journal-id", "", "journal ID of an exact committed cursor for a bounded tail read")
			afterSequence := flags.Uint64("after-sequence", 0, "committed sequence of the exact tail cursor")
			afterDigest := flags.String("after-digest", "", "digest of the exact tail cursor")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("cluster verify-transition-snapshot takes no positional arguments")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			if *archiveReadbackDir != "" {
				if *afterJournalID != "" || *afterSequence != 0 || *afterDigest != "" {
					return errors.New("archive readback cannot be combined with a bounded tail read")
				}
				report, err := app.VerifyMemberTransitionSnapshotReadback(context.Background(), cfg, *snapshotDir, *archiveReadbackDir)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(report)
			}
			if *afterJournalID != "" || *afterSequence != 0 || *afterDigest != "" {
				if *afterJournalID == "" || *afterDigest == "" {
					return errors.New("tail read requires --after-journal-id and --after-digest")
				}
				report, page, err := app.ReadMemberTransitionSnapshotPage(context.Background(), cfg, *snapshotDir,
					replication.DurableTransitionCursor{JournalID: *afterJournalID, Sequence: *afterSequence, Digest: *afterDigest})
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(struct {
					Snapshot replication.TransitionSnapshotReport `json:"snapshot"`
					Page     replication.DurableTransitionPage    `json:"page"`
				}{Snapshot: report, Page: page})
			}
			report, err := app.VerifyMemberTransitionSnapshot(context.Background(), cfg, *snapshotDir)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "verify-seed-approval-snapshot":
			flags := flag.NewFlagSet("cluster verify-seed-approval-snapshot", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration matching the approved seed target")
			approvedFiles := flags.String("approved-files-dir", "", "clean absolute path to the frozen approved files")
			manifestPath := flags.String("manifest", "", "clean absolute path to the approved seed manifest")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("cluster verify-seed-approval-snapshot takes no positional arguments")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			report, err := app.VerifySeedApprovalSnapshot(context.Background(), cfg, *approvedFiles, *manifestPath)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "verify-member-seed-origin":
			flags := flag.NewFlagSet("cluster verify-member-seed-origin", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration matching the frozen replacement member")
			snapshotDir := flags.String("snapshot-dir", "", "clean absolute path to the frozen replacement member data directory")
			approvedFiles := flags.String("approved-files-dir", "", "clean absolute path to the frozen approved seed files")
			manifestPath := flags.String("manifest", "", "clean absolute path to the approved seed manifest")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("cluster verify-member-seed-origin takes no positional arguments")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			report, err := app.VerifyMemberSeedOrigin(context.Background(), cfg, *snapshotDir, *approvedFiles, *manifestPath)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "verify-seed-source-origin":
			flags := flag.NewFlagSet("cluster verify-seed-source-origin", flag.ContinueOnError)
			sourceConfigPath := flags.String("source-config", "", "configuration matching the frozen source Primary")
			sourceSnapshot := flags.String("source-snapshot-dir", "", "clean absolute path to the frozen source Primary data directory")
			targetConfigPath := flags.String("target-config", "", "configuration matching the approved seed target")
			approvedFiles := flags.String("approved-files-dir", "", "clean absolute path to the frozen approved seed files")
			manifestPath := flags.String("manifest", "", "clean absolute path to the approved seed manifest")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("cluster verify-seed-source-origin takes no positional arguments")
			}
			sourceCfg, err := config.Load(*sourceConfigPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			targetCfg, err := config.Load(*targetConfigPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			report, err := app.VerifySourceSeedOrigin(context.Background(), sourceCfg, *sourceSnapshot,
				targetCfg, *approvedFiles, *manifestPath)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "migrate-transitions":
			flags := flag.NewFlagSet("cluster migrate-transitions", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration for the stopped member")
			expectIncarnation := flags.String("expect-incarnation", "", "authenticated incarnation inspected before stopping")
			expectRole := flags.String("expect-role", "", "authenticated role: primary or replica")
			expectTerm := flags.Uint64("expect-term", 0, "authenticated local term")
			expectPromised := flags.Uint64("expect-promised-term", 0, "authenticated promised term")
			expectDurable := flags.Uint64("expect-durable-index", 0, "authenticated durable index")
			expectConfirmed := flags.Uint64("expect-confirmed-index", 0, "authenticated confirmed index")
			expectApplied := flags.Uint64("expect-applied-index", 0, "authenticated applied index")
			username := flags.String("username", "admin", "local administrator username")
			passwordFile := flags.String("password-file", "", "absolute path to administrator password; otherwise read stdin")
			totpFile := flags.String("totp-file", "", "absolute path to current TOTP code when MFA is active")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("cluster migrate-transitions takes no positional arguments")
			}
			expectedIndexes := map[string]bool{}
			flags.Visit(func(current *flag.Flag) {
				expectedIndexes[current.Name] = true
			})
			for _, name := range []string{"expect-durable-index", "expect-confirmed-index", "expect-applied-index"} {
				if !expectedIndexes[name] {
					return fmt.Errorf("cluster migrate-transitions requires an explicit --%s, including when it is zero", name)
				}
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			password, err := readPasswordInput(os.Stdin, *passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			var totpCode string
			if *totpFile != "" {
				if !filepath.IsAbs(*totpFile) {
					return errors.New("--totp-file must be an absolute path")
				}
				payload, readErr := os.ReadFile(*totpFile)
				if readErr != nil {
					return readErr
				}
				totpCode = strings.TrimSpace(string(payload))
				clear(payload)
			}
			state, err := app.MigrateMemberTransitionJournal(context.Background(), cfg, app.TransitionMigrationOptions{
				ExpectedIncarnation: *expectIncarnation, ExpectedRole: replication.Role(*expectRole),
				ExpectedTerm: *expectTerm, ExpectedPromised: *expectPromised,
				ExpectedDurable: *expectDurable, ExpectedConfirmed: *expectConfirmed, ExpectedApplied: *expectApplied,
				Username: *username, Password: password, TOTPCode: totpCode,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"cluster_id": state.ClusterID, "incarnation": state.Incarnation, "node_id": state.NodeID,
				"state_version": state.Version, "transition_journal_id": state.Transition.JournalID,
				"baseline_sequence": state.Transition.Sequence, "role": state.Role, "term": state.Term,
				"promised_term": state.PromisedTerm, "applied_index": state.AppliedIndex,
			})
		case "promote":
			flags := flag.NewFlagSet("cluster promote", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			expectTerm := flags.Uint64("expect-term", 0, "authenticated local term inspected by the operator")
			expectIndex := flags.Uint64("expect-index", 0, "authenticated local applied index inspected by the operator")
			oldPrimary := flags.String("old-primary", "", "node ID of the fenced former Primary")
			fencedBy := flags.String("old-primary-fenced-by", "", "pod-deleted-pvc-retained or node-isolated")
			self := flags.Bool("self", false, "re-establish this stopped Primary in a newer term")
			noPeerPromise := flags.Bool("no-peer-promise", false, "allow an unavailable two-member cluster to remain unable to confirm writes")
			username := flags.String("username", "admin", "local administrator username")
			passwordFile := flags.String("password-file", "", "absolute path to the administrator password; otherwise read stdin")
			totpFile := flags.String("totp-file", "", "absolute path to a current TOTP code when MFA is active")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			if *self {
				if *oldPrimary == "" {
					*oldPrimary = cfg.Replication.NodeID
				}
				if *fencedBy == "" {
					*fencedBy = replication.FenceSelfStopped
				}
			}
			password, err := readPasswordInput(os.Stdin, *passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			var totpCode string
			if *totpFile != "" {
				if !filepath.IsAbs(*totpFile) {
					return errors.New("--totp-file must be an absolute path")
				}
				payload, readErr := os.ReadFile(*totpFile)
				if readErr != nil {
					return readErr
				}
				totpCode = strings.TrimSpace(string(payload))
				clear(payload)
			}
			result, err := app.PromoteMember(context.Background(), cfg, app.PromoteMemberOptions{
				ExpectedTerm: *expectTerm, ExpectedAppliedIndex: *expectIndex,
				OldPrimaryNodeID: *oldPrimary, FencedBy: *fencedBy, NoPeerPromise: *noPeerPromise,
				Self: *self, Username: *username, Password: password, TOTPCode: totpCode,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"cluster_id": result.State.ClusterID, "incarnation": result.State.Incarnation,
				"node_id": result.State.NodeID, "role": result.State.Role, "term": result.State.Term,
				"promised_term": result.State.PromisedTerm, "applied_index": result.State.AppliedIndex,
				"peer_promises": result.Promises,
			})
		case "stepdown":
			flags := flag.NewFlagSet("cluster stepdown", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file for the stopped target Replica")
			to := flags.String("to", "", "target Replica node ID; must match this config")
			from := flags.String("from", "", "current Primary node ID")
			expectTerm := flags.Uint64("expect-term", 0, "authenticated target term inspected by the operator")
			expectIndex := flags.Uint64("expect-index", 0, "authenticated target applied index inspected by the operator")
			username := flags.String("username", "admin", "local administrator username")
			passwordFile := flags.String("password-file", "", "absolute path to the administrator password; otherwise read stdin")
			totpFile := flags.String("totp-file", "", "absolute path to a current TOTP code when MFA is active")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			password, err := readPasswordInput(os.Stdin, *passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			var totpCode string
			if *totpFile != "" {
				if !filepath.IsAbs(*totpFile) {
					return errors.New("--totp-file must be an absolute path")
				}
				payload, readErr := os.ReadFile(*totpFile)
				if readErr != nil {
					return readErr
				}
				totpCode = strings.TrimSpace(string(payload))
				clear(payload)
			}
			result, err := app.StepdownMember(context.Background(), cfg, *to, app.PromoteMemberOptions{
				ExpectedTerm: *expectTerm, ExpectedAppliedIndex: *expectIndex, OldPrimaryNodeID: *from,
				Username: *username, Password: password, TOTPCode: totpCode,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"from_node": *from, "to_node": result.State.NodeID, "term": result.State.Term,
				"applied_index": result.State.AppliedIndex, "peer_promises": result.Promises,
			})
		case "report-backup":
			flags := flag.NewFlagSet("cluster report-backup", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			backupPath := flags.String("file", "", "encrypted Replica backup file")
			keyPath := flags.String("key-file", "", "32-byte backup key file with mode 0600")
			username := flags.String("username", "admin", "local administrator username")
			passwordFile := flags.String("password-file", "", "absolute path to the administrator password; otherwise read stdin")
			totpFile := flags.String("totp-file", "", "absolute path to a current TOTP code when MFA is active")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if *backupPath == "" || *keyPath == "" {
				return errors.New("cluster report-backup requires --file and --key-file")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			key, err := backuppkg.LoadKeyFile(*keyPath)
			if err != nil {
				return err
			}
			defer clear(key)
			password, err := readPasswordInput(os.Stdin, *passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			var totpCode string
			if *totpFile != "" {
				if !filepath.IsAbs(*totpFile) {
					return errors.New("--totp-file must be an absolute path")
				}
				payload, readErr := os.ReadFile(*totpFile)
				if readErr != nil {
					return readErr
				}
				totpCode = strings.TrimSpace(string(payload))
				clear(payload)
			}
			manifest, err := app.ReportReplicaBackup(context.Background(), cfg, *backupPath, key, *username, password, totpCode)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"backup_id": manifest.BackupID, "source_node_id": manifest.SourceNodeID,
				"applied_index": manifest.AppliedIndex, "status": "reported",
			})
		case "maintenance":
			if len(arguments) < 3 || (arguments[2] != "on" && arguments[2] != "off") {
				return errors.New("usage: halro cluster maintenance <on|off> [--config <path>]")
			}
			enabled := arguments[2] == "on"
			flags := flag.NewFlagSet("cluster maintenance "+arguments[2], flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			if err := flags.Parse(arguments[3:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := app.SetMemberMaintenance(context.Background(), cfg, enabled); err != nil {
				return err
			}
			state := "disabled"
			if enabled {
				state = "enabled"
			}
			fmt.Fprintf(os.Stdout, "Replica maintenance mode %s\n", state)
			return nil
		case "leave":
			flags := flag.NewFlagSet("cluster leave", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			confirm := flags.String("confirm", "", "exact cluster_id/node_id confirmation")
			username := flags.String("username", "admin", "local administrator username")
			passwordFile := flags.String("password-file", "", "absolute path to the administrator password; otherwise read stdin")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
			if err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			password, err := readPasswordInput(os.Stdin, *passwordFile)
			if err != nil {
				return err
			}
			defer clear(password)
			if err := app.LeaveMember(context.Background(), cfg, *confirm, *username, password); err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, "Cluster membership removed; delete replication configuration before starting Standalone")
			return nil
		default:
			return fmt.Errorf("unknown cluster command %q", arguments[1])
		}
	case "pricing":
		if len(arguments) > 1 && arguments[1] == "recover-clock" {
			return runPricingClockRecovery(arguments[2:])
		}
		if len(arguments) < 2 || arguments[1] != "migrate" {
			return errors.New("usage: halro pricing migrate --dry-run --report <path> | --resolution-file <path> --apply")
		}
		flags := flag.NewFlagSet("pricing migrate", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		dryRun := flags.Bool("dry-run", false, "inspect migration readiness without writing")
		reportPath := flags.String("report", "", "write the migration report as JSON")
		resolutionPath := flags.String("resolution-file", "", "versioned JSON resolution file")
		apply := flags.Bool("apply", false, "apply the migration from a staging copy")
		if err := flags.Parse(arguments[2:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		if *apply {
			if err := rejectReplicationMutation(cfg, "pricing migrate --apply"); err != nil {
				return err
			}
		}
		metadataPath := filepath.Join(cfg.Storage.DataDir, cfg.Storage.MetadataFile)
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
			return errors.New("this operation is unavailable in the local custody preview")
		}
		offlineLock, err := storelock.Acquire(cfg.Storage.DataDir)
		if err != nil {
			return fmt.Errorf("pricing migration requires an offline data directory: %w", err)
		}
		defer offlineLock.Close()
		if *dryRun {
			if *apply || *resolutionPath != "" || *reportPath == "" {
				return errors.New("dry-run requires --report and cannot be combined with --apply")
			}
			report, err := boltstore.DryRunPricingMigration(context.Background(), metadataPath)
			if err != nil {
				return err
			}
			payload, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(*reportPath, append(payload, '\n'), 0o600); err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "Pricing migration report written to %s; unresolved enabled deployments: %d\n", *reportPath, report.UnresolvedEnabled)
			return nil
		}
		if !*apply || *resolutionPath == "" || *reportPath != "" {
			return errors.New("apply requires --resolution-file and --apply")
		}
		payload, err := os.ReadFile(*resolutionPath)
		if err != nil {
			return err
		}
		var resolutions boltstore.PricingMigrationResolutionFile
		if err := json.Unmarshal(payload, &resolutions); err != nil {
			return fmt.Errorf("decode pricing migration resolution file: %w", err)
		}
		backupPath, err := boltstore.ApplyPricingMigrationDataDir(context.Background(), cfg.Storage.DataDir, cfg.Storage.MetadataFile, resolutions)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "Pricing migration applied; rollback metadata retained at %s\n", backupPath)
		return nil
	case "start":
		flags := flag.NewFlagSet("start", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		allowInsecure := flags.Bool("allow-insecure-public-listen", false, "allow only the Gateway listener to bind public plaintext")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		var cfg config.Config
		var err error
		initialized := false
		if _, statErr := os.Lstat(*configPath); errors.Is(statErr, os.ErrNotExist) {
			cfg, err = app.InstallDefault(*configPath)
			if err == nil {
				initialized = true
				fmt.Fprintf(os.Stdout, "Created safe local configuration at %s\n", *configPath)
			}
		} else if statErr != nil {
			return fmt.Errorf("inspect config: %w", statErr)
		} else {
			cfg, err = config.Load(*configPath, config.LoadOptions{AllowInsecurePublicGateway: *allowInsecure})
		}
		if err != nil {
			return err
		}
		if *allowInsecure {
			logger.Warn("insecure public Gateway override enabled")
		}
		if cfg.Replication != nil {
			if err := replication.RequireMemberRuntime(cfg.Storage.DataDir, true, "start"); err != nil {
				return err
			}
		} else if !initialized {
			initialized, err = app.InitializeIfNeeded(cfg)
			if err != nil {
				return err
			}
		}
		if initialized {
			fmt.Fprintln(os.Stdout, "Initialized Halro system storage")
			printMasterKeyCustodyNotice(os.Stdout, cfg)
		}
		return runRuntime(cfg, *configPath, logger, true)
	case "stats":
		flags := flag.NewFlagSet("stats", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		statsURL := flags.String("url", "", "metrics URL (defaults to the configured metrics listener over loopback)")
		interval := flags.Duration("interval", 0, "sample twice this far apart and report the window instead of the lifetime average")
		timeout := flags.Duration("timeout", 5*time.Second, "metrics request timeout")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		if !cfg.Metrics.Enabled {
			return errors.New("metrics are disabled; halro stats reads the metrics endpoint")
		}
		endpoint := *statsURL
		if endpoint == "" {
			endpoint, err = statsMetricsURL(cfg.Server.MetricsListen, cfg.TLS.Enabled)
			if err != nil {
				return err
			}
		}
		token, err := app.MetricsToken(cfg)
		if err != nil {
			return err
		}
		defer clear(token)
		fetch, err := metricsSampleFetcher(endpoint, token, *timeout)
		if err != nil {
			return err
		}
		return runStats(fetch, *interval, os.Stdout)
	case "healthcheck":
		flags := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
		defaultURL := os.Getenv("HALRO_HEALTH_URL")
		if defaultURL == "" {
			defaultURL = "http://127.0.0.1:8080/health/ready"
		}
		healthURL := flags.String("url", defaultURL, "loopback readiness URL")
		timeout := flags.Duration("timeout", 2*time.Second, "health request timeout")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		return runHealthcheck(*healthURL, *timeout)
	case "version":
		return json.NewEncoder(os.Stdout).Encode(versionReport())
	case "init":
		flags := flag.NewFlagSet("init", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		recoveryFile := flags.String("recovery-key-file", "", "offline recovery key file for a new local instance only")
		ifNeeded := flags.Bool("if-needed", false, "succeed without changes when initialization is already complete")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{SkipListenerValidation: true})
		if err != nil {
			return err
		}
		if err := rejectReplicationMutation(cfg, "init"); err != nil {
			return err
		}
		if err := hardenSecretHandlingCommand(); err != nil {
			return err
		}
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
			if flags.NArg() != 0 {
				return errors.New("local init accepts flags only")
			}
			real, err := filepath.EvalSymlinks(*configPath)
			if err != nil {
				return err
			}
			if *recoveryFile != "" {
				if err := keypath.Outside(*recoveryFile, filepath.Dir(real)); err != nil {
					return err
				}
			}
			result, err := app.InitializeLocal(context.Background(), cfg, *configPath, *recoveryFile, *ifNeeded)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "Local custody preview for isolated tests. Remove Recovery before serving and rehearse restoration separately.")
			return json.NewEncoder(os.Stdout).Encode(result)
		}
		if *recoveryFile != "" {
			return errors.New("--recovery-key-file requires local mode")
		}
		if keypath.Managed(cfg.Storage.MasterKey.File) {
			if err := keypath.Outside(cfg.Storage.MasterKey.File, filepath.Dir(*configPath)); err != nil {
				return err
			}
		}
		if *ifNeeded {
			initialized, err := app.InitializeExplicitIfNeeded(cfg)
			if err != nil {
				return err
			}
			if !initialized {
				fmt.Fprintln(os.Stdout, "Halro is already initialized; unchanged")
				return nil
			}
		} else if err := initializeCommand(cfg); err != nil {
			return err
		}
		if app.FileKeyRisk(cfg, *configPath) {
			logger.Warn(app.FileKeyWarning)
		}
		fmt.Fprintln(os.Stdout, "Halro initialized")
		return nil
	case "serve":
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		allowInsecure := flags.Bool("allow-insecure-public-listen", false, "allow only the Gateway listener to bind public plaintext")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{AllowInsecurePublicGateway: *allowInsecure})
		if err != nil {
			return err
		}
		if *allowInsecure {
			logger.Warn("insecure public Gateway override enabled")
		}
		return runRuntime(cfg, *configPath, logger, false)
	case "bootstrap":
		flags := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		providerName := flags.String("provider-name", "OpenAI", "provider display name")
		providerType := flags.String("provider-type", string(domain.ProviderOpenAI), "provider type: "+registeredProviderTypeList())
		providerBaseURL := flags.String("provider-base-url", "https://api.openai.com", "provider base URL")
		providerAPIVersion := flags.String("provider-api-version", "", "provider API version (required for azure_openai)")
		providerModel := flags.String("provider-model", "", "provider model name")
		publicModel := flags.String("public-model", "chat", "public model alias")
		projectName := flags.String("project-name", "Default", "project display name")
		dailyBudget := flags.Int64("daily-budget-micros-usd", 0, "daily budget in micro-USD; zero is unlimited")
		inputPrice := flags.Int64("input-micros-per-million", 0, "input price in micro-USD per million tokens")
		cachedInputPrice := flags.Int64("cached-input-micros-per-million", -1, "cache-read input price in micro-USD per million tokens; leave unset to bill cached tokens at the input price")
		const cacheWriteFlag, cacheWriteLongFlag = "cache-write-micros-per-million", "cache-write-long-micros-per-million"
		cacheWritePrice := flags.Int64(cacheWriteFlag, 0, "cache-write price for the shorter cache lifetime (Anthropic 5m, OpenAI 30m) in micro-USD per million tokens; leave unset to bill writes at the input price")
		cacheWriteLongPrice := flags.Int64(cacheWriteLongFlag, 0, "cache-write price for the longer cache lifetime (Anthropic 1h, OpenAI 12h) in micro-USD per million tokens; leave unset to bill writes at the input price")
		outputPrice := flags.Int64("output-micros-per-million", 0, "output price in micro-USD per million tokens")
		billingMode := flags.String("billing-mode", "", "billing mode: metered or free; required when all prices are zero")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		if *cacheWritePrice < 0 || *cacheWriteLongPrice < 0 {
			return errors.New("cache write prices cannot be negative")
		}
		var shortWriteRate, longWriteRate *int64
		flags.Visit(func(arg *flag.Flag) {
			switch arg.Name {
			case cacheWriteFlag:
				shortWriteRate = cacheWritePrice
			case cacheWriteLongFlag:
				longWriteRate = cacheWriteLongPrice
			}
		})
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		if err := rejectReplicationMutation(cfg, "bootstrap"); err != nil {
			return err
		}
		if err := hardenSecretHandlingCommand(); err != nil {
			return err
		}
		secret, err := io.ReadAll(io.LimitReader(os.Stdin, (16<<10)+1))
		if err != nil {
			return fmt.Errorf("read provider key from stdin: %w", err)
		}
		secret = bytes.TrimSpace(secret)
		defer clear(secret)
		result, err := app.Bootstrap(context.Background(), cfg, app.BootstrapOptions{
			ProviderName: *providerName, ProviderType: domain.ProviderType(*providerType),
			ProviderBaseURL: *providerBaseURL, ProviderAPIVersion: *providerAPIVersion,
			ProviderModel: *providerModel, PublicModel: *publicModel,
			ProjectName: *projectName, DailyBudgetMicrosUSD: *dailyBudget,
			BillingMode:           domain.BillingMode(*billingMode),
			InputMicrosPerMillion: *inputPrice, CachedInputMicrosPerMillion: statedPrice(*cachedInputPrice),
			CacheWriteMicrosPerMillion: shortWriteRate, CacheWriteLongMicrosPerMillion: longWriteRate,
			OutputMicrosPerMillion: *outputPrice,
		}, secret)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Gateway key is shown once; store it securely.")
		return json.NewEncoder(os.Stdout).Encode(result)
	case "admin":
		if len(arguments) >= 3 && arguments[1] == "setup-token" && arguments[2] == "generate" {
			flags := flag.NewFlagSet("admin setup-token generate", flag.ContinueOnError)
			output := flags.String("output", "", "absolute output path for a new 0600 token file")
			ttl := flags.Duration("ttl", 30*time.Minute, "absolute validity window written into the token file (maximum 24h)")
			if err := flags.Parse(arguments[3:]); err != nil {
				return err
			}
			if *output == "" || !filepath.IsAbs(*output) {
				return errors.New("admin setup-token generate requires an absolute --output path")
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			if err := app.GenerateSetupTokenFileWithTTL(*output, *ttl); err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, "Setup token file created")
			return nil
		}
		if len(arguments) < 2 || (arguments[1] != "bootstrap" && arguments[1] != "reset-password" && arguments[1] != "reset-mfa") {
			return errors.New("usage: halro admin <bootstrap|reset-password|reset-mfa|setup-token> [flags]")
		}
		command := arguments[1]
		flags := flag.NewFlagSet("admin "+command, flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		username := flags.String("username", "admin", "local admin username")
		passwordFile := flags.String("password-file", "", "absolute path to the administrator password")
		ifNeeded := flags.Bool("if-needed", false, "succeed only when the same bootstrap operation already completed")
		operationID := flags.String("operation-id", "", "stable non-secret bootstrap operation identifier")
		if err := flags.Parse(arguments[2:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		if err := rejectReplicationMutation(cfg, "admin "+command); err != nil {
			return err
		}
		if command == "reset-mfa" {
			if *passwordFile != "" || *ifNeeded || *operationID != "" {
				return errors.New("reset-mfa does not accept password or bootstrap flags")
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			if err := app.ResetAdminMFA(context.Background(), cfg, *username); err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, "Admin MFA reset; all existing sessions invalidated")
			return nil
		}
		if command != "bootstrap" && (*ifNeeded || *operationID != "") {
			return errors.New("--if-needed and --operation-id are valid only for admin bootstrap")
		}
		if err := hardenSecretHandlingCommand(); err != nil {
			return err
		}
		password, err := readPasswordInput(os.Stdin, *passwordFile)
		if err != nil {
			return err
		}
		defer clear(password)
		if command == "bootstrap" {
			result, err := app.BootstrapAdminWithOptions(context.Background(), cfg, *username, password, app.BootstrapAdminOptions{
				OperationID: *operationID,
				IfNeeded:    *ifNeeded,
			})
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, adminBootstrapResultLine(result, *operationID))
			return nil
		}
		if err := app.ResetAdminPassword(context.Background(), cfg, *username, password); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "Admin password reset; all existing sessions invalidated")
		return nil
	case "config":
		const usage = "usage: " + configSynopsis
		if len(arguments) < 2 {
			return errors.New(usage)
		}
		switch arguments[1] {
		case "reference":
			if len(arguments) != 2 {
				return errors.New("usage: halro config reference")
			}
			_, err := os.Stdout.Write(configs.ExampleYAML)
			return err
		case "check":
			flags := flag.NewFlagSet("config check", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			for _, warning := range cfg.Warnings() {
				fmt.Fprintf(os.Stdout, "warning: %s\n", warning)
			}
			fmt.Fprintln(os.Stdout, "configuration valid")
			return nil
		case "migrate":
			flags := flag.NewFlagSet("config migrate", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			write := flags.Bool("write", false, "apply the migration, keeping the original beside it")
			// Accepted so the command an error message names can be typed as it
			// reads. Printing the edit and writing nothing is already the default.
			flags.Bool("dry-run", false, "print the edit and write nothing (the default)")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			return migrateConfigCommand(*configPath, *write)
		default:
			return errors.New(usage)
		}
	case "key":
		if len(arguments) < 2 {
			return errors.New("usage: halro key <create|disable|rotate|rewrap|recover|slot|migrate|recover-device>")
		}
		switch arguments[1] {
		case "recover-device":
			flags := flag.NewFlagSet("key recover-device", flag.ContinueOnError)
			source := flags.String("config", "config.yaml", "source Local configuration")
			target := flags.String("target-config", "", "target with new Primary")
			recovery := flags.String("recovery-key-file", "", "offline Recovery file")
			op := flags.String("operation-id", "", "stable non-secret operation ID")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("recover-device only accepts flags")
			}
			return runLocalChange("recover-device", *source, *target, *recovery, *op)
		case "migrate":
			flags := flag.NewFlagSet("key migrate", flag.ContinueOnError)
			source := flags.String("config", "config.yaml", "current standalone File configuration")
			target := flags.String("target-config", "", "proposed Local configuration")
			recovery := flags.String("recovery-key-file", "", "external Recovery file (optional for --dry-run, required for --apply)")
			apply := flags.Bool("apply", false, "publish the Local candidate offline")
			op := flags.String("operation-id", "", "stable non-secret ID for --apply")
			dryRun := flags.Bool("dry-run", false, "inspect without writing or changing key custody")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 || *dryRun == *apply || *target == "" || (*dryRun && *op != "") || (*apply && (*op == "" || *recovery == "")) {
				return errors.New("usage: halro key migrate --config <file> --target-config <local> (--dry-run | --apply --operation-id <id> --recovery-key-file <path>)")
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			if *apply {
				return runLocalChange("migrate", *source, *target, *recovery, *op)
			}
			report, err := app.PlanLocalMigration(context.Background(), *source, *target, *recovery)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "slot":
			if len(arguments) < 3 {
				return errors.New("usage: halro key slot <status|revoke>")
			}
			if arguments[2] == "status" {
				flags := flag.NewFlagSet("key slot status", flag.ContinueOnError)
				configPath := flags.String("config", "config.yaml", "configuration file")
				if err := flags.Parse(arguments[3:]); err != nil {
					return err
				}
				cfg, err := config.Load(*configPath, config.LoadOptions{})
				if err != nil {
					return err
				}
				if err := rejectReplicationMutation(cfg, "key slot status"); err != nil {
					return err
				}
				if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
					if err := hardenSecretHandlingCommand(); err != nil {
						return err
					}
					status, err := app.InspectLocalKeySlots(context.Background(), cfg)
					if err != nil {
						return err
					}
					return json.NewEncoder(os.Stdout).Encode(status)
				}
				result, err := inspectKMSSlotsCommand(context.Background(), cfg)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(result)
			}
			if arguments[2] != "revoke" {
				return errors.New("usage: halro key slot <status|revoke>")
			}
			flags := flag.NewFlagSet("key slot revoke", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			slotID := flags.String("slot-id", "", "retiring Slot ID")
			expectedDescriptorRevision := flags.Uint64("expected-descriptor-revision", 0, "current descriptor revision")
			expectedSlotRevision := flags.Uint64("expected-slot-revision", 0, "current Slot revision")
			confirmSlotID := flags.String("confirm-slot-id", "", "exact retiring Slot ID confirmation")
			reason := flags.String("reason", "retirement_window_completed", "retirement_window_completed or incident_retirement")
			if err := flags.Parse(arguments[3:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := rejectReplicationMutation(cfg, "key slot revoke"); err != nil {
				return err
			}
			result, err := revokeKMSCommand(context.Background(), cfg, app.KMSRevokeOptions{
				SlotID: *slotID, ConfirmSlotID: *confirmSlotID,
				ExpectedDescriptorRevision: *expectedDescriptorRevision,
				ExpectedSlotRevision:       *expectedSlotRevision, ReasonCode: *reason,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "recover":
			flags := flag.NewFlagSet("key recover", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			confirmedSlot := flags.String("confirm-recovery-slot", "", "exact configured Recovery Slot ID")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := rejectReplicationMutation(cfg, "key recover"); err != nil {
				return err
			}
			result, err := verifyRecoveryCommand(context.Background(), cfg, *confirmedSlot)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, recoveryNextStepMessage)
			return json.NewEncoder(os.Stdout).Encode(result)
		case "rotate":
			flags := flag.NewFlagSet("key rotate", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			recovery := flags.String("recovery-key-file", "", "matching offline Recovery for Local rotation")
			newKeyFile := flags.String("new-key-file", "", "existing 32-byte replacement master key file")
			operationID := flags.String("operation-id", "", "stable non-secret operation ID required for key_slots retries")
			purgeRetained := flags.Bool("purge-retained-ciphertext", false, "explicitly purge retained failure captures and local provider objects before emergency Master Key rotation")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if flags.NArg() != 0 {
				return errors.New("key rotate only accepts flags")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := rejectReplicationMutation(cfg, "key rotate"); err != nil {
				return err
			}
			if keypath.Managed(cfg.Storage.MasterKey.File) && *newKeyFile != "" {
				if err := keypath.Outside(*newKeyFile, ".", filepath.Dir(*configPath), cfg.Storage.DataDir); err != nil {
					return fmt.Errorf("replacement master key: %w", err)
				}
			}
			if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
				if *newKeyFile != "" || *purgeRetained {
					return errors.New("Local rotation generates a new DEK and refuses retained ciphertext")
				}
				return runLocalChange("rotate", *configPath, "", *recovery, *operationID)
			}
			if *recovery != "" {
				return errors.New("--recovery-key-file requires Local mode")
			}
			keySlots := cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots
			if keySlots {
				if *newKeyFile != "" || *operationID == "" {
					return errors.New("key_slots rotate requires --operation-id and does not accept --new-key-file")
				}
			} else if *newKeyFile == "" || *operationID != "" {
				return errors.New("file rotate requires --new-key-file and does not accept --operation-id")
			}
			var result app.KeyRotationResult
			ctx := context.Background()
			switch {
			case *purgeRetained:
				var purged app.RetainedCiphertextPurgeResult
				result, purged, err = app.RotateMasterKeyWithPurge(ctx, cfg, *newKeyFile, *operationID)
				if purged != (app.RetainedCiphertextPurgeResult{}) {
					fmt.Fprintf(os.Stderr, "purged retained ciphertext before rotation: failures=%d provider_objects=%d resource_rows=%d\n",
						purged.FailureFilesRemoved, purged.ProviderObjectFilesRemoved, purged.ProviderResourceRowsRemoved)
				}
			case keySlots:
				result, err = rotateKMSCommand(ctx, cfg, *operationID)
			default:
				result, err = app.RotateMasterKey(ctx, cfg, *newKeyFile)
			}
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "rewrap":
			flags := flag.NewFlagSet("key rewrap", flag.ContinueOnError)
			op := flags.String("operation-id", "", "stable Local operation ID")
			recovery := flags.String("recovery-key-file", "", "current Recovery for Primary change or new Recovery for recovery change")
			target := flags.String("target-config", "", "new Local configuration for planned Primary change")
			configPath := flags.String("config", "config.yaml", "configuration file")
			purpose := flags.String("purpose", "", "Slot purpose: primary or recovery")
			slotID := flags.String("slot-id", "", "new configured Slot ID")
			keyReference := flags.String("key-reference", "", "new allowlisted KMS Key reference")
			compromised := flags.Bool("compromised", false, "declare suspected KEK or Decrypt identity compromise (rewrap will fail closed and require DEK rotate)")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := rejectReplicationMutation(cfg, "key rewrap"); err != nil {
				return err
			}
			if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
				if flags.NArg() != 0 || *slotID != "" || *keyReference != "" || *compromised || (*purpose != "primary" && *purpose != "recovery") {
					return errors.New("Local rewrap requires --purpose primary or recovery and an uncompromised source")
				}
				return runLocalChange("rewrap-"+*purpose, *configPath, *target, *recovery, *op)
			}
			if *op != "" || *target != "" || *recovery != "" {
				return errors.New("Local rewrap options cannot be used with KMS")
			}
			result, err := rewrapKMSCommand(context.Background(), cfg, app.KMSRewrapOptions{
				Purpose: masterkey.KeySlotPurpose(*purpose), SlotID: *slotID, KeyReference: *keyReference, Compromised: *compromised,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "create":
			flags := flag.NewFlagSet("key create", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			projectID := flags.String("project-id", "", "project ID")
			name := flags.String("name", "", "key display name")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := rejectReplicationMutation(cfg, "key create"); err != nil {
				return err
			}
			result, err := app.CreateProjectKey(context.Background(), cfg, *projectID, *name)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "Gateway key is shown once; store it securely.")
			return json.NewEncoder(os.Stdout).Encode(result)
		case "disable":
			flags := flag.NewFlagSet("key disable", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			keyID := flags.String("key-id", "", "Gateway key ID")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := rejectReplicationMutation(cfg, "key disable"); err != nil {
				return err
			}
			if err := app.DisableProjectKey(context.Background(), cfg, *keyID); err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, "Gateway key disabled")
			return nil
		default:
			return fmt.Errorf("unknown key command %q", arguments[1])
		}
	case "restore":
		return run(append([]string{"backup", "restore"}, arguments[1:]...), logger)
	case "backup":
		if len(arguments) < 2 {
			return errors.New("usage: halro backup <create|verify|restore>")
		}
		switch arguments[1] {
		case "create":
			flags := flag.NewFlagSet("backup create", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			outputPath := flags.String("output", "", "encrypted backup output file")
			keyPath := flags.String("key-file", "", "32-byte backup key file with mode 0600")
			createKey := flags.Bool("create-key", false, "create a fresh backup key at a new, private external --key-file path")
			replicaBackup := flags.Bool("replica", false, "create a read-only backup from a stopped Replica")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if *outputPath == "" || *keyPath == "" {
				return errors.New("backup create requires --output and --key-file")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if !*replicaBackup {
				if err := rejectReplicationMutation(cfg, "backup create"); err != nil {
					return err
				}
			}
			if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
				if err := hardenSecretHandlingCommand(); err != nil {
					return err
				}
				if err := checkLocalBackupPaths(cfg, *configPath, *outputPath, *keyPath, ""); err != nil {
					return err
				}
			}
			options := app.CreateBackupOptions{Replica: *replicaBackup}
			var key []byte
			if *createKey {
				options.NewKeyFile = *keyPath
			} else {
				if err := keypath.Outside(*keyPath, ".", filepath.Dir(*configPath), cfg.Storage.DataDir, filepath.Dir(*outputPath)); err != nil {
					fmt.Fprintln(os.Stderr, "Warning: keep the backup key outside the instance and archive directories; retain the matching key for each historical backup.")
				}
				key, err = loadBackupMaterial(cfg, *keyPath)
				if err != nil {
					return err
				}
				defer clear(key)
			}
			absoluteOutput, err := filepath.Abs(*outputPath)
			if err != nil {
				return err
			}
			manifest, err := app.CreateBackupWithOptions(
				context.Background(), cfg, *configPath, absoluteOutput, key, options,
			)
			if err != nil {
				if *createKey {
					return fmt.Errorf("backup failed; preserve any key already created and verify its location before retrying without --create-key: %w", err)
				}
				return err
			}
			if *createKey {
				fmt.Fprintln(os.Stderr, "Created an independent backup key. Preserve it separately and omit --create-key on future runs.")
			}
			return json.NewEncoder(os.Stdout).Encode(manifest)
		case "verify":
			flags := flag.NewFlagSet("backup verify", flag.ContinueOnError)
			backupPath := flags.String("file", "", "encrypted backup file")
			keyPath := flags.String("key-file", "", "32-byte backup key file with mode 0600")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if *backupPath == "" || *keyPath == "" {
				return errors.New("backup verify requires --file and --key-file")
			}
			key, err := backuppkg.LoadKeyFile(*keyPath)
			if err != nil {
				return err
			}
			defer clear(key)
			manifest, err := app.VerifyBackup(*backupPath, key)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(manifest)
		case "restore":
			flags := flag.NewFlagSet("backup restore", flag.ContinueOnError)
			op := flags.String("operation-id", "", "stable operation ID for Local rescue")
			recovery := flags.String("recovery-key-file", "", "restore Local backup with archived Recovery and a new Primary")
			configPath := flags.String("config", "config.yaml", "configuration file")
			backupPath := flags.String("file", "", "encrypted backup file")
			keyPath := flags.String("key-file", "", "32-byte backup key file with mode 0600")
			confirmation := flags.String("confirm-backup-id", "", "exact verified backup ID")
			useRecovery := flags.Bool("use-recovery-slot", false, "explicitly unlock the staged backup with the configured Recovery Slot")
			confirmRecovery := flags.String("confirm-recovery-slot", "", "exact configured Recovery Slot ID")
			incarnation := flags.String("incarnation", "", "new cluster incarnation required when restoring an HA backup")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if *backupPath == "" || *keyPath == "" || *confirmation == "" {
				return errors.New("backup restore requires --file, --key-file, and --confirm-backup-id")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
				if err := checkLocalBackupPaths(cfg, *configPath, *backupPath, *keyPath, *recovery); err != nil {
					return err
				}
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			key, err := loadBackupMaterial(cfg, *keyPath)
			if err != nil {
				return err
			}
			defer clear(key)
			result, err := restoreBackupCommand(
				context.Background(), cfg, *backupPath, key, *confirmation,
				app.RestoreOptions{ConfigPath: *configPath, OperationID: *op, RecoveryKeyFile: *recovery, UseRecoverySlot: *useRecovery, ConfirmRecoverySlot: *confirmRecovery, NewIncarnation: *incarnation},
			)
			if err != nil {
				return err
			}
			writeRestoreStatus(os.Stderr, result)
			return json.NewEncoder(os.Stdout).Encode(result)
		default:
			return fmt.Errorf("unknown backup command %q", arguments[1])
		}
	case "route":
		// The admission gate's durable half, offline. A running instance holds
		// short availability windows this never sees; those are the Admin API's
		// to show, and they end on their own. What is here is what the gate
		// would be restored from.
		if len(arguments) < 2 {
			return errors.New("usage: halro route <suspensions|clear-suspension> --config <path> [--scope-id <id>]")
		}
		flags := flag.NewFlagSet("route "+arguments[1], flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		scopeID := flags.String("scope-id", "", "scope handle from `halro route suspensions`")
		if err := flags.Parse(arguments[2:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		switch arguments[1] {
		case "suspensions":
			if err := guardReadOnlyCommand(cfg, "route suspensions"); err != nil {
				return err
			}
			items, err := app.ListStoredRouteSuspensions(context.Background(), cfg)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"items": items})
		case "clear-suspension":
			if err := rejectReplicationMutation(cfg, "route clear-suspension"); err != nil {
				return err
			}
			if *scopeID == "" {
				return errors.New("--scope-id is required; take it from `halro route suspensions`")
			}
			if err := app.ClearStoredRouteSuspension(context.Background(), cfg, *scopeID); err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "Suspension cleared and recorded in the audit chain.")
			return nil
		default:
			return fmt.Errorf("unknown route command %q", arguments[1])
		}
	case "usage":
		if len(arguments) < 2 {
			return errors.New("usage: halro usage <compact|verify|prune|rebuild-summary>")
		}
		flags := flag.NewFlagSet("usage "+arguments[1], flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		before := flags.String("before", "", "prune partitions before YYYY-MM-DD")
		if err := flags.Parse(arguments[2:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		if arguments[1] != "verify" {
			if err := rejectReplicationMutation(cfg, "usage "+arguments[1]); err != nil {
				return err
			}
		}
		switch arguments[1] {
		case "compact":
			manifest, err := app.CompactUsage(context.Background(), cfg)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(manifest)
		case "verify":
			report, err := app.VerifyUsage(context.Background(), cfg)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "rebuild-summary":
			report, err := app.RebuildUsageSummary(context.Background(), cfg)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		case "prune":
			cutoff := usage.RetentionCutoff(time.Now(), cfg.Usage.RetentionDays)
			if *before != "" {
				parsed, err := time.Parse("2006-01-02", *before)
				if err != nil {
					return fmt.Errorf("parse --before: %w", err)
				}
				cutoff = parsed
			}
			report, err := app.PruneUsage(context.Background(), cfg, cutoff)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		default:
			return fmt.Errorf("unknown usage command %q", arguments[1])
		}
	case "audit":
		if len(arguments) < 2 {
			return errors.New("usage: halro audit verify|verify-anchor --config <path> [--anchors <path>]")
		}
		switch arguments[1] {
		case "verify":
			flags := flag.NewFlagSet("audit verify", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := guardReadOnlyCommand(cfg, "audit verify"); err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			summary, err := app.VerifyAudit(context.Background(), cfg)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(summary)
		case "verify-anchor":
			flags := flag.NewFlagSet("audit verify-anchor", flag.ContinueOnError)
			configPath := flags.String("config", "config.yaml", "configuration file")
			anchorsPath := flags.String("anchors", "", "path to a JSON-lines file of anchors pulled off-host (e.g. by the dead-man probe)")
			if err := flags.Parse(arguments[2:]); err != nil {
				return err
			}
			if *anchorsPath == "" {
				return errors.New("usage: halro audit verify-anchor --config <path> --anchors <path>")
			}
			cfg, err := config.Load(*configPath, config.LoadOptions{})
			if err != nil {
				return err
			}
			if err := guardReadOnlyCommand(cfg, "audit verify-anchor"); err != nil {
				return err
			}
			if err := hardenSecretHandlingCommand(); err != nil {
				return err
			}
			anchors, err := app.LoadAuditAnchorsFile(*anchorsPath)
			if err != nil {
				return err
			}
			verdicts, err := app.VerifyAuditAnchors(context.Background(), cfg, anchors)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(verdicts)
		default:
			return errors.New("usage: halro audit verify|verify-anchor --config <path> [--anchors <path>]")
		}
	case "ledger":
		if len(arguments) < 2 || (arguments[1] != "verify" && arguments[1] != "seal") {
			return errors.New("usage: halro ledger verify|seal --config <path>")
		}
		flags := flag.NewFlagSet("ledger "+arguments[1], flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		compress := flags.Bool("compress", true, "compress the sealed generation (seal only)")
		if err := flags.Parse(arguments[2:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		guard := rejectReplicationMutation
		if arguments[1] == "verify" {
			guard = guardReadOnlyCommand
		}
		if err := guard(cfg, "ledger "+arguments[1]); err != nil {
			return err
		}
		if arguments[1] == "seal" {
			report, err := app.SealLedger(context.Background(), cfg, *compress)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(report)
		}
		report, err := app.VerifyLedger(context.Background(), cfg)
		if err != nil {
			return err
		}
		if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
			return err
		}
		// The report is the answer; the exit status is what a monitor reads. A
		// chain that could not be authenticated is never a pass — not for a
		// ledger that predates epoch 4, and not for one holding no frames at
		// all. The empty case is tempting to pass, because a freshly
		// initialized directory reports it and an operator meets it on the
		// first command the runbook names. It stays a failure because the two
		// states are byte-identical on disk: truncating a billed WAL to zero
		// and overwriting the bbolt chain checkpoint with the zero value every
		// `init` writes produces exactly the report a new install produces.
		// Passing "no frames" would hand that wipe a clean bill of health from
		// the one command an operator runs when they suspect it. What the
		// empty case gets instead is an answer that says which state it is.
		if !report.ChainVerified {
			if !report.HoldsFrames() {
				return errors.New(
					"ledger holds no authenticated frames: expected on a directory that has not billed a request yet, " +
						"and indistinguishable from one whose WAL and chain checkpoint were erased")
			}
			return errors.New("ledger chain could not be authenticated")
		}
		return nil
	case "doctor":
		flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		noKMS := flags.Bool("no-kms", false, "perform static Key Slot checks without KMS unwrap")
		if err := flags.Parse(arguments[1:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		if err := hardenSecretHandlingCommand(); err != nil {
			return err
		}
		report, doctorErr := doctorCommand(context.Background(), cfg, app.DoctorOptions{NoKMS: *noKMS, ConfigPath: *configPath})
		encodeErr := json.NewEncoder(os.Stdout).Encode(report)
		return errors.Join(doctorErr, encodeErr)
	case "metrics", "ha-status":
		command := arguments[0]
		if len(arguments) < 2 {
			if command == "metrics" {
				return errors.New("usage: halro metrics <token|rotate|revoke|list|verify-audit> --config <path>")
			}
			return errors.New("usage: halro ha-status <rotate|revoke|list|verify-audit> --config <path>")
		}
		flags := flag.NewFlagSet(command+" "+arguments[1], flag.ContinueOnError)
		configPath := flags.String("config", "config.yaml", "configuration file")
		overlap := flags.Duration("overlap", 10*time.Minute, "old/new token overlap for rotate")
		version := flags.Uint64("version", 0, "credential version for revoke")
		if err := flags.Parse(arguments[2:]); err != nil {
			return err
		}
		cfg, err := config.Load(*configPath, config.LoadOptions{})
		if err != nil {
			return err
		}
		credentialFile := cfg.Metrics.CredentialFile
		if command == "ha-status" {
			if !cfg.Metrics.HAStatus.Enabled {
				return errors.New("metrics.ha_status.enabled is required")
			}
			credentialFile = cfg.Metrics.HAStatus.CredentialFile
		}
		switch arguments[1] {
		case "token":
			if command != "metrics" {
				return errors.New("ha-status has no derived token; use ha-status rotate")
			}
			token, err := app.MetricsToken(cfg)
			if err != nil {
				return err
			}
			defer clear(token)
			fmt.Fprintln(os.Stderr, "Metrics bearer token grants access to aggregate operational data.")
			_, err = fmt.Fprintln(os.Stdout, string(token))
			return err
		case "rotate":
			if credentialFile == "" {
				return fmt.Errorf("%s credential_file is required for versioned rotation", command)
			}
			rotation, err := bearercred.Rotate(credentialFile, *overlap, time.Now())
			if err != nil {
				return err
			}
			defer clear(rotation.Token)
			if command == "metrics" {
				fmt.Fprintln(os.Stderr, "Store this one-time Metrics bearer token directly in the Prometheus secret file.")
			} else {
				fmt.Fprintln(os.Stderr, "Store this one-time HA status bearer token directly in the collector secret file.")
			}
			if _, err := fmt.Fprintln(os.Stdout, string(rotation.Token)); err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "credential_version="+strconv.FormatUint(rotation.Version, 10))
			return nil
		case "revoke":
			if credentialFile == "" || *version == 0 {
				return fmt.Errorf("%s revoke requires credential_file and --version", command)
			}
			return bearercred.Revoke(credentialFile, *version, time.Now())
		case "list":
			if credentialFile == "" {
				return fmt.Errorf("%s credential_file is required for versioned credentials", command)
			}
			if err := bearercred.VerifyAudit(credentialFile); err != nil {
				return fmt.Errorf("verify %s credential audit: %w", command, err)
			}
			file, err := bearercred.Load(credentialFile)
			if err != nil {
				return err
			}
			type summary struct {
				Version uint64           `json:"version"`
				State   bearercred.State `json:"state"`
				Created time.Time        `json:"created_at"`
				Retire  *time.Time       `json:"retire_at,omitempty"`
				Revoked *time.Time       `json:"revoked_at,omitempty"`
			}
			result := make([]summary, 0, len(file.Credentials))
			for _, credential := range file.Credentials {
				result = append(result, summary{credential.Version, credential.State, credential.CreatedAt, credential.RetireAt, credential.RevokedAt})
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		case "verify-audit":
			if credentialFile == "" {
				return fmt.Errorf("%s credential_file is required for audit verification", command)
			}
			head, err := bearercred.AuditStatus(credentialFile)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(head)
		default:
			return fmt.Errorf("unknown %s command %q", command, arguments[1])
		}
	default:
		return fmt.Errorf("unknown command %q", arguments[0])
	}
}

func adminBootstrapResultLine(result app.BootstrapAdminResult, operationID string) string {
	line := "Admin bootstrap result: " + string(result)
	if operationID != "" {
		line += " (operation_id=" + operationID + ")"
	}
	return line
}

func loadBackupMaterial(cfg config.Config, path string) ([]byte, error) {
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		return masterkey.LoadLocalKey(path)
	}
	return backuppkg.LoadKeyFile(path)
}

func checkLocalBackupPaths(cfg config.Config, configPath, archive, key, recovery string) error {
	roots := []string{".", filepath.Dir(configPath), cfg.Storage.DataDir, filepath.Dir(archive), filepath.Dir(cfg.Storage.MasterKey.Local.PrimaryFile)}
	if recovery != "" {
		roots = append(roots, filepath.Dir(recovery))
	}
	if keypath.Outside(key, roots...) != nil {
		return errors.New("use an independent external backup key directory")
	}
	return nil
}

func runLocalChange(kind, source, target, recovery, op string) error {
	if err := hardenSecretHandlingCommand(); err != nil {
		return err
	}
	result, err := app.ChangeLocalCustody(context.Background(), kind, source, target, recovery, op)
	if err != nil {
		return err
	}
	if kind == "migrate" {
		fmt.Fprintln(os.Stderr, "The previous raw File key can still decrypt this generation. Isolate it with the historical backups. Rotate the DEK separately if needed.")
	}
	if result.SwitchConfig {
		fmt.Fprintln(os.Stderr, "Local custody published. Switch to the target configuration, remove Recovery and verify offline before starting.")
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func hardenSecretHandlingCommand() error {
	if _, err := hardenRuntimeCommand(); err != nil {
		return fmt.Errorf("apply host hardening before handling administrator secrets: %w", err)
	}
	return nil
}

func writeRestoreStatus(output io.Writer, result app.RestoreResult) {
	if result.SchemaVersionBefore != result.SchemaVersionAfter {
		fmt.Fprintf(output, "Restored metadata schema migrated from v%d to v%d.\n", result.SchemaVersionBefore, result.SchemaVersionAfter)
	}
	fmt.Fprintln(output, "Restore complete; previous data directory was preserved for rollback.")
}

// runRuntime is where the configured logger replaces the bootstrap one. Every
// command that only reads or reports keeps the bootstrap logger — they run for a
// second and their verdict goes to the terminal — but a serving process is the
// one that has to answer questions hours later, and it is the only one whose
// configuration was read before it started writing.
func runRuntime(cfg config.Config, configPath string, logger *slog.Logger, printGuide bool) error {
	if cfg.Replication == nil && cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile {
		state, err := app.InspectInitialization(cfg)
		if err != nil {
			return err
		}
		if state != app.InitializationSystemReady {
			return errors.New("incomplete file storage; check working directory, data volume and master key mount before serving")
		}
	}
	if app.FileKeyRisk(cfg, configPath) {
		logger.Warn(app.FileKeyWarning)
	}
	configured, logControls, err := logging.Open(cfg)
	if err != nil {
		return fmt.Errorf("open log destination: %w", err)
	}
	defer func() {
		if err := logControls.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "halro: close log file: %v\n", err)
		}
	}()
	logger = configured
	// Not "level": slog already spends that key on the record's own severity, and
	// a JSON object carrying it twice is one every reader is entitled to
	// disagree about.
	logAttributes := []any{"min_level", cfg.Logging.Level, "format", cfg.Logging.Format, "output", cfg.Logging.Output}
	if cfg.Logging.WritesFile() {
		logAttributes = append(logAttributes,
			"file", cfg.LogFilePath(), "max_size_mb", cfg.Logging.MaxSizeMB, "max_files", cfg.Logging.MaxFiles)
	}
	if cfg.Logging.ErrorFile.Enabled {
		// Named on startup so an operator can see where the errors-only copy
		// landed without deriving the default path, and so a wrong path is
		// discovered now rather than during the incident it was turned on for.
		logAttributes = append(logAttributes,
			"error_file", cfg.ErrorLogFilePath(),
			"error_file_max_size_mb", cfg.Logging.ErrorFile.SizeLimitMB(),
			"error_file_max_files", cfg.Logging.ErrorFile.FileLimit())
	}
	logger.Info("logging configured", logAttributes...)
	for _, warning := range cfg.Warnings() {
		logger.Warn("configuration warning", "detail", warning)
	}
	if cfg.Gateway.FailureCapture.Enabled {
		// The one feature that begins persisting material a caller wrote is the
		// one that should not be discoverable only by reading config.yaml or
		// listing the data directory. Named at startup, with the bounds, the
		// way the log file is.
		logger.Warn("failure capture is enabled; requests that fail will have their payloads stored",
			"root", filepath.Join(cfg.Storage.DataDir, "failures"),
			"max_bytes", cfg.Gateway.FailureCapture.ByteLimit(),
			"max_records_per_day", cfg.Gateway.FailureCapture.DailyRecordLimit(),
			"retain", cfg.Gateway.FailureCapture.RetentionWindow().String())
	}
	hardening, err := hardenRuntimeCommand()
	if err != nil {
		return fmt.Errorf("apply runtime host hardening before Master Key unlock: %w", err)
	}
	logger.Info("runtime host hardening applied",
		"core_dumps_disabled", hardening.CoreDumpsDisabled,
		"process_dump_disabled", hardening.ProcessDumpDisabled,
		"managed_heap_dontdump", hardening.ManagedHeapDontDump,
	)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	closeDiagnostics, err := diagnostics.Start(os.Getenv("HALRO_PPROF_LISTEN"), logger)
	if err != nil {
		return err
	}
	defer closeDiagnostics()
	guidePrinted := false
	for {
		if waited, err := app.WaitForMemberMaintenance(ctx, cfg, logger); err != nil {
			return err
		} else if waited {
			logger.Info("Replica maintenance mode disabled; opening member runtime")
		}
		runtime, err := app.OpenWithOptions(ctx, cfg, logger, app.OpenOptions{AllowGeneratedSetupToken: printGuide && !guidePrinted})
		if err != nil {
			return err
		}
		runtime.SetReloadSources(configPath, logControls)
		// SIGHUP is only answered once the runtime has loaded its certificates and
		// bound its listeners, which is exactly what the ready hook marks.
		var stopReloads func()
		ready := func() error {
			stopReloads = watchReloadSignal(runtime, logger)
			if !printGuide || guidePrinted {
				return nil
			}
			status, err := runtime.SetupStatus(ctx)
			if err != nil {
				return err
			}
			scheme := "http"
			if cfg.TLS.Enabled {
				scheme = "https"
			}
			adminPath := "/admin"
			if status.SetupRequired {
				adminPath = "/admin/setup"
			}
			fmt.Fprintln(os.Stdout, "Halro is running")
			fmt.Fprintf(os.Stdout, "Admin:   %s://%s%s\n", scheme, cfg.Server.AdminListen, adminPath)
			fmt.Fprintf(os.Stdout, "Gateway: %s://%s\n", scheme, cfg.Server.GatewayListen)
			if cfg.Metrics.Enabled {
				fmt.Fprintf(os.Stdout, "Metrics: %s://%s\n", scheme, cfg.Server.MetricsListen)
			}
			if token, display, err := runtime.TakeGeneratedSetupToken(ctx); err != nil {
				return err
			} else if display {
				fmt.Fprintf(os.Stderr, "One-time setup token: %s\n", token)
			}
			guidePrinted = true
			return nil
		}
		runErr := runtime.RunWithReady(ctx, ready)
		if stopReloads != nil {
			stopReloads()
		}
		closeErr := runtime.Close()
		if errors.Is(runErr, app.ErrMaintenanceRequested) && closeErr == nil {
			logger.Info("Replica entered maintenance mode; data directory lock released")
			continue
		}
		return errors.Join(runErr, closeErr)
	}
}

func rejectReplicationMutation(cfg config.Config, operation string) error {
	return replication.GuardStandaloneAccess(cfg.Storage.DataDir, cfg.Replication != nil, operation)
}

// guardReadOnlyCommand admits a command that appends nothing on a member as
// well as on a Standalone instance; see replication.GuardMemberRead.
func guardReadOnlyCommand(cfg config.Config, operation string) error {
	return replication.GuardMemberRead(cfg.Storage.DataDir, cfg.Replication != nil, operation)
}

// watchReloadSignal answers SIGHUP for as long as the returned stop has not
// been called. It is a separate channel from the shutdown notifier on purpose:
// a reload must not be able to cancel the run context, and a shutdown must not
// wait on a reload that is still reading files.
//
// SIGHUP is defined on Windows but never delivered there, so this costs one
// idle goroutine on that platform and needs no build tag.
func watchReloadSignal(runtime *app.Runtime, logger *slog.Logger) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP)
	done := make(chan struct{})
	var once sync.Once
	go func() {
		for {
			select {
			case <-done:
				return
			case <-signals:
				logger.Info("reload requested")
				if err := runtime.Reload(); err != nil {
					// Already logged per item; this line says the signal as a
					// whole did not fully succeed, which is what an operator
					// watching the terminal after sending it is waiting for.
					logger.Error("reload completed with failures", "error", err)
					continue
				}
				logger.Info("reload completed")
			}
		}
	}()
	return func() {
		once.Do(func() {
			signal.Stop(signals)
			close(done)
		})
	}
}

func runHealthcheck(rawURL string, timeout time.Duration) error {
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("healthcheck redirects are disabled")
		},
	}
	return runHealthcheckWithClient(rawURL, timeout, client)
}

func runHealthcheckWithClient(rawURL string, timeout time.Duration, client *http.Client) error {
	if timeout <= 0 || timeout > 30*time.Second {
		return errors.New("healthcheck timeout must be between zero and 30 seconds")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("healthcheck URL must be a plain HTTP(S) loopback URL")
	}
	hostname := parsed.Hostname()
	loopback := hostname == "localhost"
	if address, parseErr := netip.ParseAddr(hostname); parseErr == nil {
		loopback = address.IsLoopback()
	}
	if !loopback {
		return errors.New("healthcheck URL must use a loopback host")
	}
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, parsed.String(), nil)
	if err != nil {
		return errors.New("create healthcheck request")
	}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("readiness endpoint is unavailable")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("readiness endpoint returned status %d", response.StatusCode)
	}
	return nil
}

// statedPrice turns a bootstrap price flag into "stated" or "not stated". The
// flag's negative default is the only way a command line can say nothing about a
// price; zero is a real rate and must never stand in for silence.
// registeredProviderTypeList renders the accepted provider types for the
// bootstrap flag's help text.
//
// It reads the profile table rather than repeating it. A hand-written list here
// was the fourth copy of the same fact, and it did what a copy that cannot be
// told it has fallen behind always does: it went stale silently, offering six
// types while the table had eight. Nothing failed, because help text is the one
// copy no test reads.
func registeredProviderTypeList() string {
	types := domain.AllProviderTypes()
	names := make([]string, 0, len(types))
	for _, providerType := range types {
		names = append(names, string(providerType))
	}
	return strings.Join(names, ", ")
}

func statedPrice(value int64) *int64 {
	if value < 0 {
		return nil
	}
	return &value
}
