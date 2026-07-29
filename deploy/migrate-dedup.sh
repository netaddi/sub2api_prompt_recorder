#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "migrate-dedup.sh must run as root" >&2
	exit 1
fi

RELEASE_DIR=${1:-/var/tmp/sub2api-prompt-dedup-release}
STATE_DIR=/var/lib/sub2api-prompt-recorder
LEGACY_LOG_DIR=$STATE_DIR/logs
DATABASE_PATH=$STATE_DIR/prompt-history.sqlite3
REPLICA_MARKER=/etc/sub2api-prompt-replicas-present
RECORDER_ENV=/etc/sub2api-prompt-recorder.env
VIEWER_ENV=/etc/sub2api-prompt-history-viewer.env
RECORDER_UNIT=/etc/systemd/system/sub2api-prompt-recorder.service
VIEWER_UNIT=/etc/systemd/system/sub2api-prompt-history-viewer.service
RECORDER_BINARY=/usr/local/bin/sub2api-prompt-recorder
VIEWER_BINARY=/usr/local/bin/sub2api-prompt-history-viewer
MIGRATOR_BINARY=/usr/local/bin/sub2api-prompt-log-migrate
MAINTAIN_BINARY=/usr/local/sbin/sub2api-prompt-stack-maintain
REDEPLOY_BINARY=/usr/local/sbin/sub2api-prompt-stack-redeploy
LKG_DIR=/opt/sub2api-prompt-stack/last-known-good
WORK_ROOT=/opt/sub2api-prompt-stack/work
BACKUP_ROOT=/opt/sub2api-prompt-stack/migration-backups
LOCK_FILE=/run/lock/sub2api-prompt-stack.lock
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
BACKUP_DIR=$BACKUP_ROOT/$STAMP-$$
SUCCESS=0
BACKUP_READY=0
MIGRATION_CANARY_RECORD_ID=
MIGRATION_CANARY_MARKER=
MIGRATION_CANARY_OWNED=0

require_regular_file() {
	path=$1
	if [ ! -f "$path" ] || [ -L "$path" ]; then
		echo "required release file is missing or unsafe: $path" >&2
		exit 1
	fi
}

validate_binary() {
	path=$1
	run_as=$2
	expected_self_test=$3
	require_regular_file "$path"
	info=$(file -b "$path")
	case "$info" in
		*"ELF 64-bit"*"executable"*"x86-64"*"statically linked"*) ;;
		*)
			echo "release binary must be a static Linux x86-64 ELF: $path ($info)" >&2
			exit 1
			;;
	esac
	self_test=$(runuser -u "$run_as" -- "$path" --self-test) || return 1
	if [ "$self_test" != "$expected_self_test" ]; then
		echo "release binary does not implement the required deletion contract: $path" >&2
		exit 1
	fi
}

install_binary() {
	source_path=$1
	destination_path=$2
	temporary_path=$(mktemp "${destination_path}.new.XXXXXX")
	install -o root -g root -m 0755 "$source_path" "$temporary_path"
	source_hash=$(sha256sum "$source_path" | awk '{ print $1 }')
	installed_hash=$(sha256sum "$temporary_path" | awk '{ print $1 }')
	if [ "$source_hash" != "$installed_hash" ]; then
		rm -f "$temporary_path"
		echo "binary hash mismatch while installing $destination_path" >&2
		exit 1
	fi
	mv -f "$temporary_path" "$destination_path"
}

restore_file() {
	source_path=$1
	destination_path=$2
	owner=$3
	group=$4
	mode=$5
	temporary_path=$(mktemp "${destination_path}.rollback.XXXXXX") || return 1
	if ! install -o "$owner" -g "$group" -m "$mode" "$source_path" "$temporary_path"; then
		rm -f "$temporary_path"
		return 1
	fi
	if ! mv -f "$temporary_path" "$destination_path"; then
		rm -f "$temporary_path"
		return 1
	fi
}

set_environment_value() {
	file=$1
	key=$2
	value=$3
	temporary_path=$(mktemp "$WORK_DIR/environment.XXXXXX")
	awk -v key="$key" -v value="$value" '
		BEGIN { replaced = 0 }
		index($0, key "=") == 1 {
			if (!replaced) {
				print key "=" value
				replaced = 1
			}
			next
		}
		{ print }
		END {
			if (!replaced) {
				print key "=" value
			}
		}
	' "$file" >"$temporary_path"
	install -o root -g root -m 0600 "$temporary_path" "$file"
	rm -f "$temporary_path"
}

set_secret_environment_value() {
	file=$1
	key=$2
	value=$3
	temporary_path=$(mktemp "$WORK_DIR/environment.XXXXXX")
	awk -v key="$key" '
		index($0, key "=") != 1 { print }
	' "$file" >"$temporary_path"
	printf '%s=%s\n' "$key" "$value" >>"$temporary_path"
	install -o root -g root -m 0600 "$temporary_path" "$file"
	rm -f "$temporary_path"
}

install_replica_marker() {
	marker_source=$(mktemp "$WORK_DIR/replica-marker.XXXXXX")
	printf '%s\n' 'legacy prompt replicas remain' >"$marker_source"
	marker_destination=$(mktemp "${REPLICA_MARKER}.new.XXXXXX")
	if ! install -o root -g root -m 0644 "$marker_source" "$marker_destination"; then
		rm -f "$marker_source" "$marker_destination"
		return 1
	fi
	if ! mv -f "$marker_destination" "$REPLICA_MARKER"; then
		rm -f "$marker_source" "$marker_destination"
		return 1
	fi
	rm -f "$marker_source"
	sync "$REPLICA_MARKER"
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

stop_stack() {
	stop_failed=0
	stop_and_confirm sub2api-prompt-history-viewer.service || stop_failed=1
	stop_and_confirm sub2api-prompt-recorder.service || stop_failed=1
	return "$stop_failed"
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

restore_original_runtime_state() {
	state_failed=0
	if [ -f "$BACKUP_DIR/recorder-active" ]; then
		if systemctl start sub2api-prompt-recorder.service; then
			wait_for_health sub2api-prompt-recorder.service http://127.0.0.1:58800/healthz || state_failed=1
		else
			state_failed=1
		fi
	else
		stop_and_confirm sub2api-prompt-recorder.service || state_failed=1
	fi
	if [ -f "$BACKUP_DIR/viewer-active" ]; then
		if systemctl start sub2api-prompt-history-viewer.service; then
			wait_for_health sub2api-prompt-history-viewer.service http://127.0.0.1:8801/healthz || state_failed=1
		else
			state_failed=1
		fi
	else
		stop_and_confirm sub2api-prompt-history-viewer.service || state_failed=1
	fi
	return "$state_failed"
}

verify_installed_binary() {
	release_path=$1
	installed_path=$2
	release_hash=$(sha256sum "$release_path" | awk '{ print $1 }')
	installed_hash=$(sha256sum "$installed_path" | awk '{ print $1 }')
	if [ "$release_hash" != "$installed_hash" ]; then
		echo "installed binary changed during post-deploy maintenance: $installed_path" >&2
		return 1
	fi
}

rollback() {
	echo "dedup migration failed; restoring the previous prompt stack" >&2
	rollback_failed=0
	if ! stop_stack; then
		echo "ERROR rollback stopped before changing files because a service is still running; inspect $BACKUP_DIR" >&2
		restore_original_runtime_state || true
		return 1
	fi

	failed_database_dir=$BACKUP_DIR/failed-dedup-database
	install -d -o root -g root -m 0700 "$failed_database_dir" || rollback_failed=1
	for current_path in \
		"$DATABASE_PATH" \
		"$DATABASE_PATH.new" \
		"$DATABASE_PATH-wal" \
		"$DATABASE_PATH-shm"
	do
		if [ -e "$current_path" ]; then
			current_name=${current_path##*/}
			mv "$current_path" "$failed_database_dir/$current_name" || rollback_failed=1
		fi
	done
	if [ "$rollback_failed" -ne 0 ]; then
		echo "ERROR rollback could not preserve the failed dedup database; inspect $BACKUP_DIR" >&2
		return 1
	fi

	restore_file "$BACKUP_DIR/sub2api-prompt-recorder" "$RECORDER_BINARY" root root 0755 || rollback_failed=1
	restore_file "$BACKUP_DIR/sub2api-prompt-history-viewer" "$VIEWER_BINARY" root root 0755 || rollback_failed=1
	restore_file "$BACKUP_DIR/sub2api-prompt-recorder.env" "$RECORDER_ENV" root root 0600 || rollback_failed=1
	restore_file "$BACKUP_DIR/sub2api-prompt-history-viewer.env" "$VIEWER_ENV" root root 0600 || rollback_failed=1
	restore_file "$BACKUP_DIR/sub2api-prompt-recorder.service" "$RECORDER_UNIT" root root 0644 || rollback_failed=1
	restore_file "$BACKUP_DIR/sub2api-prompt-history-viewer.service" "$VIEWER_UNIT" root root 0644 || rollback_failed=1
	if [ -f "$BACKUP_DIR/sub2api-prompt-stack-maintain" ]; then
		restore_file "$BACKUP_DIR/sub2api-prompt-stack-maintain" "$MAINTAIN_BINARY" root root 0755 || rollback_failed=1
	else
		rm -f "$MAINTAIN_BINARY"
	fi
	if [ -f "$BACKUP_DIR/sub2api-prompt-stack-redeploy" ]; then
		restore_file "$BACKUP_DIR/sub2api-prompt-stack-redeploy" "$REDEPLOY_BINARY" root root 0755 || rollback_failed=1
	else
		rm -f "$REDEPLOY_BINARY"
	fi
	if [ -f "$BACKUP_DIR/sub2api-prompt-log-migrate" ]; then
		restore_file "$BACKUP_DIR/sub2api-prompt-log-migrate" "$MIGRATOR_BINARY" root root 0755 || rollback_failed=1
	else
		rm -f "$MIGRATOR_BINARY"
	fi
	if [ -f "$BACKUP_DIR/lkg-sub2api-prompt-recorder" ]; then
		restore_file "$BACKUP_DIR/lkg-sub2api-prompt-recorder" "$LKG_DIR/sub2api-prompt-recorder" root root 0755 || rollback_failed=1
	else
		rm -f "$LKG_DIR/sub2api-prompt-recorder"
	fi
	if [ -f "$BACKUP_DIR/lkg-sub2api-prompt-history-viewer" ]; then
		restore_file "$BACKUP_DIR/lkg-sub2api-prompt-history-viewer" "$LKG_DIR/sub2api-prompt-history-viewer" root root 0755 || rollback_failed=1
	else
		rm -f "$LKG_DIR/sub2api-prompt-history-viewer"
	fi
	systemctl daemon-reload || rollback_failed=1
	restore_original_runtime_state || rollback_failed=1
	if [ "$rollback_failed" -ne 0 ]; then
		echo "ERROR automatic rollback was incomplete; inspect $BACKUP_DIR" >&2
		return 1
	fi
	echo "previous prompt stack restored" >&2
}

cleanup_migration_canary() {
	if [ "$MIGRATION_CANARY_OWNED" -ne 1 ]; then
		MIGRATION_CANARY_RECORD_ID=
		MIGRATION_CANARY_MARKER=
		return 0
	fi
	if [ -z "$MIGRATION_CANARY_RECORD_ID" ] &&
		[ -n "$MIGRATION_CANARY_MARKER" ] &&
		[ -s "${VIEWER_CURL_CONFIG:-}" ]; then
		canary_page=$(curl -fsS --max-time 25 \
			--config "$VIEWER_CURL_CONFIG" \
			--get \
			--data-urlencode "q=$MIGRATION_CANARY_MARKER" \
			--data-urlencode 'limit=10' \
			http://127.0.0.1:8801/api/records) || canary_page=
		MIGRATION_CANARY_RECORD_ID=$(printf '%s' "$canary_page" | python3 -c '
import json
import re
import sys

marker = sys.argv[1]
try:
    records = json.load(sys.stdin).get("records", [])
except (AttributeError, json.JSONDecodeError):
    raise SystemExit(1)
matches = [
    str(item.get("id", ""))
    for item in records
    if item.get("model") == "prompt-recorder-deployment"
    and item.get("prompt_preview") == marker
]
if len(matches) != 1 or not re.fullmatch(r"[0-9a-f]{32}", matches[0]):
    raise SystemExit(1)
print(matches[0])
' "$MIGRATION_CANARY_MARKER") || MIGRATION_CANARY_RECORD_ID=
	fi
	if [ -z "$MIGRATION_CANARY_RECORD_ID" ]; then
		if [ -z "$MIGRATION_CANARY_MARKER" ]; then
			return 0
		fi
		echo "could not find migration canary for cleanup" >&2
		return 1
	fi

	if ! stop_stack; then
		echo "could not stop the prompt stack to remove the migration canary" >&2
		return 1
	fi
	if [ ! -x "$MIGRATOR_BINARY" ] || [ -L "$MIGRATOR_BINARY" ]; then
		echo "migration helper is unavailable for canary cleanup" >&2
		return 1
	fi
	if ! runuser -u prompt-recorder -- \
		"$MIGRATOR_BINARY" delete-record \
		--target "$DATABASE_PATH" \
		--id "$MIGRATION_CANARY_RECORD_ID" \
		--expected-model prompt-recorder-deployment \
		--expected-prompt "$MIGRATION_CANARY_MARKER" >/dev/null; then
		echo "could not securely remove the migration canary" >&2
		return 1
	fi
	MIGRATION_CANARY_RECORD_ID=
	MIGRATION_CANARY_MARKER=
	MIGRATION_CANARY_OWNED=0
	return 0
}

securely_destroy_work_databases() {
	if [ -z "${WORK_DIR:-}" ] || [ ! -d "$WORK_DIR" ]; then
		return 0
	fi
	if ! unsafe_work_database=$(find "$WORK_DIR" -xdev -type l -name '*.sqlite3*' -print -quit); then
		return 1
	fi
	if [ -n "$unsafe_work_database" ]; then
		echo "refusing to follow a symbolic-link database in $WORK_DIR" >&2
		return 1
	fi
	if ! find "$WORK_DIR" -xdev -type f -name '*.sqlite3*' \
		-exec shred -n 1 -z -u -- {} +; then
		echo "could not securely remove temporary migration databases from $WORK_DIR" >&2
		return 1
	fi
	if ! remaining_work_database=$(find "$WORK_DIR" -xdev -type f -name '*.sqlite3*' -print -quit); then
		return 1
	fi
	if [ -n "$remaining_work_database" ]; then
		echo "temporary migration database remains at $remaining_work_database" >&2
		return 1
	fi
}

finish() {
	status=$?
	remove_work=1
	trap - EXIT HUP INT TERM
	set +e
	if ! cleanup_migration_canary; then
		status=1
	fi
	if [ "$SUCCESS" -ne 1 ] && [ "$BACKUP_READY" -eq 1 ]; then
		if ! rollback; then
			status=1
		fi
	fi
	if [ -n "${WORK_DIR:-}" ] && [ -d "$WORK_DIR" ]; then
		if ! securely_destroy_work_databases; then
			status=1
			remove_work=0
		fi
		if [ "$remove_work" -eq 1 ]; then
			rm -rf "$WORK_DIR" || status=1
		else
			echo "migration work evidence preserved at $WORK_DIR" >&2
		fi
	fi
	exit "$status"
}
trap finish EXIT
trap 'exit 1' HUP INT TERM

for command in awk curl file find flock journalctl od python3 runuser sha256sum shred sync systemctl tr; do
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
for path in \
	"$RELEASE_DIR/sub2api-prompt-recorder" \
	"$RELEASE_DIR/sub2api-prompt-history-viewer" \
	"$RELEASE_DIR/sub2api-prompt-log-migrate" \
	"$RELEASE_DIR/sub2api-prompt-recorder.service" \
	"$RELEASE_DIR/sub2api-prompt-history-viewer.service" \
	"$RELEASE_DIR/sub2api-prompt-stack-maintain" \
	"$RELEASE_DIR/sub2api-prompt-stack-redeploy"
do
	require_regular_file "$path"
done
for path in \
	"$RECORDER_BINARY" \
	"$VIEWER_BINARY" \
	"$RECORDER_ENV" \
	"$VIEWER_ENV" \
	"$RECORDER_UNIT" \
	"$VIEWER_UNIT"
do
	require_regular_file "$path"
done
if [ ! -d "$LEGACY_LOG_DIR" ]; then
	echo "legacy prompt log directory does not exist: $LEGACY_LOG_DIR" >&2
	exit 1
fi
if [ -e "$DATABASE_PATH" ] || [ -e "$DATABASE_PATH-wal" ] || [ -e "$DATABASE_PATH-shm" ]; then
	echo "dedup database already exists; refusing a first-time migration" >&2
	exit 1
fi

install -d -o root -g root -m 0755 "$WORK_ROOT"
WORK_DIR=$(mktemp -d "$WORK_ROOT/dedup-migration.XXXXXX")
chmod 0755 "$WORK_DIR"
SNAPSHOT_DIR=$WORK_DIR/release
install -d -o root -g root -m 0755 "$SNAPSHOT_DIR"
for name in \
	sub2api-prompt-recorder \
	sub2api-prompt-history-viewer \
	sub2api-prompt-log-migrate \
	sub2api-prompt-stack-maintain \
	sub2api-prompt-stack-redeploy
do
	install -o root -g root -m 0755 "$RELEASE_DIR/$name" "$SNAPSHOT_DIR/$name"
done
install -o root -g root -m 0644 \
	"$RELEASE_DIR/sub2api-prompt-recorder.service" \
	"$SNAPSHOT_DIR/sub2api-prompt-recorder.service"
install -o root -g root -m 0644 \
	"$RELEASE_DIR/sub2api-prompt-history-viewer.service" \
	"$SNAPSHOT_DIR/sub2api-prompt-history-viewer.service"
RELEASE_DIR=$SNAPSHOT_DIR

validate_binary \
	"$RELEASE_DIR/sub2api-prompt-recorder" \
	prompt-recorder \
	sub2api-prompt-recorder/bulk-delete-v2
validate_binary \
	"$RELEASE_DIR/sub2api-prompt-history-viewer" \
	prompt-viewer \
	sub2api-prompt-history-viewer/bulk-delete-v2
validate_binary \
	"$RELEASE_DIR/sub2api-prompt-log-migrate" \
	prompt-recorder \
	sub2api-prompt-log-migrate/delete-canary-v1

install -d -o root -g root -m 0700 "$BACKUP_ROOT"
install -d -o root -g root -m 0700 "$BACKUP_DIR"
cp -a "$RECORDER_BINARY" "$BACKUP_DIR/sub2api-prompt-recorder"
cp -a "$VIEWER_BINARY" "$BACKUP_DIR/sub2api-prompt-history-viewer"
cp -a "$RECORDER_ENV" "$BACKUP_DIR/sub2api-prompt-recorder.env"
cp -a "$VIEWER_ENV" "$BACKUP_DIR/sub2api-prompt-history-viewer.env"
cp -a "$RECORDER_UNIT" "$BACKUP_DIR/sub2api-prompt-recorder.service"
cp -a "$VIEWER_UNIT" "$BACKUP_DIR/sub2api-prompt-history-viewer.service"
if [ -f "$MAINTAIN_BINARY" ]; then
	cp -a "$MAINTAIN_BINARY" "$BACKUP_DIR/sub2api-prompt-stack-maintain"
fi
if [ -f "$REDEPLOY_BINARY" ]; then
	cp -a "$REDEPLOY_BINARY" "$BACKUP_DIR/sub2api-prompt-stack-redeploy"
fi
if [ -f "$MIGRATOR_BINARY" ]; then
	cp -a "$MIGRATOR_BINARY" "$BACKUP_DIR/sub2api-prompt-log-migrate"
fi
if [ -f "$LKG_DIR/sub2api-prompt-recorder" ]; then
	cp -a "$LKG_DIR/sub2api-prompt-recorder" "$BACKUP_DIR/lkg-sub2api-prompt-recorder"
fi
if [ -f "$LKG_DIR/sub2api-prompt-history-viewer" ]; then
	cp -a "$LKG_DIR/sub2api-prompt-history-viewer" "$BACKUP_DIR/lkg-sub2api-prompt-history-viewer"
fi
if systemctl is-active --quiet sub2api-prompt-recorder.service; then
	touch "$BACKUP_DIR/recorder-active"
fi
if systemctl is-active --quiet sub2api-prompt-history-viewer.service; then
	touch "$BACKUP_DIR/viewer-active"
fi
BACKUP_READY=1

MIGRATION_REPORT=$BACKUP_DIR/migration-report.json
MIGRATED_VERIFICATION=$BACKUP_DIR/migrated-verification.json
INSTALLED_VERIFICATION=$BACKUP_DIR/installed-verification.json

stop_stack
install_replica_marker
set_environment_value "$RECORDER_ENV" LEGACY_ARCHIVE_DIR "$LEGACY_LOG_DIR"
set_environment_value "$RECORDER_ENV" LEGACY_REPLICA_MARKER "$REPLICA_MARKER"

MIGRATION_DIR=$WORK_DIR/database
install -d -o prompt-recorder -g prompt-recorder -m 0750 "$MIGRATION_DIR"
MIGRATED_DATABASE=$MIGRATION_DIR/prompt-history.sqlite3

runuser -u prompt-recorder -- \
	"$RELEASE_DIR/sub2api-prompt-log-migrate" import \
	--source-dir "$LEGACY_LOG_DIR" \
	--target "$MIGRATED_DATABASE" \
	--batch-size 1000 \
	--max-record-bytes 4194304 >"$MIGRATION_REPORT"
runuser -u prompt-recorder -- \
	"$RELEASE_DIR/sub2api-prompt-log-migrate" verify \
	--target "$MIGRATED_DATABASE" \
	--max-record-bytes 4194304 >"$MIGRATED_VERIFICATION"
if [ -s "$MIGRATED_DATABASE-wal" ]; then
	echo "migrated database still has an uncheckpointed WAL" >&2
	exit 1
fi
rm -f "$MIGRATED_DATABASE-wal" "$MIGRATED_DATABASE-shm"

install -o prompt-recorder -g prompt-recorder -m 0640 \
	"$MIGRATED_DATABASE" "$DATABASE_PATH.new"
mv -f "$DATABASE_PATH.new" "$DATABASE_PATH"
runuser -u prompt-recorder -- \
	"$RELEASE_DIR/sub2api-prompt-log-migrate" verify \
	--target "$DATABASE_PATH" \
	--max-record-bytes 4194304 >"$INSTALLED_VERIFICATION"
python3 - "$MIGRATION_REPORT" "$MIGRATED_VERIFICATION" "$INSTALLED_VERIFICATION" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    migration_document = json.load(handle)
with open(sys.argv[2], encoding="utf-8") as handle:
    migrated_document = json.load(handle)
with open(sys.argv[3], encoding="utf-8") as handle:
    installed_document = json.load(handle)

migration = migration_document["migration"]
expected = migration_document["verification"]
migrated = migrated_document["verification"]
installed = installed_document["verification"]
if expected != migrated or expected != installed:
    raise SystemExit("migrated or installed database verification differs from import result")
if migration["input_requests"] != installed["retained_requests"]:
    raise SystemExit("installed request count differs from migration input")
if migration["unique_records"] != installed["unique_records"]:
    raise SystemExit("installed unique count differs from migration result")
PY

set_environment_value "$RECORDER_ENV" DB_PATH "$DATABASE_PATH"
set_environment_value "$RECORDER_ENV" MAX_BATCH_ENTRIES 256
set_environment_value "$RECORDER_ENV" BATCH_WINDOW 10ms
set_environment_value "$RECORDER_ENV" PREVIEW_RUNES 320
set_environment_value "$RECORDER_ENV" RETENTION_DAYS 90
set_environment_value "$RECORDER_ENV" MAX_TOTAL_BYTES 85899345920
set_environment_value "$VIEWER_ENV" DB_PATH "$DATABASE_PATH"
set_environment_value "$VIEWER_ENV" SEARCH_CANDIDATE_SIZE 256
set_environment_value "$VIEWER_ENV" VIEWER_REMEMBER_DAYS 90
if ! grep -Eq '^VIEWER_SESSION_KEY=[A-Za-z0-9._~-]{32,}$' "$VIEWER_ENV"; then
	viewer_session_key=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
	if [ "${#viewer_session_key}" -ne 64 ]; then
		echo "failed to generate a viewer session key" >&2
		exit 1
	fi
	set_environment_value "$VIEWER_ENV" VIEWER_SESSION_KEY "$viewer_session_key"
	unset viewer_session_key
fi
auth_token=$(sed -n 's/^AUTH_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
admin_token=$(sed -n 's/^ADMIN_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
if ! printf '%s\n' "$admin_token" | grep -Eq '^[A-Za-z0-9._~-]{32,}$' ||
	[ "$admin_token" = "$auth_token" ]; then
	admin_token=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
fi
if [ "${#admin_token}" -lt 32 ] || [ "$admin_token" = "$auth_token" ]; then
	unset auth_token admin_token
	echo "could not initialize a distinct recorder admin token" >&2
	exit 1
fi
unset auth_token
set_environment_value "$RECORDER_ENV" ADMIN_LISTEN_ADDR 0.0.0.0:8802
set_secret_environment_value "$RECORDER_ENV" ADMIN_TOKEN "$admin_token"
set_environment_value "$VIEWER_ENV" LISTEN_ADDR 0.0.0.0:8801
set_environment_value "$VIEWER_ENV" RECORDER_ADMIN_URL http://127.0.0.1:8802
set_secret_environment_value "$VIEWER_ENV" RECORDER_ADMIN_TOKEN "$admin_token"
unset admin_token

install_binary "$RELEASE_DIR/sub2api-prompt-recorder" "$RECORDER_BINARY"
install_binary "$RELEASE_DIR/sub2api-prompt-history-viewer" "$VIEWER_BINARY"
install_binary "$RELEASE_DIR/sub2api-prompt-log-migrate" "$MIGRATOR_BINARY"
install -o root -g root -m 0644 \
	"$RELEASE_DIR/sub2api-prompt-recorder.service" "$RECORDER_UNIT"
install -o root -g root -m 0644 \
	"$RELEASE_DIR/sub2api-prompt-history-viewer.service" "$VIEWER_UNIT"
install -o root -g root -m 0755 \
	"$RELEASE_DIR/sub2api-prompt-stack-maintain" "$MAINTAIN_BINARY"
install -o root -g root -m 0755 \
	"$RELEASE_DIR/sub2api-prompt-stack-redeploy" "$REDEPLOY_BINARY"
systemctl daemon-reload

systemctl start sub2api-prompt-recorder.service
wait_for_health sub2api-prompt-recorder.service http://127.0.0.1:58800/healthz
systemctl start sub2api-prompt-history-viewer.service
wait_for_health sub2api-prompt-history-viewer.service http://127.0.0.1:8801/healthz

token=$(sed -n 's/^AUTH_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
viewer_username=$(sed -n 's/^VIEWER_USERNAME=//p' "$VIEWER_ENV" | head -n 1)
viewer_password=$(sed -n 's/^VIEWER_PASSWORD=//p' "$VIEWER_ENV" | head -n 1)
if [ "${#token}" -lt 32 ] || [ -z "$viewer_username" ] || [ "${#viewer_password}" -lt 12 ]; then
	echo "deployment verification credentials are invalid" >&2
	exit 1
fi
RECORDER_CURL_CONFIG=$WORK_DIR/recorder.curl
VIEWER_CURL_CONFIG=$WORK_DIR/viewer.curl
umask 077
printf 'header = "Authorization: Bearer %s"\n' "$token" >"$RECORDER_CURL_CONFIG"
printf 'user = "%s:%s"\n' "$viewer_username" "$viewer_password" >"$VIEWER_CURL_CONFIG"
unset token viewer_username viewer_password
canary_nonce=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
if [ "${#canary_nonce}" -ne 32 ]; then
	echo "failed to generate an unpredictable migration canary" >&2
	exit 1
fi
MIGRATION_CANARY_MARKER="prompt-recorder-dedup-deploy-$canary_nonce"
unset canary_nonce
payload=$(printf \
	'{"model":"prompt-recorder-deployment","messages":[{"role":"user","content":"%s"}]}' \
	"$MIGRATION_CANARY_MARKER")
first_response=$(curl -fsS --max-time 15 \
	--config "$RECORDER_CURL_CONFIG" \
	-H 'Content-Type: application/json' \
	--data-binary "$payload" \
	http://127.0.0.1:58800/v1/chat/completions)
record_id=$(python3 -c '
import json
import re
import sys

first = json.loads(sys.argv[1])
prefix = "chatcmpl-safe-"
first_id = str(first.get("id", ""))
record_id = first_id.removeprefix(prefix)
if not first_id.startswith(prefix) or not re.fullmatch(r"[0-9a-f]{32}", record_id):
    raise SystemExit("first canary response has no stable record ID")
if first.get("audit") != {"duplicate": False, "occurrence_count": 1}:
    raise SystemExit("migration canary was not created by this run")
print(record_id)
' "$first_response")
MIGRATION_CANARY_RECORD_ID=$record_id
MIGRATION_CANARY_OWNED=1
second_response=$(curl -fsS --max-time 15 \
	--config "$RECORDER_CURL_CONFIG" \
	-H 'Content-Type: application/json' \
	--data-binary "$payload" \
	http://127.0.0.1:58800/v1/chat/completions)
python3 -c '
import json
import sys

second = json.loads(sys.argv[1])
first_id = sys.argv[2]
second_id = str(second.get("id", ""))
prefix = "chatcmpl-safe-"
if second_id != prefix + first_id:
    raise SystemExit("duplicate canary did not return a stable record ID")
if second.get("audit") != {"duplicate": True, "occurrence_count": 2}:
    raise SystemExit("second canary has an invalid audit result")
' "$second_response" "$record_id"
unset first_response second_response

record=$(curl -fsS --max-time 25 \
	--config "$VIEWER_CURL_CONFIG" \
	"http://127.0.0.1:8801/api/records/$record_id")
occurrences=$(curl -fsS --max-time 25 \
	--config "$VIEWER_CURL_CONFIG" \
	"http://127.0.0.1:8801/api/records/$record_id/occurrences?limit=10")
python3 -c '
import json
import sys

record = json.loads(sys.argv[1])
occurrences = json.loads(sys.argv[2]).get("occurrences", [])
marker = sys.argv[3]
if record.get("prompt") != marker or record.get("request_count") != 2:
    raise SystemExit("viewer did not return the deduplicated canary")
if [item.get("number") for item in occurrences] != [2, 1]:
    raise SystemExit("viewer did not return the canary occurrence timeline")
' "$record" "$occurrences" "$MIGRATION_CANARY_MARKER"
unset record occurrences

stop_stack
runuser -u prompt-recorder -- \
	"$MIGRATOR_BINARY" delete-record \
	--target "$DATABASE_PATH" \
	--id "$MIGRATION_CANARY_RECORD_ID" \
	--expected-model prompt-recorder-deployment \
	--expected-prompt "$MIGRATION_CANARY_MARKER" >/dev/null
systemctl start sub2api-prompt-recorder.service
wait_for_health sub2api-prompt-recorder.service http://127.0.0.1:58800/healthz
systemctl start sub2api-prompt-history-viewer.service
wait_for_health sub2api-prompt-history-viewer.service http://127.0.0.1:8801/healthz
absence_page=$(curl -fsS --max-time 25 \
	--config "$VIEWER_CURL_CONFIG" \
	--get \
	--data-urlencode "q=$MIGRATION_CANARY_RECORD_ID" \
	--data-urlencode 'limit=10' \
	http://127.0.0.1:8801/api/records)
if ! printf '%s' "$absence_page" | python3 -c '
import json
import sys

record_id = sys.argv[1]
records = json.load(sys.stdin).get("records", [])
if any(item.get("id") == record_id for item in records):
    raise SystemExit(1)
' "$MIGRATION_CANARY_RECORD_ID"; then
	echo "migration canary remained readable after deletion" >&2
	exit 1
fi
unset absence_page
MIGRATION_CANARY_RECORD_ID=
MIGRATION_CANARY_MARKER=
MIGRATION_CANARY_OWNED=0

runuser -u prompt-recorder -- \
	"$MIGRATOR_BINARY" verify \
	--target "$DATABASE_PATH" \
	--max-record-bytes 4194304 >/dev/null

"$MAINTAIN_BINARY"
verify_installed_binary "$RELEASE_DIR/sub2api-prompt-recorder" "$RECORDER_BINARY"
verify_installed_binary "$RELEASE_DIR/sub2api-prompt-history-viewer" "$VIEWER_BINARY"
install -d -o root -g root -m 0755 "$LKG_DIR"
install -o root -g root -m 0755 "$RELEASE_DIR/sub2api-prompt-recorder" "$LKG_DIR/sub2api-prompt-recorder"
install -o root -g root -m 0755 "$RELEASE_DIR/sub2api-prompt-history-viewer" "$LKG_DIR/sub2api-prompt-history-viewer"

SUCCESS=1
echo "dedup migration completed; permanent deletion remains blocked until sub2api-prompt-purge-legacy-archives succeeds; backup=$BACKUP_DIR report=$MIGRATION_REPORT"
