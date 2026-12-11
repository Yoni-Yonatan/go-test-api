#!/usr/bin/env sh
set -eu

# Creates an encrypted or plain PostgreSQL custom-format dump.
# Usage: DATABASE_URL=... BACKUP_DIR=./backups ./scripts/backup.sh

: "${DATABASE_URL:?DATABASE_URL is required}"
BACKUP_DIR="${BACKUP_DIR:-./backups}"
mkdir -p "$BACKUP_DIR"

TS="$(date -u +%Y%m%dT%H%M%SZ)"
DUMP_FILE="${BACKUP_DIR}/payments_${TS}.dump"

pg_dump --format=custom --no-owner --no-privileges --dbname="$DATABASE_URL" --file="$DUMP_FILE"
sha256sum "$DUMP_FILE" > "${DUMP_FILE}.sha256"

if [ -n "${BACKUP_GPG_RECIPIENT:-}" ]; then
  gpg --yes --batch --trust-model always --encrypt --recipient "$BACKUP_GPG_RECIPIENT" --output "${DUMP_FILE}.gpg" "$DUMP_FILE"
  rm -f "$DUMP_FILE"
  echo "Encrypted backup written to ${DUMP_FILE}.gpg"
else
  echo "Backup written to ${DUMP_FILE} (set BACKUP_GPG_RECIPIENT for GPG encryption)"
fi
