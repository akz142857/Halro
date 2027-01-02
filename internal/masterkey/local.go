package masterkey

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/json"
	"errors"

	"github.com/akz142857/Halro/internal/vault"
)

const localAlgorithm = "aes-256-gcm-v1"

// LocalBinding comes from the authenticated instance and keyring, never
// from a path or slot-supplied file reference. DEK and wrapping generations
// are independent. A descriptor revision can change without rewrapping.
type LocalBinding struct {
	InstanceID string
	KeyVersion uint64
	Generation uint64
}

func (b LocalBinding) aad(p KeySlotPurpose) ([]byte, error) {
	if b.InstanceID == "" || b.KeyVersion == 0 || b.Generation == 0 || (p != KeySlotPrimary && p != KeySlotRecovery) {
		return nil, errors.New("invalid local slot binding")
	}
	// The ordered JSON tuple is part of the v1 on-disk format.
	return json.Marshal([]any{"halro.local", localAlgorithm, b.InstanceID, localID(p), p, "local", b.KeyVersion, b.Generation})
}

func localID(p KeySlotPurpose) string { return "local-" + string(p) }

// LoadLocalKey also rejects a zero-filled placeholder (for example, a
// length-only provisioned file). Random generation is still the operator's job.
func LoadLocalKey(path string) ([]byte, error) {
	key, err := vault.LoadPrivateKey(path)
	if err != nil {
		return nil, errors.New("local key unavailable: check private directory, ownership, permissions and mount")
	}
	if subtle.ConstantTimeCompare(key, make([]byte, vault.MasterKeySize)) == 1 {
		clear(key)
		return nil, errors.New("replace the empty local key with 32 random bytes")
	}
	return key, nil
}

func localCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != vault.MasterKeySize {
		return nil, errors.New("local key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (b LocalBinding) Wrap(p KeySlotPurpose, key, dek []byte) (PendingKeySlot, error) {
	aad, err := b.aad(p)
	if err != nil {
		return PendingKeySlot{}, err
	}
	if len(dek) != vault.MasterKeySize {
		return PendingKeySlot{}, errors.New("invalid local master key size")
	}
	aead, err := localCipher(key)
	if err != nil {
		return PendingKeySlot{}, err
	}
	return PendingKeySlot{ID: localID(p), Provider: "local", Purpose: p, KeyReference: localID(p), Algorithm: localAlgorithm, WrappedKey: aead.Seal(nil, nil, dek, aad)}, nil
}

func validLocalSlot(s KeySlot, p KeySlotPurpose) bool {
	return s.Purpose == p && s.ID == localID(p) && s.Provider == "local" && s.KeyReference == s.ID &&
		s.Algorithm == localAlgorithm && len(s.ProviderParameters) == 0 && len(s.WrappedKey) == 12+vault.MasterKeySize+16
}

// LocalSlot rejects mixed providers, additional slots and incomplete pairs,
// including malformed Recovery metadata when opening via Primary.
func LocalSlot(d KeySlotDescriptor, p KeySlotPurpose) (KeySlot, error) {
	if len(d.Slots) == 2 && d.ProductionReady() {
		a, ok := d.slot(localID(KeySlotPrimary))
		b, other := d.slot(localID(KeySlotRecovery))
		if ok && other && validLocalSlot(a, KeySlotPrimary) && validLocalSlot(b, KeySlotRecovery) {
			switch p {
			case KeySlotPrimary:
				return a, nil
			case KeySlotRecovery:
				return b, nil
			}
		}
	}
	return KeySlot{}, errors.New("invalid local custody descriptor")
}

type LocalUnwrapper struct {
	Binding LocalBinding
	Purpose KeySlotPurpose
	Path    string
}

func (u LocalUnwrapper) Unwrap(ctx context.Context, s KeySlot) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validLocalSlot(s, u.Purpose) {
		return nil, errors.New("unexpected local key slot")
	}
	aad, err := u.Binding.aad(u.Purpose)
	if err != nil {
		return nil, err
	}
	key, err := LoadLocalKey(u.Path)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return openLocalCiphertext(key, s.WrappedKey, aad)
}

// CheckBackupKey rejects role reuse without opening either external key file.
func (b LocalBinding) CheckBackupKey(d KeySlotDescriptor, key []byte) error {
	if len(key) != vault.MasterKeySize || subtle.ConstantTimeCompare(key, make([]byte, vault.MasterKeySize)) == 1 {
		return errors.New("provide an independent 32-byte random backup key")
	}
	for _, purpose := range []KeySlotPurpose{KeySlotPrimary, KeySlotRecovery} {
		slot, err := LocalSlot(d, purpose)
		if err != nil {
			return err
		}
		aad, err := b.aad(purpose)
		if err != nil {
			return err
		}
		candidate, err := openLocalCiphertext(key, slot.WrappedKey, aad)
		clear(candidate)
		if err == nil {
			return errors.New("backup key must be independent of both Local keys")
		}
	}
	return nil
}

func openLocalCiphertext(key, ciphertext, aad []byte) ([]byte, error) {
	aead, err := localCipher(key)
	if err != nil {
		return nil, err
	}
	dek, err := aead.Open(nil, nil, ciphertext, aad)
	if err != nil {
		return nil, errors.New("local key does not authenticate the configured slot")
	}
	return dek, nil
}
