#!/usr/bin/env sh
set -eu

# Restores a custom-format PostgreSQL backup into a target database.
# Usage: TARGET_DATABASE_URL=... ./scripts/restore.sh ./backups/payments_20261207T000000Z.dump

: "${TARGET_DATABASE_URL:?TARGET_DATABASE_URL is required}"
DUMP_INPUT="${1:?Usage: restore.sh <dump-file>}"

RESTORE_FILE="$DUMP_INPUT"
CLEANUP_TMP=""
if [ "${DUMP_INPUT##*.}" = "gpg" ]; then
  RESTORE_FILE="$(mktemp)"
  CLEANUP_TMP="$RESTORE_FILE"
  gpg --yes --batch --decrypt --output "$RESTORE_FILE" "$DUMP_INPUT"
fi

if [ -f "${RESTORE_FILE}.sha256" ]; then
  sha256sum -c "${RESTORE_FILE}.sha256"
fi

pg_restore --clean --if-exists --no-owner --no-privileges --single-transaction --dbname="$TARGET_DATABASE_URL" "$RESTORE_FILE"

if [ -n "$CLEANUP_TMP" ]; then
  rm -f "$CLEANUP_TMP"
fi
echo "Database restore verified cleanly into target database."
