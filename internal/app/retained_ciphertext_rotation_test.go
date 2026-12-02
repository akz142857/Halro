package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/failurecapture"
	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/vault"
)

func TestFileMasterKeyRotationRefusesRetainedCaptureBeforeMutation(t *testing.T) {
	cfg, newKeyFile, _, _, oldKey, oldAuditKey := rotationFixture(t)
	defer clear(oldKey)
	defer clear(oldAuditKey)
	oldVault, err := vault.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	defer oldVault.Close()
	captures, err := failurecapture.Open(oldVault, failurecapture.Options{
		Root: filepath.Join(cfg.Storage.DataDir, "failures"), MaxBytes: 4096,
		MaxRecordsPerDay: 10, Retain: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := captures.Put(failurecapture.Record{
		RequestID: "req_rotation_guard", ProjectID: "project_rotation_guard",
		Outcome: "failed", Request: []byte(`{"prompt":"retained"}`),
	}); err != nil || !ok {
		t.Fatalf("put capture = %t, %v", ok, err)
	}

	if _, err := RotateMasterKey(context.Background(), cfg, newKeyFile); !errors.Is(err, errRetainedVaultCiphertext) {
		t.Fatalf("rotation error = %v, want retained ciphertext refusal", err)
	}
	activeKey, err := vault.LoadMasterKey(cfg.Storage.MasterKey.File)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(activeKey)
	if !bytes.Equal(activeKey, oldKey) {
		t.Fatal("refused rotation changed the active Master Key")
	}
	if _, found, err := captures.Get("req_rotation_guard", "project_rotation_guard"); err != nil || !found {
		t.Fatalf("retained capture changed after refusal: found=%t err=%v", found, err)
	}
}

func TestKMSMasterKeyRotationRefusesRetainedProviderObjectBeforeMutation(t *testing.T) {
	cfg, harness, oldKey, expectedNewKey, _, oldAuditKey := kmsRotationFixture(t)
	defer clear(oldKey)
	defer clear(expectedNewKey)
	defer clear(oldAuditKey)
	oldVault, err := vault.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	defer oldVault.Close()
	sealed, err := oldVault.EncryptResourceObject("response_guard:input", "project_rotation_guard", []byte("retained"))
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(cfg.Storage.DataDir, "provider-objects")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "response_guard.input"), sealed, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := rotateKMSMasterKeyWithOptions(context.Background(), cfg, kmsRotationOptions{
		factory: harness.factory, random: bytes.NewReader(expectedNewKey),
		operationID: "retained-ciphertext-guard",
	}); !errors.Is(err, errRetainedVaultCiphertext) {
		t.Fatalf("rotation error = %v, want retained ciphertext refusal", err)
	}
	metadata, err := openMetadataForTest(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer metadata.Close()
	activeKey, err := unlockKMSMasterKey(context.Background(), cfg, metadata, masterkey.KeySlotPrimary, harness.factory)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(activeKey)
	if !bytes.Equal(activeKey, oldKey) {
		t.Fatal("refused rotation changed the active KMS-backed Master Key")
	}
	if plaintext, err := oldVault.DecryptResourceObject("response_guard:input", "project_rotation_guard", sealed); err != nil || string(plaintext) != "retained" {
		t.Fatalf("retained provider object changed after refusal: %q %v", plaintext, err)
	}
	if err := metadata.Close(); err != nil {
		t.Fatal(err)
	}
	var purged RetainedCiphertextPurgeResult
	result, err := rotateKMSMasterKeyWithOptions(context.Background(), cfg, kmsRotationOptions{
		factory: harness.factory, random: bytes.NewReader(expectedNewKey),
		operationID: "retained-ciphertext-guard", purge: &purged,
	})
	if err != nil || purged.ProviderObjectFilesRemoved != 1 || result.NewKeyVersion != result.OldKeyVersion+1 {
		t.Fatalf("KMS rotation = %+v, purge = %+v, err = %v", result, purged, err)
	}
}

func TestPurgeRetainedCiphertextUnblocksEmergencyMasterKeyRotation(t *testing.T) {
	ctx := context.Background()
	cfg, newKeyFile, _, _, oldKey, oldAuditKey := rotationFixture(t)
	defer clear(oldKey)
	defer clear(oldAuditKey)
	oldVault, err := vault.New(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	defer oldVault.Close()
	captures, err := failurecapture.Open(oldVault, failurecapture.Options{
		Root: filepath.Join(cfg.Storage.DataDir, "failures"), MaxBytes: 4096,
		MaxRecordsPerDay: 10, Retain: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := captures.Put(failurecapture.Record{
		RequestID: "req_emergency_purge", ProjectID: "project_emergency",
		Outcome: "failed", Request: []byte(`{"prompt":"retained"}`),
	}); err != nil || !ok {
		t.Fatalf("put capture = %t, %v", ok, err)
	}

	store, err := openMetadataForTest(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	projects, err := store.ListProjects(ctx)
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects = %v, %v", projects, err)
	}
	deployments, err := store.ListDeployments(ctx)
	if err != nil || len(deployments) != 1 {
		t.Fatalf("deployments = %v, %v", deployments, err)
	}
	project, deployment := projects[0], deployments[0]
	const fileID = "file_emergency_purge"
	const objectName = fileID + ".content"
	objectDir := filepath.Join(cfg.Storage.DataDir, "provider-objects")
	if err := os.MkdirAll(objectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sealed, err := oldVault.EncryptResourceObject(fileID+":content", project.ID, []byte("retained file"))
	if err != nil {
		t.Fatal(err)
	}
	objectPath := filepath.Join(objectDir, objectName)
	if err := os.WriteFile(objectPath, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := store.PutProviderResource(ctx, domain.ProviderResource{
		ID: fileID, Kind: domain.ResourceFile, ProjectID: project.ID,
		ProviderID: deployment.ProviderID, DeploymentID: deployment.ID, ProfileID: deployment.ProfileID, PublicModel: "chat",
		CreationStatus: "completed", Status: "uploaded", ObjectPath: objectName,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := RotateMasterKey(ctx, cfg, newKeyFile); !errors.Is(err, errRetainedVaultCiphertext) {
		t.Fatalf("expected retained ciphertext refusal before purge, got %v", err)
	}
	if _, purged, err := RotateMasterKeyWithPurge(ctx, cfg, newKeyFile+".missing", ""); err == nil || purged != (RetainedCiphertextPurgeResult{}) {
		t.Fatalf("rotation with missing key: purged=%+v, err=%v", purged, err)
	}
	if _, err := os.Stat(objectPath); err != nil {
		t.Fatalf("key preflight removed the existing object: %v", err)
	}
	result, purged, err := RotateMasterKeyWithPurge(ctx, cfg, newKeyFile, "")
	if err != nil {
		t.Fatalf("RotateMasterKeyWithPurge failed: %v", err)
	}
	if purged.FailureFilesRemoved == 0 || purged.ProviderObjectFilesRemoved != 1 || purged.ProviderResourceRowsRemoved != 1 || result.NewKeyVersion != result.OldKeyVersion+1 {
		t.Fatalf("rotation = %+v, purge = %+v", result, purged)
	}
	if _, err := os.Stat(objectPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purged object stat = %v, want not found", err)
	}
	store, err = openMetadataForTest(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.ProviderResource(ctx, project.ID, fileID); !errors.Is(err, boltstore.ErrNotFound) {
		t.Fatalf("purged resource lookup = %v, want not found", err)
	}
}
