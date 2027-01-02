package bolt

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/akz142857/Halro/internal/masterkey"
)

// The high word is the minimum Local reader format. Keep ordinary File,
// KMS and HA schemas on their original sequence. Never silently advance
// the low word when a new migration is added.
const LocalSchemaVersion uint64 = 1<<32 | 44

var keyLocalCustody = []byte("local_custody")
var errLocalKeyMutation = errors.New("legacy key operations cannot change a sealed local instance")

// CheckCustodyProjection is the read-only equivalent of the structural
// checks in initialize. A schema number alone cannot prove a complete
// projection, especially between a File migration and its epoch publish.
func (s *Store) CheckCustodyProjection() error {
	return s.view(func(tx *Tx) error {
		if err := checkRequiredBuckets(tx); err != nil {
			return err
		}
		if tx.Bucket(bucketMeta).Get(keyJournalEpochPending) != nil {
			return errors.New("metadata journal epoch transition is unfinished: complete the original upgrade before changing custody")
		}
		return nil
	})
}

// CustodyInstanceID never seeds an identity during read-only preflight.
func (s *Store) CustodyInstanceID() (string, error) {
	raw, err := s.metaBytes(keyInstanceID)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", errors.New("empty custody instance identity")
	}
	return string(raw), nil
}

func (s *Store) LocalIdentity() (string, []byte, error) {
	id, err := s.CustodyInstanceID()
	if err != nil {
		return "", nil, err
	}
	seal, err := s.metaBytes(keyLocalCustody)
	return id, seal, err
}

// FinishLocalInitialization publishes the reader fence and sealed custody
// record together, only on an exclusively owned, unpublished candidate.
func (s *Store) FinishLocalInitialization(d masterkey.KeySlotDescriptor, seal []byte) error {
	if _, err := masterkey.LocalSlot(d, masterkey.KeySlotPrimary); err != nil {
		return err
	}
	if len(seal) == 0 || LocalSchemaVersion != (1<<32|schemaVersion) {
		return ErrSchemaVersionMismatch
	}
	encoded, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.update(func(tx *Tx) error {
		m := tx.Bucket(bucketMeta)
		version, _ := decodeUint64(m.Get(keySchemaVersion))
		if version != schemaVersion || m.Get(keyLocalCustody) != nil || len(m.Get(keyInstanceID)) == 0 || !bytes.Equal(m.Get(keyKeySlotDescriptor), encoded) {
			return errors.New("invalid local initialization candidate")
		}
		if err := m.Put(keyLocalCustody, seal); err != nil {
			return err
		}
		return m.Put(keySchemaVersion, binary.BigEndian.AppendUint64(nil, LocalSchemaVersion))
	})
}

var keyLocalOperations = []byte("local_operations")

func (s *Store) LocalOperations() ([]byte, error) {
	raw, err := s.metaBytes(keyLocalOperations)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return raw, err
}

// OpenLocalCandidate is for unpublished sibling trees only. Like
// OpenForWholeFilePublish, it writes the starting projection of a new epoch.
func OpenLocalCandidate(path string) (*Store, error) {
	s, err := OpenLocal(path, false)
	if err != nil {
		return nil, err
	}
	s.publishing = true
	return s, nil
}

// SealLocalCandidate changes only an unpublished projection. The receipt
// history is authenticated by the same vault seal as the descriptor.
func (s *Store) SealLocalCandidate(d masterkey.KeySlotDescriptor, k VaultKeyring, history []byte, seal []byte) error {
	if !s.publishing || k.Validate() != nil || k.ActiveFingerprint != d.MasterKeyFingerprint || len(k.RecoveryEnvelope) != 0 || len(seal) == 0 || !json.Valid(history) || LocalSchemaVersion != 1<<32|schemaVersion {
		return errLocalKeyMutation
	}
	if _, err := masterkey.LocalSlot(d, masterkey.KeySlotPrimary); err != nil {
		return err
	}
	desc, err := json.Marshal(d)
	if err != nil {
		return err
	}
	ring, err := json.Marshal(k)
	if err != nil {
		return err
	}
	return s.update(func(tx *Tx) error {
		m := tx.Bucket(bucketMeta)
		if (m.Get(keyLocalCustody) != nil) != s.local || len(m.Get(keyInstanceID)) == 0 || (!s.local && m.Get(keyKeySlotDescriptor) != nil) {
			return errLocalKeyMutation
		}
		for _, field := range []struct{ name, value []byte }{
			{keyLocalOperations, history}, {keyKeySlotDescriptor, desc}, {keyVaultKeyring, ring}, {keyLocalCustody, seal}, {keySchemaVersion, encodeUint64(LocalSchemaVersion)},
		} {
			if err := m.Put(field.name, field.value); err != nil {
				return err
			}
		}
		return nil
	})
}
