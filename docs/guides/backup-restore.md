# Encrypted backup

Halro backups are offline, atomic, encrypted snapshots. Stop the server
before creating one; the command acquires the same exclusive data-directory
lock as the runtime and fails if another process owns the directory.

## What must survive a deployment

Halro is a single-writer service. Replacing a binary, image, container, or
Pod is safe only when the following state survives independently of that
workload:

- the complete `storage.data_dir`, including bbolt metadata, Ledger WAL, Audit,
  committed Usage files, and locally retained Provider objects;
- in File mode, the exact `storage.master_key.file`, stored outside the data
  directory;
- configuration and any referenced TLS or Metrics credential files.

Provider egress proxy definitions are bbolt application data and their optional
Basic Auth material is an internal Vault Credential. A complete encrypted backup
therefore preserves the definition, Provider reference, and encrypted secret as
one consistency unit. A restored host must still provide network reachability,
DNS, firewall rules, and required system trust roots for the proxy endpoint. A
proxy failure never makes a Provider fall back to direct egress.

The data directory is one consistency unit. Never restore only `halro.db`
or combine a database, WAL, Audit log, Usage tree, or Provider objects from
different snapshots. Configuration and credential mounts are desired state,
not substitutes for a data backup.

The encrypted archive contains the configuration copy, metadata snapshot,
fixed Ledger snapshot, Audit log, committed Usage manifest and its referenced
Parquet files, and every local Provider object referenced by the metadata
snapshot. A missing or unsafe referenced Provider object makes backup creation
fail closed. Uncommitted Usage files and orphan Provider-object temporary files
are not included.

The archive deliberately does **not** contain `master.key`, the backup key,
TLS private keys, Metrics bearer tokens, cloud workload-identity tokens, or
Recovery credentials.

> [!IMPORTANT]
> Keep three independently recoverable items: the encrypted `.hmbk` archive,
> its 32-byte backup key, and the matching File-mode Master Key (or the KMS
> permissions and keys needed by the archived Key Slot descriptor). Losing any
> one of them can make the backup unusable.

### Moving an existing File key

An upgrade preserves the configured paths, including relative paths resolved
from the process working directory. Keep the original service account,
working directory and mounts. Complete the binary upgrade separately. Moving
a key does not rotate it or protect copies someone already has.

1. Stop Halro and automatic restarts. Save the current binary, configuration,
   matching key generation and a verified offline backup. Rehearse a restore
   in isolation. Do not discard any key needed by a retained archive.
2. Copy the original key without overwriting anything to a private directory
   outside the working, configuration and data directories. Use a trusted
   service account, directory mode `0700`, file mode `0600`. Check the copy
   against the original privately. Change only `storage.master_key.file` in
   a configuration copy. In Docker the host source alone may need to change.
3. Run `config check` and offline `doctor` with that copy. Switch configuration
   and restart. Verify readiness, administrator access, an existing Gateway
   Key and settlement. A path change can be reversed with the previous config
   and original key against the same data generation.
4. Create and verify another backup. Once independent recovery is proven,
   remove remaining copies from the project under your retention policy.
   Check temporary files, TLS and Metrics secrets, old archives and snapshots.
   A path check cannot certify host mounts or identify every secret copy.
   If the original key escaped, rotate the master key and exposed credentials.

`make reset` only supports a verified legacy checkout with `./config.yaml`,
`./data/halro.db` and `./master.key`. To start over with an external key,
use a fresh project directory. Retire old data and keys independently.

### Creating and verifying an archive

Prepare separate writable locations. Select a private new key path, outside
the project, archive and master key directories. Use `--create-key` only
for initial creation. If a later operation fails after key creation, keep
the key and retry without that flag. Use a different output name every time.

```bash
mkdir -p /secure-backups
halro backup create --create-key \
  --config ./config.yaml \
  --output /secure-backups/halro-2026-07-31.hmbk \
  --key-file /secure-secrets/halro-backup.key

halro backup verify \
  --file /secure-backups/halro-2026-07-31.hmbk \
  --key-file /secure-secrets/halro-backup.key
```

Keep the 32-byte Backup Key in independent custody. Never reuse the Master
Key. Use an immutable or versioned store for the verified archive.

## Repository backup helper

Stop the server. For a new external key only, run

```bash
make backup BACKUP_DIR=/secure-backups \
  BACKUP_KEY_FILE=/secure-secrets/halro-backup.key CREATE_BACKUP_KEY=1
```

Omit `CREATE_BACKUP_KEY=1` for every scheduled run. The equivalent
`scripts/backup.sh` options are `--key-file` and the one-time `--create-key`.
The helper checks the offline instance with Doctor, creates an archive,
then verifies it. `CONFIG`, `BACKUP_NAME` and `BACKUP_DIR` remain supported.
The script uses an explicit `--key-file` first, then `BACKUP_KEY_FILE`.
Only when neither is set can an existing legacy `./backup.key` be used
with a warning. An empty setting or a missing key stops the job. Before upgrading automation, check its working directory,
mount and independent copy of each historical generation.

## Consistency boundary

The offline data lock is the backup barrier. Inside it Halro:

1. verifies the Audit checkpoint and records `backup.create`;
2. creates a transactionally consistent bbolt snapshot;
3. stages every sealed Ledger generation and its manifest beside the snapshot,
   so a sealed instance is archived with the whole of its accounting history
   rather than with the file it happens to be appending to;
4. takes an fsynced committed-prefix Ledger snapshot while holding the Ledger
   writer lock and records its exact generation/offset/sequence;
5. validates the Usage checkpoint against its embedded watermark;
6. verifies the committed Parquet manifest against the Ledger aggregate;
7. includes only Parquet files pinned by that manifest;
8. writes the encrypted archive to a same-directory temporary file;
9. `fsync`s it, atomically publishes it without overwriting an existing name,
   and `fsync`s the output directory.

The manifest stores only the Master Key SHA-256 fingerprint so a future restore
can reject the wrong Master Key before switching data.

Format v2 also records the WAL feature epoch/minimum reader, immutable pricing
state digest, pending pricing intent digest and count, and the Settlement
Parquet watermark. Restore rejects a cross-store mixture before publication.
Metadata schema v14 includes inert pricing Proposals in the pricing snapshot
digest; Proposal presence never changes the Gateway selection path.

The snapshot primitive permits append callers to queue while the writer lock is
held. A deterministic 100-writer test verifies that the backup contains only
complete records at or before the returned watermark; restore replays exactly
that prefix, while writes committed afterward remain only in the pre-restore
rollback directory. The public CLI remains deliberately offline in v1, so this
concurrency property is defense in depth for the epoch boundary rather than an
online-backup promise.

## Encryption and verification

The archive uses a domain-separated key and chunked AES-256-GCM. Every chunk
authenticates its sequence, length and final-state flag. A dedicated
authenticated final record detects truncation; verification also rejects
trailing bytes, unsafe paths, duplicate entries, symlinks, hard-linked source
files, checksum mismatches and unsupported schema versions.

`backup verify` is read-only and never prints file contents or keys.

Verification proves that the encrypted archive is authentic and complete. It
does not prove that the operator still controls the matching Master Key/KMS
identity or that the target environment can complete a restore. Perform
periodic restore drills in an isolated environment and retain the non-secret
Backup ID, manifest, binary version, result, and date as operational evidence.

## Upgrade procedure

Use this sequence for every binary or container-image upgrade:

1. retain the current binary/image digest and configuration;
2. stop Halro and confirm that it released the data-directory lock;
3. run `halro doctor --config ...` with the current binary;
4. create and verify a new encrypted backup;
5. run the new binary's `config check` against a copy of the configuration;
6. start exactly one new instance against the unchanged persistent state;
7. validate liveness, readiness, Admin system status, Metrics, one normal
   request, one streaming request, and Usage settlement.

Do not downgrade a data directory that a newer binary has migrated. Stop the
new binary and restore the pre-upgrade archive instead.

## Docker and Kubernetes storage layout

Mount a persistent **parent** directory and configure `storage.data_dir` as a
child of it:

```yaml
storage:
  data_dir: /var/lib/halro-volume/data
  metadata_file: halro.db
  master_key:
    mode: file
    file: /run/secrets/halro-master.key
```

```yaml
# Docker Compose fragment
services:
  halro:
    volumes:
      - halro-state:/var/lib/halro-volume
      - ./config.yaml:/etc/halro/config.yaml:ro
      - type: bind
        source: /srv/private/halro-a
        target: /run/secrets
        read_only: true
        bind:
          create_host_path: false

volumes:
  halro-state:
    external: true
```

Pre-create the external volume. Initialize once with a writable secret
directory and the effective service UID. For every container replacement,
reuse the original volume and mount the original secret directory read-only.
Use `serve` directly, never an unconditional initialization script. Inspect
the host paths too. A project-local `./secrets` is included in a project copy
even if the container sees it at `/run/secrets`. Stop the service for offline
tasks. Mount the archive and Backup Key separately only for those tasks.
File rotation requires a writable key directory for the offline job.
A single-file mount cannot be replaced atomically. Remount its containing
directory for that job, then recreate the service with a read-only directory.

If the development service needs `--allow-insecure-public-listen` for a
published Gateway port, use a separate offline configuration copy with
`server.gateway_listen: 127.0.0.1:8080` for Doctor, backup, restore and
rotation. Keep the storage paths identical. The offline commands validate
the configuration without the serving override. Restore with the target
configuration and confirm the serving configuration separately.

Do not set the volume mount point itself as `storage.data_dir`. Restore stages
and atomically renames the complete live directory within its parent; a mounted
directory cannot generally be renamed. The parent must be writable and the
staging and live directories must be on the same filesystem.

For Kubernetes, use a retained `ReadWriteOnce` PVC, mount it at
`/var/lib/halro-volume`, and keep `replicas: 1` with `strategy.type:
Recreate`. Do not configure an HPA or allow two Pods to write the same data
directory. `emptyDir` is suitable for `/tmp`, never for Halro state.

```yaml
spec:
  replicas: 1
  strategy:
    type: Recreate
  template:
    spec:
      containers:
        - name: halro
          volumeMounts:
            - name: state
              mountPath: /var/lib/halro-volume
      volumes:
        - name: state
          persistentVolumeClaim:
            claimName: halro-state
```

Kubernetes Secrets survive Pod replacement but are not disaster-recovery
copies: namespace deletion or control-plane loss can remove them. File-mode
initialization and key rotation also require atomic writes, while projected
Secret volumes are read-only. Use a separately protected writable key store
with an independent export/escrow procedure, or use the reviewed Key Slot/KMS
deployment model. Never initialize a new Master Key when attaching an existing
data PVC.

An offline Kubernetes backup workflow must scale/stop the Deployment, run a
one-shot Job that mounts the same PVC plus separate backup-key and output
locations, execute `backup create` followed by `backup verify`, publish the
verified archive, and then restore the Deployment. A CronJob racing the live
Pod will fail to acquire the exclusive lock and is not an online-backup design.

## Restore

Restore is offline and deliberately requires the verified Backup ID as a
destructive confirmation:

```bash
halro backup verify \
  --file /secure-backups/halro-2026-07-31.hmbk \
  --key-file /secure-secrets/halro-backup.key

halro backup restore \
  --config ./config.yaml \
  --file /secure-backups/halro-2026-07-31.hmbk \
  --key-file /secure-secrets/halro-backup.key \
  --confirm-backup-id bkp_0123456789abcdef0123456789abcdef
```

`halro restore` is an equivalent top-level alias with the same required
flags; `backup restore` remains available for command grouping compatibility.

The server must be stopped. Restore verifies the encrypted archive and exact
Master Key fingerprint, extracts only regular manifest-listed files into a
same-filesystem staging directory, opens/migrates bbolt, authenticates the
Vault check, replays WAL to the manifest watermark, verifies Audit and Parquet,
and appends a restore Audit event. It then holds locks on both live and staged
directories during an atomic directory rename.

The old live directory is preserved as the `previous_data_dir` returned in the
JSON result. Start and validate the restored server before deleting that
rollback directory. In File mode, `storage.master_key.file` must be outside `storage.data_dir`
because the Master Key is intentionally never packaged in a backup.

The result also reports `schema_version_before` from the authenticated backup
manifest and `schema_version_after` from the staged database after migration.
When they differ, the CLI prints the transition to stderr before the JSON
result; the migrated directory must not be opened with the older binary.

`restored_enabled_gateway_key_count` and
`restored_enabled_gateway_key_ids` identify every Gateway Key whose enabled
flag was restored. Treat this as a mandatory revocation review: a backup from
before a compromise response can restore a key that was disabled later. Before
accepting traffic, compare every listed ID with the incident/revocation ledger
and immediately revoke anything that must not return to service. Key IDs are
not secrets; plaintext Gateway Keys and hashes are never printed.

If restore rejects a historical archive because its Master Key differs, the
error shows shortened configured and manifest fingerprint prefixes and tells
which key generation to configure. For File mode, stop Halro, point
`storage.master_key.file` at the retired key recorded for that archive, and
retry the complete restore. Never copy only the old database or key into the
live directory.

After restore, run the following before accepting traffic:

```bash
halro doctor --config ./config.yaml
```

For proxy-bound Providers, also run an authenticated Provider connection test
after every restore. A changed outbound-path fingerprint automatically marks old
test evidence stale; an unchanged fingerprint still cannot prove that the restored
host has the same DNS, firewall, trust store, or observed exit IP. Confirm the
selected outbound did not use a final `DIRECT` fallback. Restoring a
schema-v38-or-newer data directory into
an older binary is unsupported: restore the complete pre-upgrade backup instead
of replacing only the executable or manually editing the schema version.

Then validate liveness, readiness, Audit, Admin authentication, Metrics,
Provider connectivity, normal and streaming requests, and Usage settlement.
Restored Admin sessions and pending MFA challenges are invalidated. Retain
`previous_data_dir` until validation and the rollback retention window finish.

If a Price Version was scheduled after the backup timestamp but is already due
at restore time, the affected Deployment enters pricing quarantine. The old
scheduled version is not allowed to resume traffic automatically. In Admin,
review its provenance and the Provider's current terms, then perform the
recently re-authenticated restore confirmation or create a valid successor.
The confirmation is appended to Audit.

### Recovering a File installation on a different host

1. Fence the original writer and disable automatic restarts before taking
   production traffic on the target. For a drill, isolate traffic and upstream
   access. Use a new empty target volume. A new Compose project name alone
   can still select the original explicitly named external volume.
2. Prepare a target configuration with the new absolute paths. Resolve old
   relative paths from the original working directory. Bring the archive
   and its Backup Key over separately. Compare the archive digest and the
   verified Backup ID with the source record. Verification can succeed
   before the Master Key arrives.
3. Provision the **same Master Key bytes** from independent custody. Point
   `storage.master_key.file` at its new location. Use the destination service
   identity (UID/GID 65532 in the official image), a `0700` directory and a
   `0600` file. Mount the key directory read-only. Skip `init`. Follow the
   offline restore procedure above. If the key is missing or mismatched,
   recover the matching generation before retrying.
4. Confirm `vault_verified`, the restored Gateway Key inventory and the
   reported Ledger sequence. For a populated Ledger, compare the sequence
   and authenticated chain head with the verified manifest before sending
   requests. Run `doctor`, `audit verify`, `ledger verify` and `usage verify`
   offline. An empty Ledger gives no authenticated history to compare.
   Investigate unexpected missing history before resuming service.
5. Check the [Docker healthcheck](operator-guide.md#optional-container-image) against the target's
   internal listener. Recreate only the service using the same mounts.
   Verify login and MFA, an existing Gateway Key, normal and streaming calls
   and settlement. Stop the service, then create and verify a new backup.

The [v0.22.2 drill report (Chinese)](../verification/cross-host-dr-v0.22.2.zh-CN.md)
records the checks and results for isolated hosts on one physical machine.

## Retention and restore drills

- create and verify a backup before every upgrade, migration, Master Key
  rotation, or destructive offline operation;
- keep multiple generations under a documented daily/weekly/monthly policy;
- monitor archive age, verification status, storage capacity, and upload
  failures;
- test restoration regularly with the exact release artifact and target
  identity; archive verification alone is insufficient;
- record which Master Key generation or KMS descriptor each historical backup
  needs, and never retire that key while a retained backup depends on it;
- do not delete the source PVC, old data directory, or previous image until the
  new instance and its backup have passed validation.

# AWS KMS / Key Slot 恢复说明

Key Slot 模式的 manifest 额外记录 `key_slot_descriptor_sha256`。`backup verify` 只验证外层认证和 manifest checksum，`restore_drill_verified` 固定为 `false`；只有在目标 Workload Identity 下完成 staging descriptor/allowlist、KMS unwrap、Vault Key Check 和全部域验证，才能声明可恢复。

Primary 与 Recovery 的完整操作顺序、CloudTrail 副作用和 break-glass 撤权要求见 [M11 AWS KMS 灾备 Runbook](../runbooks/m11-kms-disaster-recovery.md)。
