//go:build darwin || linux

package lock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestExclusiveLock(t *testing.T) {
	directory := t.TempDir()
	first, err := Acquire(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	if _, err := Acquire(directory); !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("expected ErrAlreadyLocked, got %v", err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := Acquire(directory)
	if err != nil {
		t.Fatalf("lock should be reusable after close: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestInitializationLockBlocksWritersWithoutCreatingDataDirectory(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "new-data")
	initialization, err := AcquireInitialization(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer initialization.Close()
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("initialization lock created live data directory: %v", err)
	}
	if _, err := Acquire(directory); !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("writer raced initialization publication: %v", err)
	}
}

func TestReadOnlyLockDoesNotRewriteOwnerMetadata(t *testing.T) {
	directory := t.TempDir()
	initial, err := Acquire(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, ".halro.lock")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := AcquireExistingReadOnly(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := readOnly.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("read-only lock changed metadata: before=%q after=%q", before, after)
	}
}

func TestDataLockRefusesAliases(t *testing.T) {
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		dir := t.TempDir()
		sentinel := filepath.Join(dir, "unrelated")
		if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := link(sentinel, filepath.Join(dir, ".halro.lock")); err != nil {
			t.Fatal(err)
		}
		if l, err := Acquire(dir); err == nil {
			l.Close()
			t.Error("accepted aliased lock")
		}
		if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
			t.Error("rewrote unrelated file")
		}
	}
}

func TestLocalPublicationAcrossMountAliases(t *testing.T) {
	parent := t.TempDir()
	alias := filepath.Join(t.TempDir(), "mount")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	current, other := filepath.Join(parent, "data"), filepath.Join(alias, "data")
	l, err := AcquireCustodyPublication(current)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if second, err := AcquireCustodyPublication(other); !errors.Is(err, ErrAlreadyLocked) {
		second.Close()
		t.Fatal("second publication through alias", err)
	}
	if err := os.WriteFile(CustodyIntentPath(current), []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if guard, err := AcquireInitialization(other); err == nil {
		guard.Close()
		t.Fatal("initialized through alternate mount")
	}
	if guard, err := Acquire(other); err == nil {
		guard.Close()
		t.Fatal("started through alternate mount")
	}
	if _, err := os.Stat(current); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created data during pending exchange")
	}
}
