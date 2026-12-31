#!/usr/bin/env bash

set -euo pipefail

usage() {
  cat <<'EOF'
Usage: scripts/backup.sh [options]

Create and immediately verify an offline encrypted Halro backup.

Options:
  --binary PATH       Halro binary (default: ./bin/halro)
  --config PATH       Halro config (default: ./config.yaml)
  --output-dir PATH   Backup archive directory (default: ./backups)
  --key-file PATH     Dedicated 32-byte Backup Key (default: BACKUP_KEY_FILE, then existing ./backup.key)
  --create-key        Create a new key at an explicit external path, once
  --name NAME         Archive filename without .hmbk (default: UTC timestamp)
  -h, --help          Show this help

Stop Halro first. Scheduled runs must use an existing key. Keep each key
separately from the archive, instance and Master Key.
EOF
}

binary=./bin/halro
config=./config.yaml
output_dir=./backups
key_file=${BACKUP_KEY_FILE-}
create_key=false
backup_name=

while (($# > 0)); do
  case "$1" in
    --binary|--config|--output-dir|--key-file|--name)
      if (($# < 2)) || [[ -z "$2" ]]; then
        echo "missing value for $1" >&2
        usage >&2
        exit 2
      fi
      case "$1" in
        --binary) binary=$2 ;;
        --config) config=$2 ;;
        --output-dir) output_dir=$2 ;;
        --key-file) key_file=$2 ;;
        --name) backup_name=$2 ;;
      esac
      shift 2
      ;;
    --create-key) create_key=true; shift ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ ! -x "$binary" ]]; then
  echo "Halro binary is not executable: $binary" >&2
  exit 1
fi
if [[ ! -f "$config" ]]; then
  echo "Halro config does not exist: $config" >&2
  exit 1
fi
if [[ -z "$key_file" ]]; then
  if [[ -n "${BACKUP_KEY_FILE+x}" || "$create_key" == true || ! -f ./backup.key ]]; then
    echo "Set --key-file or BACKUP_KEY_FILE to an independent backup key. For initial creation only, also pass --create-key or CREATE_BACKUP_KEY=1." >&2
    exit 2
  fi
  key_file=./backup.key
fi
if [[ "$create_key" == true ]]; then
  if [[ -e "$key_file" || -L "$key_file" ]]; then
    echo "Refusing to overwrite an existing backup key. Retry without --create-key." >&2
    exit 1
  fi
elif [[ ! -f "$key_file" ]]; then
  echo "Backup key missing. Restore the matching key or check its mount. No key was created." >&2
  exit 1
fi

if [[ -z "$backup_name" ]]; then
  backup_name="halro-$(date -u +%Y%m%dT%H%M%SZ)"
fi
if [[ "$backup_name" == */* || "$backup_name" == "." || "$backup_name" == ".." ]]; then
  echo "Backup name must be a filename without path components" >&2
  exit 1
fi
backup_name=${backup_name%.hmbk}
if [[ -z "$backup_name" ]]; then
  echo "Backup name must not be empty" >&2
  exit 1
fi
archive="$output_dir/$backup_name.hmbk"

if [[ -e "$archive" ]]; then
  echo "Backup archive already exists: $archive" >&2
  exit 1
fi

echo "Running offline diagnostics..." >&2
"$binary" doctor --config "$config" >/dev/null

mkdir -p "$output_dir"
echo "Creating encrypted backup: $archive" >&2
set -- backup create
if [[ "$create_key" == true ]]; then
  set -- "$@" --create-key
fi
"$binary" "$@" \
  --config "$config" \
  --output "$archive" \
  --key-file "$key_file"
if [[ ! -f "$archive" ]]; then
  echo "Backup command returned without publishing the archive: $archive" >&2
  exit 1
fi

echo "Verifying encrypted backup..." >&2
"$binary" backup verify \
  --file "$archive" \
  --key-file "$key_file"

echo "Backup created and verified: $archive" >&2
echo "Backup Key: $key_file (store independently; it is not embedded in the archive)" >&2
