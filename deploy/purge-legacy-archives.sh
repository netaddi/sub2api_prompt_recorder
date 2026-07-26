#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "purge-legacy-archives.sh must run as root" >&2
	exit 1
fi
if [ "${CONFIRM_PURGE_LEGACY_PROMPTS:-}" != "YES" ]; then
	echo "set CONFIRM_PURGE_LEGACY_PROMPTS=YES to confirm irreversible archive removal" >&2
	exit 1
fi

STATE_DIR=/var/lib/sub2api-prompt-recorder
ARCHIVE_DIR=$STATE_DIR/logs
DATABASE_PATH=$STATE_DIR/prompt-history.sqlite3
BACKUP_ROOT=/opt/sub2api-prompt-stack/migration-backups
WORK_ROOT=/opt/sub2api-prompt-stack/work
REPLICA_MARKER=/etc/sub2api-prompt-replicas-present
RECORDER_ENV=/etc/sub2api-prompt-recorder.env
MIGRATOR=/usr/local/bin/sub2api-prompt-log-migrate
LOCK_FILE=/run/lock/sub2api-prompt-stack.lock
RECORDER_SERVICE=sub2api-prompt-recorder.service
VIEWER_SERVICE=sub2api-prompt-history-viewer.service
VERIFY_DIR=
PRIVATE_DIR=
TEMP_MARKER=
TEMP_ENV=
SERVICES_CAPTURED=0
RECORDER_WAS_ACTIVE=0
VIEWER_WAS_ACTIVE=0

read_environment_value() {
	environment_file=$1
	environment_key=$2
	awk -v key="$environment_key" '
		index($0, key "=") == 1 {
			count++
			value = substr($0, length(key) + 2)
		}
		END {
			if (count > 1) {
				exit 2
			}
			if (count == 1) {
				print value
			}
		}
	' "$environment_file"
}

wait_for_health() {
	service=$1
	url=$2
	attempt=0
	while [ "$attempt" -lt 30 ]; do
		if systemctl is-active --quiet "$service" &&
			curl -fsS --max-time 3 "$url" >/dev/null; then
			return 0
		fi
		attempt=$((attempt + 1))
		sleep 1
	done
	systemctl --no-pager --full status "$service" >&2 || true
	journalctl -u "$service" -n 80 --no-pager >&2 || true
	return 1
}

stop_and_confirm() {
	service=$1
	if ! systemctl stop "$service"; then
		echo "failed to stop $service" >&2
		return 1
	fi
	if systemctl is-active --quiet "$service"; then
		echo "$service is still active after stop" >&2
		return 1
	fi
}

restart_original_services() {
	restart_failed=0
	if [ "$RECORDER_WAS_ACTIVE" -eq 1 ]; then
		if systemctl start "$RECORDER_SERVICE"; then
			wait_for_health "$RECORDER_SERVICE" http://127.0.0.1:58800/healthz ||
				restart_failed=1
		else
			restart_failed=1
		fi
	fi
	if [ "$VIEWER_WAS_ACTIVE" -eq 1 ]; then
		if systemctl start "$VIEWER_SERVICE"; then
			wait_for_health "$VIEWER_SERVICE" http://127.0.0.1:58801/healthz ||
				restart_failed=1
		else
			restart_failed=1
		fi
	fi
	return "$restart_failed"
}

destroy_verify_directory() {
	if [ -z "$VERIFY_DIR" ]; then
		return 0
	fi
	case "$VERIFY_DIR" in
		"$STATE_DIR"/.legacy-verify.*) ;;
		*)
			echo "refusing to remove an unexpected verification directory: $VERIFY_DIR" >&2
			return 1
			;;
	esac
	if [ -L "$VERIFY_DIR" ] || [ ! -d "$VERIFY_DIR" ]; then
		echo "verification directory is missing or unsafe: $VERIFY_DIR" >&2
		return 1
	fi
	if ! find "$VERIFY_DIR" -xdev -type f -exec shred -n 1 -z -u -- {} +; then
		echo "could not securely remove the temporary verification database" >&2
		return 1
	fi
	if ! remaining_verify_entry=$(find "$VERIFY_DIR" -xdev -mindepth 1 -print -quit); then
		echo "could not inspect the temporary verification directory after removal" >&2
		return 1
	fi
	if [ -n "$remaining_verify_entry" ]; then
		echo "temporary verification data remains after secure removal" >&2
		return 1
	fi
	if ! rmdir "$VERIFY_DIR"; then
		echo "could not remove the empty temporary verification directory" >&2
		return 1
	fi
	VERIFY_DIR=
}

cleanup() {
	cleanup_status=$?
	trap - EXIT HUP INT TERM
	set +e
	if ! destroy_verify_directory; then
		cleanup_status=1
	fi
	if [ -n "$TEMP_MARKER" ]; then
		rm -f "$TEMP_MARKER" || cleanup_status=1
	fi
	if [ -n "$TEMP_ENV" ]; then
		rm -f "$TEMP_ENV" || cleanup_status=1
	fi
	if [ -n "$PRIVATE_DIR" ] && [ -d "$PRIVATE_DIR" ]; then
		rm -rf "$PRIVATE_DIR" || cleanup_status=1
	fi
	if [ "$SERVICES_CAPTURED" -eq 1 ]; then
		if ! restart_original_services; then
			cleanup_status=1
		fi
	fi
	exit "$cleanup_status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

for command in awk curl find flock install journalctl mktemp python3 rmdir runuser shred sync systemctl; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "required command is missing: $command" >&2
		exit 1
	fi
done

exec 9>"$LOCK_FILE"
if ! flock -n 9; then
	echo "another prompt stack deployment or purge is already running" >&2
	exit 1
fi

if [ ! -f "$RECORDER_ENV" ] || [ -L "$RECORDER_ENV" ]; then
	echo "recorder environment file is missing or unsafe" >&2
	exit 1
fi
configured_database=$(read_environment_value "$RECORDER_ENV" DB_PATH)
configured_archive=$(read_environment_value "$RECORDER_ENV" LEGACY_ARCHIVE_DIR)
configured_marker=$(read_environment_value "$RECORDER_ENV" LEGACY_REPLICA_MARKER)
retention_days=$(read_environment_value "$RECORDER_ENV" RETENTION_DAYS)
if [ "$configured_database" != "$DATABASE_PATH" ]; then
	echo "refusing to purge an unmanaged database path: ${configured_database:-missing}" >&2
	exit 1
fi
if [ -n "$configured_archive" ] && [ "$configured_archive" != "$ARCHIVE_DIR" ]; then
	echo "refusing to purge an unmanaged legacy archive path: $configured_archive" >&2
	exit 1
fi
if [ -n "$configured_marker" ] && [ "$configured_marker" != "$REPLICA_MARKER" ]; then
	echo "refusing to replace an unmanaged replica marker: $configured_marker" >&2
	exit 1
fi
case "$retention_days" in
	'' | *[!0-9]*)
		echo "RETENTION_DAYS is missing or invalid" >&2
		exit 1
		;;
esac
if [ ! -f "$DATABASE_PATH" ] || [ -L "$DATABASE_PATH" ]; then
	echo "deduplicated prompt database is missing or unsafe" >&2
	exit 1
fi
if [ ! -d "$STATE_DIR" ] || [ -L "$STATE_DIR" ]; then
	echo "prompt state directory is missing or unsafe" >&2
	exit 1
fi
if [ ! -x "$MIGRATOR" ] || [ -L "$MIGRATOR" ]; then
	echo "prompt database verifier is missing or unsafe" >&2
	exit 1
fi

TEMP_MARKER=$(mktemp "${REPLICA_MARKER}.new.XXXXXX")
printf '%s\n' 'legacy prompt replicas remain' >"$TEMP_MARKER"
chown root:root "$TEMP_MARKER"
chmod 0644 "$TEMP_MARKER"
mv -f "$TEMP_MARKER" "$REPLICA_MARKER"
TEMP_MARKER=
sync "$REPLICA_MARKER"

TEMP_ENV=$(mktemp "${RECORDER_ENV}.new.XXXXXX")
awk '
	!/^LEGACY_ARCHIVE_DIR=/ &&
	!/^LEGACY_REPLICA_MARKER=/ { print }
' "$RECORDER_ENV" >"$TEMP_ENV"
printf 'LEGACY_ARCHIVE_DIR=%s\n' "$ARCHIVE_DIR" >>"$TEMP_ENV"
printf 'LEGACY_REPLICA_MARKER=%s\n' "$REPLICA_MARKER" >>"$TEMP_ENV"
install -o root -g root -m 0600 "$TEMP_ENV" "$RECORDER_ENV"
rm -f "$TEMP_ENV"
TEMP_ENV=

if [ -d "$BACKUP_ROOT" ]; then
	if ! failed_database_dir=$(find "$BACKUP_ROOT" \
		\( -type d -o -type l \) -name failed-dedup-database -print -quit); then
		echo "could not inspect migration backups for prompt database replicas" >&2
		exit 1
	fi
	if [ -n "$failed_database_dir" ]; then
		echo "a failed migration database may contain requests absent from the active database: $failed_database_dir" >&2
		echo "replica protection remains enabled; reconcile this database manually" >&2
		exit 1
	fi
fi
if [ -d "$WORK_ROOT" ]; then
	if ! orphan_database=$(find "$WORK_ROOT" \
		\( -type f -o -type l \) -name '*.sqlite3*' -print -quit); then
		echo "could not inspect deployment work files for prompt database replicas" >&2
		exit 1
	fi
	if [ -n "$orphan_database" ]; then
		echo "an unclassified prompt database remains in the deployment work area: $orphan_database" >&2
		echo "replica protection remains enabled" >&2
		exit 1
	fi
fi

if systemctl is-active --quiet "$RECORDER_SERVICE"; then
	RECORDER_WAS_ACTIVE=1
fi
if systemctl is-active --quiet "$VIEWER_SERVICE"; then
	VIEWER_WAS_ACTIVE=1
fi
SERVICES_CAPTURED=1
stop_failed=0
stop_and_confirm "$VIEWER_SERVICE" || stop_failed=1
stop_and_confirm "$RECORDER_SERVICE" || stop_failed=1
if [ "$stop_failed" -ne 0 ]; then
	echo "could not establish a stable prompt database for archive verification" >&2
	exit 1
fi
if [ ! -d "$ARCHIVE_DIR" ] || [ -L "$ARCHIVE_DIR" ]; then
	echo "legacy archive directory is missing or unsafe" >&2
	exit 1
fi
chown root:prompt-recorder "$ARCHIVE_DIR"
chmod 0750 "$ARCHIVE_DIR"

for stale_verify_dir in "$STATE_DIR"/.legacy-verify.*; do
	if [ ! -e "$stale_verify_dir" ] && [ ! -L "$stale_verify_dir" ]; then
		continue
	fi
	VERIFY_DIR=$stale_verify_dir
	if ! destroy_verify_directory; then
		exit 1
	fi
done
if ! unknown_state_database=$(find "$STATE_DIR" -xdev \
	\( -type f -o -type l \) -name '*.sqlite3*' \
	! -path "$DATABASE_PATH" \
	! -path "$DATABASE_PATH-wal" \
	! -path "$DATABASE_PATH-shm" \
	! -path "$DATABASE_PATH.writer.lock" \
	-print -quit); then
	echo "could not inspect the prompt state directory for database replicas" >&2
	exit 1
fi
if [ -n "$unknown_state_database" ]; then
	echo "an unclassified prompt database remains in the state directory: $unknown_state_database" >&2
	echo "replica protection remains enabled" >&2
	exit 1
fi

archive_count=$(python3 - "$ARCHIVE_DIR" <<'PY'
import os
import sys

archive_dir = sys.argv[1]
if not os.path.exists(archive_dir):
    print(0)
    raise SystemExit
if os.path.islink(archive_dir) or not os.path.isdir(archive_dir):
    raise SystemExit("legacy archive directory is not a safe directory")
count = 0
with os.scandir(archive_dir) as entries:
    for entry in entries:
        if entry.is_symlink() or not entry.is_file(follow_symlinks=False):
            raise SystemExit(f"unsafe legacy archive entry: {entry.name}")
        if not (
            entry.name.endswith(".jsonl.zst")
            or entry.name.endswith(".jsonl.zst.partial")
        ):
            raise SystemExit(f"unclassified legacy archive entry: {entry.name}")
        count += 1
print(count)
PY
)

PRIVATE_DIR=$(mktemp -d /run/sub2api-prompt-purge.XXXXXX)
chmod 0700 "$PRIVATE_DIR"
if [ "$archive_count" -gt 0 ]; then
	VERIFY_DIR=$(mktemp -d "$STATE_DIR/.legacy-verify.XXXXXX")
	chown prompt-recorder:prompt-recorder "$VERIFY_DIR"
	chmod 0750 "$VERIFY_DIR"
	VERIFY_DATABASE=$VERIFY_DIR/prompt-history.sqlite3
	VERIFY_REPORT=$PRIVATE_DIR/import-report.json
	runuser -u prompt-recorder -- \
		"$MIGRATOR" import \
		--source-dir "$ARCHIVE_DIR" \
		--target "$VERIFY_DATABASE" \
		--batch-size 1000 \
		--max-record-bytes 4194304 >"$VERIFY_REPORT"
	runuser -u prompt-recorder -- \
		"$MIGRATOR" verify \
		--target "$DATABASE_PATH" \
		--max-record-bytes 4194304 >/dev/null
	python3 - \
		"$VERIFY_REPORT" \
		"$archive_count" \
		"$DATABASE_PATH" \
		"$VERIFY_DATABASE" \
		"$retention_days" <<'PY'
import json
import sqlite3
import sys
import time

report_path, archive_count, current_path, imported_path, retention_days = sys.argv[1:]
with open(report_path, encoding="utf-8") as handle:
    report = json.load(handle)
migration = report.get("migration", {})
if int(migration.get("source_files", -1)) != int(archive_count):
    raise SystemExit("legacy source file count changed during verification")
if int(migration.get("input_requests", 0)) < 1:
    raise SystemExit("legacy archives contain no importable prompt requests")

days = int(retention_days)
cutoff_ns = -(1 << 63) if days == 0 else time.time_ns() - days * 86400 * 1_000_000_000
connection = sqlite3.connect(f"file:{current_path}?mode=ro", uri=True, timeout=20)
try:
    connection.execute(
        "ATTACH DATABASE ? AS imported",
        (f"file:{imported_path}?mode=ro",),
    )
    connection.execute("PRAGMA query_only=ON")
    missing_records = connection.execute(
        """
        SELECT COUNT(*)
          FROM imported.records AS old
         WHERE EXISTS (
                   SELECT 1
                     FROM imported.occurrences AS old_occurrence
                    WHERE old_occurrence.record_pk = old.record_pk
                      AND old_occurrence.received_at_ns >= ?
               )
           AND NOT EXISTS (
                   SELECT 1
                     FROM main.records AS current
                    WHERE current.dedup_key = old.dedup_key
                      AND current.id = old.id
                      AND current.total_count >= old.total_count
                      AND current.request_kind = old.request_kind
                      AND current.model = old.model
                      AND current.prompt_sha256 = old.prompt_sha256
                      AND current.dedup_content_sha256 = old.dedup_content_sha256
                      AND current.prompt_bytes = old.prompt_bytes
                      AND current.prompt_runes = old.prompt_runes
               )
        """,
        (cutoff_ns,),
    ).fetchone()[0]
    missing_occurrences = connection.execute(
        """
        SELECT COUNT(*)
          FROM imported.occurrences AS old_occurrence
          JOIN imported.records AS old_record
            ON old_record.record_pk = old_occurrence.record_pk
          JOIN imported.sources AS old_source
            ON old_source.source_id = old_occurrence.source_id
         WHERE old_occurrence.received_at_ns >= ?
           AND NOT EXISTS (
                   SELECT 1
                     FROM main.records AS current_record
                     JOIN main.occurrences AS current_occurrence
                       ON current_occurrence.record_pk = current_record.record_pk
                     JOIN main.sources AS current_source
                       ON current_source.source_id = current_occurrence.source_id
                    WHERE current_record.dedup_key = old_record.dedup_key
                      AND current_occurrence.occurrence_no = old_occurrence.occurrence_no
                      AND current_occurrence.received_at_ns = old_occurrence.received_at_ns
                      AND current_source.remote_ip = old_source.remote_ip
                      AND current_source.user_agent = old_source.user_agent
               )
        """,
        (cutoff_ns,),
    ).fetchone()[0]
    if missing_records or missing_occurrences:
        raise SystemExit(
            "active database does not exactly retain "
            f"{missing_records} archive records and {missing_occurrences} occurrences"
        )
finally:
    connection.close()
PY
else
	verification=$(runuser -u prompt-recorder -- \
		"$MIGRATOR" verify \
		--target "$DATABASE_PATH" \
		--max-record-bytes 4194304)
	printf '%s' "$verification" | python3 -c '
import json
import sys

verification = json.load(sys.stdin).get("verification", {})
if int(verification.get("unique_records", 0)) < 1:
    raise SystemExit("refusing to clear replica protection for an empty active database")
if int(verification.get("retained_requests", 0)) < int(verification["unique_records"]):
    raise SystemExit("active prompt database counters are inconsistent")
'
	unset verification
fi

if [ -d "$ARCHIVE_DIR" ]; then
	for archive_path in "$ARCHIVE_DIR"/*.jsonl.zst "$ARCHIVE_DIR"/*.jsonl.zst.partial; do
		if [ ! -e "$archive_path" ] && [ ! -L "$archive_path" ]; then
			continue
		fi
		if [ -L "$archive_path" ] || [ ! -f "$archive_path" ]; then
			echo "unsafe legacy archive appeared during purge: $archive_path" >&2
			exit 1
		fi
		shred -n 1 -z -u -- "$archive_path"
	done
fi

remaining_archives=$(python3 - "$ARCHIVE_DIR" <<'PY'
import os
import sys

archive_dir = sys.argv[1]
if not os.path.isdir(archive_dir) or os.path.islink(archive_dir):
    raise SystemExit("legacy archive directory is missing or unsafe after purge")
with os.scandir(archive_dir) as entries:
    for entry in entries:
        print(entry.path)
        break
PY
)
if [ -n "$remaining_archives" ]; then
	echo "one or more legacy prompt archives remain after purge" >&2
	exit 1
fi
sync "$ARCHIVE_DIR"

if ! destroy_verify_directory; then
	exit 1
fi
if [ -d "$BACKUP_ROOT" ]; then
	if ! failed_database_dir=$(find "$BACKUP_ROOT" \
		\( -type d -o -type l \) -name failed-dedup-database -print -quit); then
		exit 1
	fi
	if [ -n "$failed_database_dir" ]; then
		echo "a failed migration database appeared during purge; replica protection remains enabled" >&2
		exit 1
	fi
fi
if [ -d "$WORK_ROOT" ]; then
	if ! orphan_database=$(find "$WORK_ROOT" \
		\( -type f -o -type l \) -name '*.sqlite3*' -print -quit); then
		exit 1
	fi
	if [ -n "$orphan_database" ]; then
		echo "a prompt database appeared in the deployment work area; replica protection remains enabled" >&2
		exit 1
	fi
fi
if ! unknown_state_database=$(find "$STATE_DIR" -xdev \
	\( -type f -o -type l \) -name '*.sqlite3*' \
	! -path "$DATABASE_PATH" \
	! -path "$DATABASE_PATH-wal" \
	! -path "$DATABASE_PATH-shm" \
	! -path "$DATABASE_PATH.writer.lock" \
	-print -quit); then
	exit 1
fi
if [ -n "$unknown_state_database" ]; then
	echo "a prompt database appeared in the state directory; replica protection remains enabled" >&2
	exit 1
fi

rm -f "$REPLICA_MARKER"
sync
if ! restart_original_services; then
	echo "legacy replicas were removed, but one or more prompt services did not restart" >&2
	exit 1
fi
SERVICES_CAPTURED=0
echo "securely removed $archive_count legacy prompt archives; replica protection disabled"
