package masterkey

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalBindingAuthenticatesIndependentGenerations(t *testing.T) {
	b := LocalBinding{InstanceID: "ins_test", KeyVersion: 7, Generation: 1}
	aad, err := b.aad(KeySlotPrimary)
	if err != nil || string(aad) != `["halro.local","aes-256-gcm-v1","ins_test","local-primary","primary","local",7,1]` {
		t.Fatalf("v1 AAD changed: %s %v", aad, err)
	}
	key, dek := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	path := filepath.Join(t.TempDir(), "primary")
	if err := os.Chmod(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, key, 0600); err != nil {
		t.Fatal(err)
	}
	pending, err := b.Wrap(KeySlotPrimary, key, dek)
	if err != nil {
		t.Fatal(err)
	}
	another, err := b.Wrap(KeySlotPrimary, key, dek)
	if err != nil || bytes.Equal(another.WrappedKey, pending.WrappedKey) {
		t.Fatal("missing randomized wrapping")
	}
	slot := KeySlot{ID: pending.ID, Provider: pending.Provider, KeyReference: pending.KeyReference, Purpose: pending.Purpose, Algorithm: pending.Algorithm, WrappedKey: pending.WrappedKey}
	u := LocalUnwrapper{Binding: b, Purpose: KeySlotPrimary, Path: path}
	got, err := u.Unwrap(t.Context(), slot)
	if err != nil || !bytes.Equal(got, dek) {
		t.Fatal("round trip failed", err)
	}
	for _, change := range []func(*LocalUnwrapper, *KeySlot){
		func(u *LocalUnwrapper, s *KeySlot) { u.Binding.InstanceID = "ins_other" },
		func(u *LocalUnwrapper, s *KeySlot) { u.Binding.KeyVersion++ },
		func(u *LocalUnwrapper, s *KeySlot) { u.Binding.Generation++ },
		func(u *LocalUnwrapper, s *KeySlot) {
			u.Purpose = KeySlotRecovery
			s.Purpose = u.Purpose
			s.ID = localID(u.Purpose)
			s.KeyReference = s.ID
		},
		func(_ *LocalUnwrapper, s *KeySlot) { s.ID = "other" },
		func(_ *LocalUnwrapper, s *KeySlot) { s.Provider = "aws-kms" },
		func(_ *LocalUnwrapper, s *KeySlot) { s.Algorithm = "v0" },
		func(_ *LocalUnwrapper, s *KeySlot) { s.KeyReference = path },
		func(_ *LocalUnwrapper, s *KeySlot) { s.ProviderParameters = map[string]string{"path": path} },
		func(_ *LocalUnwrapper, s *KeySlot) { s.WrappedKey = s.WrappedKey[:17] },
		func(_ *LocalUnwrapper, s *KeySlot) { s.WrappedKey[15] ^= 1 },
	} {
		changed, copy := u, cloneKeySlot(slot)
		change(&changed, &copy)
		if k, err := changed.Unwrap(t.Context(), copy); err == nil || len(k) > 0 {
			t.Fatal("invalid slot accepted")
		}
	}
}
