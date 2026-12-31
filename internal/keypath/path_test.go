package keypath_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/vault"
)

func TestManagedFileRequiresPrivatePath(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "halro-keys", "managed-v1-0123456789abcdef0123456789abcdef", "master.key")
	if err := vault.InitMasterKey(path); err != nil {
		t.Fatal(err)
	}
	if err := vault.InitMasterKey(path); err == nil {
		t.Fatal("key overwritten")
	}
	if err := os.Link(path, filepath.Join(root, "copy")); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.LoadMasterKey(path); err == nil {
		t.Fatal("hard-linked key accepted")
	}
	if err := os.Remove(filepath.Join(root, "copy")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.LoadMasterKey(path); err == nil {
		t.Fatal("unsafe parent accepted")
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	redirected := filepath.Join(alias, "halro-keys", "managed-v1-0123456789abcdef0123456789abcdea", "master.key")
	if err := vault.InitMasterKey(redirected); err == nil {
		t.Fatal("symlink traversal accepted")
	}
	if err := keypath.Outside(redirected, root); err == nil {
		t.Fatal("directory alias accepted")
	}
}

func TestManagedRequiresGeneratedIdentifier(t *testing.T) {
	for _, id := range []string{"prod", "", "0123456789012345678901234567890z"} {
		if keypath.Managed(filepath.Join("halro-keys", "managed-v1-"+id, "master.key")) {
			t.Errorf("explicit legacy user path treated as managed: %q", id)
		}
	}
}

func TestOutsideResolvesAliasOfNestedDirectory(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "data")
	sub := filepath.Join(root, "retained")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(sub, alias); err != nil {
		t.Fatal(err)
	}
	if err := keypath.Outside(filepath.Join(alias, "absent", "master.key"), root); err == nil {
		t.Fatal("alias into a subdirectory of the protected root was accepted")
	}
}
