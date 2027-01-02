package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"

	"github.com/akz142857/Halro/internal/backup"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/durable"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/masterkey"
	"github.com/akz142857/Halro/internal/replication"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

const (
	localMigrate       = "migrate"
	localRescue        = "recover-device"
	localPrimary       = "rewrap-primary"
	localRecovery      = "rewrap-recovery"
	localRotate        = "rotate"
	localRestore       = "restore"
	localRestoreRescue = "restore-recover"
)

type LocalOperationResult struct {
	OperationID     string         `json:"operation_id"`
	Operation       string         `json:"operation"`
	InstanceID      string         `json:"instance_id"`
	KeyVersion      uint64         `json:"key_version"`
	Generation      uint64         `json:"wrapping_generation"`
	Revision        uint64         `json:"descriptor_revision"`
	PreviousDataDir string         `json:"previous_data_dir,omitempty"`
	SwitchConfig    bool           `json:"switch_to_target_config"`
	Restore         *RestoreResult `json:"restore,omitempty"`
}
type localReceipt struct {
	Request string
	Result  LocalOperationResult
}
type localArchive struct {
	manifest backup.Manifest
	key      []byte
	path     string
}
type localJob struct {
	// Transient only. Never serialize individual material fingerprints.
	wrappingKeys                       map[masterkey.KeySlotPurpose][sha256.Size]byte
	displaced                          map[string]localReceipt
	kind, id, source, target, recovery string
	src, dst                           config.Config
	archive                            *localArchive
	hook                               func(string) error
}

var localIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ChangeLocalCustody is strictly offline. The caller supplies trusted config
// paths; no key path is accepted from a database, archive or retry record.
func ChangeLocalCustody(ctx context.Context, kind, source, target, recovery, operationID string) (LocalOperationResult, error) {
	return (&localJob{kind: kind, source: source, target: target, recovery: recovery, id: operationID}).run(ctx)
}

func (j *localJob) configure() error {
	if !localIDPattern.MatchString(j.id) {
		return errors.New("provide a non-secret --operation-id (1-128 letters, digits, dots, underscores or hyphens)")
	}
	if j.archive != nil {
		if j.dst.Storage.MasterKey.Mode != config.MasterKeyModeLocal || j.dst.Replication != nil {
			return errors.New("Local restore needs standalone Local storage")
		}
		return j.dst.Validate(config.LoadOptions{SkipListenerValidation: true})
	}
	switch j.kind {
	case localMigrate, localRescue, localPrimary:
		if j.target == "" {
			return errors.New("a separate --target-config is required")
		}
	case localRecovery, localRotate:
		if j.target != "" {
			return errors.New("this operation does not change the Primary configuration")
		}
		j.target = j.source
	default:
		return errors.New("invalid local custody operation")
	}
	if j.recovery == "" {
		return errors.New("an explicit offline recovery key file is required")
	}
	opts := config.LoadOptions{SkipListenerValidation: true}
	var err error
	j.src, err = config.Load(j.source, opts)
	if err != nil {
		return errors.New("cannot load source configuration")
	}
	j.dst, err = config.Load(j.target, opts)
	if err != nil {
		return errors.New("cannot load target Local configuration")
	}
	expected := config.MasterKeyModeLocal
	if j.kind == localMigrate {
		expected = config.MasterKeyModeFile
	}
	check := j.dst
	check.Storage.MasterKey = j.src.Storage.MasterKey
	if j.src.Replication != nil || j.src.Storage.MasterKey.Mode != expected || j.dst.Storage.MasterKey.Mode != config.MasterKeyModeLocal || !reflect.DeepEqual(check, j.src) {
		return errors.New("only storage.master_key may change on a standalone instance with the expected source mode")
	}
	return nil
}

func digestJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func (j *localJob) requestDigest() (string, error) {
	primary := j.dst.Storage.MasterKey.Local.PrimaryFile
	roots := []string{".", j.dst.Storage.DataDir}
	for _, cfg := range []string{j.source, j.target} {
		if cfg == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(cfg)
		if err != nil {
			return "", errors.New("cannot resolve trusted configuration")
		}
		roots = append(roots, filepath.Dir(cfg), filepath.Dir(real))
	}
	if keypath.Outside(primary, roots...) != nil {
		return "", errors.New("Primary must be external")
	}
	p, err := masterkey.LoadLocalKey(primary)
	if err != nil {
		return "", err
	}
	defer clear(p)
	var r []byte
	if j.recovery != "" {
		if !filepath.IsAbs(j.recovery) || filepath.Clean(j.recovery) != j.recovery || keypath.Outside(j.recovery, append(roots, filepath.Dir(primary))...) != nil || keypath.Outside(primary, filepath.Dir(j.recovery)) != nil {
			return "", errors.New("Recovery must be a separate absolute external key file")
		}
		r, err = masterkey.LoadLocalKey(j.recovery)
		if err != nil {
			return "", err
		}
		defer clear(r)
		if subtle.ConstantTimeCompare(p, r) == 1 {
			return "", errors.New("Primary and Recovery must be independent")
		}
	}
	var archiveDigest string
	if j.archive != nil {
		archiveDigest, err = digestJSON(j.archive.manifest)
		if err != nil {
			return "", err
		}
		if subtle.ConstantTimeCompare(p, j.archive.key) == 1 || subtle.ConstantTimeCompare(r, j.archive.key) == 1 {
			return "", errors.New("backup key must be independent")
		}
	}
	primaryHash, recoveryHash := sha256.Sum256(p), sha256.Sum256(r)
	if j.wrappingKeys == nil {
		j.wrappingKeys = map[masterkey.KeySlotPurpose][sha256.Size]byte{masterkey.KeySlotPrimary: primaryHash, masterkey.KeySlotRecovery: recoveryHash}
	}
	// The persisted value is a single request digest, never key material.
	return digestJSON([]any{"halro.local.request.v1", j.kind, j.id, j.src, j.dst, archiveDigest, primaryHash, recoveryHash})
}

type localIntent struct {
	Request         string
	OperationID     string
	Operation       string
	Source          string
	Candidate       string
	CandidateDigest string
	Instance        string
	Revision        uint64
	KeyVersion      uint64
}

func readIntent(path string) (localIntent, error) {
	var in localIntent
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return in, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 || info.Mode().Perm()&0077 != 0 {
		return in, errors.New("invalid custody intent file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return in, err
	}
	if json.Unmarshal(raw, &in) != nil || len(in.Request) != 64 || len(in.Source) != 64 || filepath.Base(in.Candidate) != in.Candidate || !strings.HasPrefix(in.Candidate, ".halro-previous-") {
		return in, errors.New("invalid custody publication record")
	}
	return in, nil
}

func saveIntent(path string, in localIntent) error {
	parent := filepath.Dir(path)
	f, err := os.CreateTemp(parent, ".halro-intent-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(in), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return durable.SyncDirectory(parent)
}

func finishIntent(path string) error {
	if err := durable.SyncDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	return clearSyncedIntent(path)
}

func clearSyncedIntent(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return durable.SyncDirectory(filepath.Dir(path))
}

func readReceipts(s *boltstore.Store) (map[string]localReceipt, error) {
	raw, err := s.LocalOperations()
	if err != nil {
		return nil, err
	}
	all := map[string]localReceipt{}
	if len(raw) > 0 && (json.Unmarshal(raw, &all) != nil || all == nil) {
		return nil, errors.New("invalid local operation history")
	}
	return all, nil
}

// The old and new directory locks straddle the exchange. Both lock inodes
// remain held until the directory and the completion record are durable.
func (j *localJob) run(ctx context.Context) (LocalOperationResult, error) {
	var zero LocalOperationResult
	if err := j.configure(); err != nil {
		return zero, err
	}
	data := j.dst.Storage.DataDir
	parent := filepath.Dir(data)
	if !filepath.IsAbs(data) || filepath.Clean(data) != data || parent == data {
		return zero, errors.New("expected a dedicated data subdirectory")
	}
	pub, err := lock.AcquireCustodyPublication(data)
	if err != nil {
		return zero, err
	}
	defer pub.Close()
	if err := replication.GuardStandaloneAccess(data, false, "local custody"); err != nil {
		return zero, err
	}
	j.wrappingKeys, j.displaced = nil, nil
	defer func() { j.wrappingKeys, j.displaced = nil, nil }()
	request, err := j.requestDigest()
	if err != nil {
		return zero, err
	}
	path := lock.CustodyIntentPath(data)
	pending, err := readIntent(path)
	if err != nil {
		return zero, err
	}
	if pending.Request != "" && (pending.Request != request || pending.OperationID != j.id || pending.Operation != j.kind) {
		return zero, errors.New("a different custody request is pending: retry with the original operation ID, target and keys")
	}
	exists, populated, err := localDestination(data)
	if err != nil {
		return zero, err
	}
	if !populated && j.archive == nil {
		return zero, errors.New("original data volume is missing or empty")
	}
	var state LocalInitialization
	if populated {
		l, err := lock.AcquireCustodyInstance(data)
		if err != nil {
			return zero, err
		}
		defer l.Close()
		if _, _, err := localDestination(data); err != nil {
			return zero, err
		}
		prior, done, err := j.inspectSource(ctx, request, &state)
		if err != nil {
			return zero, err
		}
		if done {
			if pending.Request != "" {
				// The seal authenticates custody metadata, not the rest of
				// the directory. A lost acknowledgement must not legitimize
				// a mixed tree (for example, a missing retained object).
				if check, err := treeDigest(ctx, data); err != nil || check != pending.CandidateDigest {
					return zero, errors.New("published data changed: preserve both generations and restore into an empty directory")
				}
				if pending.Candidate != filepath.Base(prior.PreviousDataDir) && prior.PreviousDataDir != "" {
					return zero, errors.New("published result conflicts with the pending exchange")
				}
				if prior.PreviousDataDir != "" {
					old, err := treeDigest(ctx, filepath.Join(parent, pending.Candidate))
					if err != nil || old != pending.Source {
						return zero, errors.New("previous generation is missing or changed; preserve both generations")
					}
				}
				if err := finishIntent(path); err != nil {
					return zero, err
				}
			}
			return prior, nil
		}
	}
	if err := j.checkSpace(ctx, populated); err != nil {
		return zero, err
	}
	source, err := treeDigest(ctx, data)
	if err != nil {
		return zero, err
	}
	if pending.Request != "" && pending.Source != source {
		return zero, errors.New("source changed during interrupted operation; preserve both generations")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	stage, err := os.MkdirTemp(parent, ".halro-previous-")
	if err != nil {
		return zero, err
	}
	created, err := os.Lstat(stage)
	if err != nil {
		return zero, err
	}
	ownsStage := func() bool {
		current, err := os.Lstat(stage)
		return err == nil && os.SameFile(created, current)
	}
	published := false
	defer func() {
		if !published && ownsStage() {
			os.RemoveAll(stage)
		}
	}()
	previous := ""
	if exists {
		previous = stage
	}
	result := LocalOperationResult{OperationID: j.id, Operation: j.kind, PreviousDataDir: previous, SwitchConfig: j.kind == localMigrate || j.kind == localRescue || j.kind == localPrimary}
	// Never reuse or delete a path supplied by an interrupted operation.
	// Rebuild a fresh candidate from the still-authenticated original.
	intent := localIntent{
		Request: request, OperationID: j.id, Operation: j.kind,
		Source: source, Candidate: filepath.Base(stage), Instance: state.InstanceID,
		Revision: state.DescriptorRevision, KeyVersion: state.KeyVersion,
	}
	if err := saveIntent(path, intent); err != nil {
		return zero, err
	}
	if err := callRotationHook(j.hook, "after_intent"); err != nil {
		return zero, err
	}
	if err := j.prepare(ctx, stage, &intent, &result); err != nil {
		// Nothing has been exchanged. A synchronous preparation error can
		// safely abandon this attempt without fencing a healthy original.
		return zero, errors.Join(err, finishIntent(path))
	}
	next, err := lock.AcquireCustodyInstance(stage)
	if err != nil {
		return zero, err
	}
	defer next.Close()
	if err := syncLocalTree(stage); err != nil {
		return zero, err
	}
	// Persist both generations before the rename. saveIntent also
	// synchronizes the candidate's parent directory.
	if err := saveIntent(path, intent); err != nil {
		return zero, err
	}
	if err := callRotationHook(j.hook, "before_exchange"); err != nil {
		return zero, err
	}
	if check, err := treeDigest(ctx, data); err != nil || check != source {
		return zero, errors.New("source changed during custody preparation")
	}
	if check, err := treeDigest(ctx, stage); err != nil || check != intent.CandidateDigest || !ownsStage() {
		return zero, errors.New("verified custody candidate changed before publication")
	}
	if err := j.confirmConfiguration(); err != nil {
		return zero, err
	}
	if again, err := j.requestDigest(); err != nil || again != request {
		return zero, errors.New("target material changed during preparation")
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := publishLocalDirectory(stage, data, exists); err != nil {
		return zero, errors.Join(fmt.Errorf("atomic directory publication failed: %w", err), finishIntent(path))
	}
	published = true
	if err := callRotationHook(j.hook, "after_exchange"); err != nil {
		return zero, err
	}
	if err := durable.SyncDirectory(parent); err != nil {
		return zero, fmt.Errorf("repeat the same operation to confirm publication: %w", err)
	}
	if err := callRotationHook(j.hook, "after_parent_sync"); err != nil {
		return zero, err
	}
	if err := clearSyncedIntent(path); err != nil {
		return zero, fmt.Errorf("published; repeat the same operation to confirm durability: %w", err)
	}
	return result, nil
}

// Reading the original in-memory config a second time cannot catch a
// deployment replacing either YAML while we build a large candidate.
func (j *localJob) confirmConfiguration() error {
	for _, file := range []struct {
		path     string
		expected config.Config
	}{{j.target, j.dst}, {j.source, j.src}} {
		if file.path == "" {
			continue
		}
		current, err := config.Load(file.path, config.LoadOptions{SkipListenerValidation: true})
		if err != nil || !reflect.DeepEqual(current, file.expected) {
			return errors.New("custody configuration changed: restore the original configuration and retry the same operation")
		}
		if j.target == j.source {
			break
		}
	}
	return nil
}

func localDestination(path string) (bool, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil || !info.IsDir() {
		return false, false, errors.New("expected a directory, not an alias")
	}
	files, err := os.ReadDir(path)
	return true, len(files) > 0, err
}

// Include file names, boundaries and contents, never PID text. This catches
// older writers that cannot understand our publication record.
func treeDigest(ctx context.Context, dir string, keys ...[]byte) (string, error) {
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return digestJSON("absent")
	}
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if name == ".halro.lock" && info.Mode().IsRegular() {
			return nil
		}
		if info.IsDir() {
			fmt.Fprintf(h, "d%d:%s", len(name), name)
			return nil
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("refusing linked or special data file")
		}
		if len(keys) != 0 && info.Size() == vault.MasterKeySize {
			if err := rejectKeyCopy(p, keys); err != nil {
				return err
			}
		}
		fmt.Fprintf(h, "f%d:%s:%d:", len(name), name, info.Size())
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(h, f)
		return errors.Join(err, f.Close())
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

func syncLocalTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if !e.Type().IsRegular() {
			return errors.New("invalid staged file")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := durable.SyncDirectory(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}
