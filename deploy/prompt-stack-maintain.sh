#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "prompt-stack-maintain must run as root" >&2
	exit 1
fi

RECORDER_SERVICE=sub2api-prompt-recorder.service
VIEWER_SERVICE=sub2api-prompt-history-viewer.service
RECORDER_HEALTH=http://127.0.0.1:58800/healthz
VIEWER_HEALTH=http://127.0.0.1:58801/healthz
RECORDER_ENV=/etc/sub2api-prompt-recorder.env
VIEWER_ENV=/etc/sub2api-prompt-history-viewer.env
LKG_DIR=/opt/sub2api-prompt-stack/last-known-good
LOCK_FILE=/run/lock/sub2api-prompt-stack.lock
MAINTENANCE_MODEL=prompt-recorder-maintenance
CANARY_RECORD_ID=
CANARY_MARKER=
CANARY_OWNED=0

for command in awk curl df flock grep head install journalctl mktemp od python3 readlink runuser sed sha256sum stat systemctl tr; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "required command is missing: $command" >&2
		exit 1
	fi
done
inherited_lock=$(readlink "/proc/$$/fd/9" 2>/dev/null || true)
if [ "$inherited_lock" = "$LOCK_FILE" ]; then
	if ! flock -n 9; then
		echo "inherited prompt stack lock is invalid" >&2
		exit 1
	fi
else
	exec 9>"$LOCK_FILE"
	if ! flock -n 9; then
		echo "another prompt stack maintenance, deployment, or purge is already running" >&2
		exit 1
	fi
fi
unset inherited_lock

PRIVATE_DIR=$(mktemp -d /run/sub2api-prompt-maintain.XXXXXX)
chmod 0700 "$PRIVATE_DIR"
RECORDER_CURL_CONFIG="$PRIVATE_DIR/recorder.curl"
RECORDER_ADMIN_CURL_CONFIG="$PRIVATE_DIR/recorder-admin.curl"
VIEWER_CURL_CONFIG="$PRIVATE_DIR/viewer.curl"

discover_canary_record() {
	if [ -z "$CANARY_MARKER" ] || [ ! -s "$VIEWER_CURL_CONFIG" ]; then
		return 1
	fi
	discovery_attempt=0
	while [ "$discovery_attempt" -lt 5 ]; do
		canary_search_response=$(curl -fsS --max-time 25 \
			--config "$VIEWER_CURL_CONFIG" \
			--get \
			--data-urlencode "q=$CANARY_MARKER" \
			--data-urlencode 'limit=10' \
			http://127.0.0.1:58801/api/records) || canary_search_response=
		discovered_id=$(printf '%s' "$canary_search_response" | python3 -c '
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
    if item.get("model") == "prompt-recorder-maintenance"
    and item.get("prompt_preview") == marker
]
if len(matches) != 1 or not re.fullmatch(r"[0-9a-f]{32}", matches[0]):
    raise SystemExit(1)
print(matches[0])
' "$CANARY_MARKER") || discovered_id=
		if [ -n "$discovered_id" ]; then
			CANARY_RECORD_ID=$discovered_id
			return 0
		fi
		discovery_attempt=$((discovery_attempt + 1))
		sleep 1
	done
	return 1
}

delete_canary_via_viewer() {
	if [ -z "$CANARY_RECORD_ID" ]; then
		return 1
	fi
	canary_delete_status=
	if [ -s "$VIEWER_CURL_CONFIG" ]; then
		canary_delete_status=$(curl -sS --max-time 40 \
			--config "$VIEWER_CURL_CONFIG" \
			-o /dev/null \
			-w '%{http_code}' \
			-X DELETE \
			"http://127.0.0.1:58801/api/records/$CANARY_RECORD_ID") || canary_delete_status=
	fi
	case "$canary_delete_status" in
		204 | 404) return 0 ;;
	esac
	return 1
}

delete_canary_via_admin() {
	if [ -z "$CANARY_RECORD_ID" ]; then
		return 1
	fi
	canary_delete_status=
	if [ -s "$RECORDER_ADMIN_CURL_CONFIG" ]; then
		canary_delete_status=$(curl -sS --max-time 40 \
			--config "$RECORDER_ADMIN_CURL_CONFIG" \
			-o /dev/null \
			-w '%{http_code}' \
			-X DELETE \
			"http://127.0.0.1:58802/admin/records/$CANARY_RECORD_ID") || canary_delete_status=
	fi
	case "$canary_delete_status" in
		204 | 404) return 0 ;;
	esac
	return 1
}

confirm_canary_absent() {
	if [ -z "$CANARY_RECORD_ID" ] || [ ! -s "$VIEWER_CURL_CONFIG" ]; then
		return 1
	fi
	canary_absence_page=$(curl -fsS --max-time 25 \
		--config "$VIEWER_CURL_CONFIG" \
		--get \
		--data-urlencode "q=$CANARY_RECORD_ID" \
		--data-urlencode 'limit=10' \
		http://127.0.0.1:58801/api/records) || canary_absence_page=
	if ! printf '%s' "$canary_absence_page" | python3 -c '
import json
import sys

record_id = sys.argv[1]
try:
    records = json.load(sys.stdin).get("records", [])
except (AttributeError, json.JSONDecodeError):
    raise SystemExit(1)
if any(item.get("id") == record_id for item in records):
    raise SystemExit(1)
' "$CANARY_RECORD_ID"; then
		return 1
	fi
	CANARY_RECORD_ID=
	CANARY_MARKER=
	CANARY_OWNED=0
	return 0
}

cleanup_canary() {
	if [ "$CANARY_OWNED" -ne 1 ]; then
		CANARY_RECORD_ID=
		CANARY_MARKER=
		return 0
	fi
	if [ -z "$CANARY_RECORD_ID" ] && [ -z "$CANARY_MARKER" ]; then
		return 0
	fi
	if [ -z "$CANARY_RECORD_ID" ] && ! discover_canary_record; then
		echo "ERROR could not find the maintenance canary for cleanup" >&2
		return 1
	fi
	if delete_canary_via_viewer && confirm_canary_absent; then
		return 0
	fi
	if delete_canary_via_admin; then
		if confirm_canary_absent; then
			return 0
		fi
		if [ "$canary_delete_status" = "204" ]; then
			CANARY_RECORD_ID=
			CANARY_MARKER=
			CANARY_OWNED=0
			return 0
		fi
	fi
	echo "ERROR could not delete maintenance canary (HTTP ${canary_delete_status:-unavailable})" >&2
	return 1
}

cleanup() {
	cleanup_status=$?
	trap - EXIT HUP INT TERM
	set +e
	if ! cleanup_canary && [ "$cleanup_status" -eq 0 ]; then
		cleanup_status=1
	fi
	rm -rf "$PRIVATE_DIR"
	exit "$cleanup_status"
}

trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

prepare_auth_configs() {
	token=$(sed -n 's/^AUTH_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
	admin_token=$(sed -n 's/^ADMIN_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
	username=$(sed -n 's/^VIEWER_USERNAME=//p' "$VIEWER_ENV" | head -n 1)
	password=$(sed -n 's/^VIEWER_PASSWORD=//p' "$VIEWER_ENV" | head -n 1)
	if [ "${#token}" -lt 32 ] ||
		[ "${#admin_token}" -lt 32 ] ||
		[ "$token" = "$admin_token" ] ||
		[ -z "$username" ] ||
		[ "${#password}" -lt 12 ]; then
		echo "ERROR maintenance credentials are missing" >&2
		return 1
	fi
	umask 077
	printf 'header = "Authorization: Bearer %s"\n' "$token" >"$RECORDER_CURL_CONFIG"
	printf 'header = "Authorization: Bearer %s"\n' "$admin_token" >"$RECORDER_ADMIN_CURL_CONFIG"
	printf 'user = "%s:%s"\n' "$username" "$password" >"$VIEWER_CURL_CONFIG"
	unset token admin_token username password
}

atomic_restore() {
	source_path=$1
	destination_path=$2
	temporary_path=$(mktemp "${destination_path}.repair.XXXXXX") || return 1
	if ! install -o root -g root -m 0755 "$source_path" "$temporary_path"; then
		rm -f "$temporary_path"
		return 1
	fi
	source_hash=$(sha256sum "$source_path" | awk '{ print $1 }') || {
		rm -f "$temporary_path"
		return 1
	}
	temporary_hash=$(sha256sum "$temporary_path" | awk '{ print $1 }') || {
		rm -f "$temporary_path"
		return 1
	}
	if [ "$source_hash" != "$temporary_hash" ]; then
		rm -f "$temporary_path"
		return 1
	fi
	if ! mv -f "$temporary_path" "$destination_path"; then
		rm -f "$temporary_path"
		return 1
	fi
}

restore_binary() {
	service=$1
	destination=$2
	backup=$3
	if [ ! -x "$backup" ]; then
		echo "ERROR no last-known-good binary for $service" >&2
		return 1
	fi
	echo "repairing $service from last-known-good binary"
	if ! atomic_restore "$backup" "$destination"; then
		echo "ERROR could not atomically restore $service" >&2
		return 1
	fi
	systemctl restart "$service"
}

ensure_service() {
	service=$1
	health_url=$2
	destination=$3
	backup=$4
	if ! systemctl is-active --quiet "$service"; then
		echo "repairing inactive service: $service"
		systemctl restart "$service"
	fi
	if curl -fsS --max-time 8 "$health_url" >/dev/null; then
		return 0
	fi
	echo "repairing unhealthy service: $service"
	systemctl restart "$service"
	sleep 2
	if curl -fsS --max-time 8 "$health_url" >/dev/null; then
		return 0
	fi
	restore_binary "$service" "$destination" "$backup"
	sleep 2
	curl -fsS --max-time 8 "$health_url" >/dev/null
}

check_recorder_stats() {
	stats=$(curl -fsS --max-time 8 \
		--config "$RECORDER_CURL_CONFIG" \
		http://127.0.0.1:58800/stats)
	printf '%s' "$stats" | python3 -c '
import json
import sys

stats = json.load(sys.stdin)
accepted = int(stats.get("accepted", -1))
written = int(stats.get("written", -1))
durable = int(stats.get("durable", -1))
pending = int(stats.get("pending_sync", -1))
queued = int(stats.get("queued_records", -1))
if min(accepted, written, durable, pending, queued) < 0:
    raise SystemExit("invalid recorder stats")
if not accepted >= written >= durable:
    raise SystemExit("recorder counters are inconsistent")
unique = int(stats.get("unique_records", -1))
duplicates = int(stats.get("duplicate_requests", -1))
if min(unique, duplicates) < 0 or unique + duplicates != written:
    raise SystemExit("recorder dedup counters are inconsistent")
if pending > accepted or queued > accepted:
    raise SystemExit("recorder backlog counters are inconsistent")
if stats.get("last_error"):
    raise SystemExit("recorder reports a storage error")
print(f"recorder stats ok: accepted={accepted} written={written} durable={durable} pending={pending} queued={queued}")
'
}

check_recent_real_logs() {
	recent=$(curl -fsS --max-time 25 \
		--config "$VIEWER_CURL_CONFIG" \
		'http://127.0.0.1:58801/api/records?limit=100')
	if printf '%s' "$recent" | python3 -c '
from datetime import datetime, timedelta, timezone
import json
import sys

page = json.load(sys.stdin)
cutoff = datetime.now(timezone.utc) - timedelta(hours=8)
count = 0
for record in page.get("records", []):
    if record.get("model") == "prompt-recorder-maintenance":
        continue
    try:
        received = datetime.fromisoformat(record["last_seen_at"].replace("Z", "+00:00"))
    except (KeyError, TypeError, ValueError):
        continue
    if received >= cutoff:
        count += 1
if count == 0:
    raise SystemExit(1)
print(f"recent production prompts visible in first page: {count}")
'; then
		return 0
	fi
	echo "WARN no non-maintenance prompt is visible among the newest 100 records from the last 8 hours; verify Sub2API traffic and endpoint configuration"
}

legacy_replicas_pending() {
	replica_marker=$(sed -n 's/^LEGACY_REPLICA_MARKER=//p' "$RECORDER_ENV" | head -n 1)
	if [ -n "$replica_marker" ] && { [ -e "$replica_marker" ] || [ -L "$replica_marker" ]; }; then
		return 0
	fi
	archive_dir=$(sed -n 's/^LEGACY_ARCHIVE_DIR=//p' "$RECORDER_ENV" | head -n 1)
	if [ -d "$archive_dir" ]; then
		for archive_path in "$archive_dir"/*.jsonl.zst "$archive_dir"/*.jsonl.zst.partial; do
			if [ -e "$archive_path" ] || [ -L "$archive_path" ]; then
				return 0
			fi
		done
	fi
	return 1
}

check_end_to_end() {
	canary_nonce=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
	if [ "${#canary_nonce}" -ne 32 ]; then
		echo "ERROR could not generate an unpredictable maintenance canary" >&2
		return 1
	fi
	CANARY_MARKER="prompt-recorder-canary-$canary_nonce"
	unset canary_nonce
	payload=$(printf \
		'{"model":"%s","messages":[{"role":"user","content":"%s"}]}' \
		"$MAINTENANCE_MODEL" \
		"$CANARY_MARKER")
	response=$(curl -fsS --max-time 15 \
		--config "$RECORDER_CURL_CONFIG" \
		-H 'Content-Type: application/json' \
		--data-binary "$payload" \
		http://127.0.0.1:58800/v1/chat/completions)
	record_id=$(printf '%s' "$response" | python3 -c '
import json
import sys

response = json.load(sys.stdin)
value = str(response.get("id", ""))
prefix = "chatcmpl-safe-"
if not value.startswith(prefix):
    raise SystemExit("recorder canary response has no record ID")
if response.get("audit") != {"duplicate": False, "occurrence_count": 1}:
    raise SystemExit("maintenance canary was not created by this run")
print(value[len(prefix):])
')
	if ! printf '%s\n' "$record_id" | grep -Eq '^[0-9a-f]{32}$'; then
		echo "ERROR recorder returned an invalid canary record ID" >&2
		return 1
	fi
	CANARY_RECORD_ID=$record_id
	CANARY_OWNED=1
	record_page=$(curl -fsS --max-time 25 \
		--config "$VIEWER_CURL_CONFIG" \
		--get \
		--data-urlencode "q=$record_id" \
		--data-urlencode 'limit=1' \
		http://127.0.0.1:58801/api/records)
	printf '%s' "$record_page" | python3 -c '
import json
import sys

record_id = sys.argv[1]
marker = sys.argv[2]
records = json.load(sys.stdin).get("records", [])
if not any(
    item.get("id") == record_id
    and item.get("model") == "prompt-recorder-maintenance"
    and item.get("prompt_preview") == marker
    for item in records
):
    raise SystemExit("durable canary was not readable from prompt history")
print(f"end-to-end canary durable and readable: record_id={record_id}")
' "$record_id" "$CANARY_MARKER"

	if ! delete_canary_via_viewer; then
		echo "ERROR end-to-end canary deletion through viewer returned HTTP ${canary_delete_status:-unavailable}" >&2
		return 1
	fi
	if ! confirm_canary_absent; then
		echo "ERROR deleted end-to-end canary remained present or could not be verified" >&2
		return 1
	fi
	echo "end-to-end canary permanently deleted"
}

check_database_storage() {
	database_path=$(sed -n 's/^DB_PATH=//p' "$RECORDER_ENV" | head -n 1)
	case "$database_path" in
		/*) ;;
		*)
			echo "ERROR DB_PATH is missing or not absolute" >&2
			return 1
			;;
	esac
	if [ ! -f "$database_path" ] || [ -L "$database_path" ]; then
		echo "ERROR prompt history database is missing or not a regular file" >&2
		return 1
	fi
	total_bytes=0
	for suffix in '' -wal -shm; do
		if [ -f "$database_path$suffix" ]; then
			size=$(stat -c '%s' "$database_path$suffix")
			total_bytes=$((total_bytes + size))
		fi
	done
	max_bytes=$(sed -n 's/^MAX_TOTAL_BYTES=//p' "$RECORDER_ENV" | head -n 1)
	case "$max_bytes" in
		'' | *[!0-9]*)
			echo "ERROR MAX_TOTAL_BYTES is invalid" >&2
			return 1
			;;
	esac
	if [ "$max_bytes" -gt 0 ] && [ "$total_bytes" -gt "$max_bytes" ]; then
		echo "ERROR prompt history database exceeds configured storage limit" >&2
		return 1
	fi
	if [ -x /usr/local/bin/sub2api-prompt-log-migrate ]; then
		runuser -u prompt-recorder -- \
			/usr/local/bin/sub2api-prompt-log-migrate verify \
			--target "$database_path" \
			--max-record-bytes 4194304 >/dev/null
	fi
	overview=$(curl -fsS --max-time 25 \
		--config "$VIEWER_CURL_CONFIG" \
		http://127.0.0.1:58801/api/overview)
	printf '%s' "$overview" | python3 -c '
import json
import sys

overview = json.load(sys.stdin)
unique = int(overview.get("unique_records", -1))
retained = int(overview.get("retained_requests", -1))
duplicates = int(overview.get("duplicate_requests", -1))
if min(unique, retained, duplicates) < 0:
    raise SystemExit("invalid viewer overview")
if unique > retained or unique + duplicates != retained:
    raise SystemExit("viewer dedup totals are inconsistent")
if retained == 0:
    raise SystemExit("prompt history database is empty")
print(f"database overview ok: unique={unique} retained={retained} duplicates={duplicates}")
'
	available_kb=$(df -Pk "$database_path" | awk 'NR == 2 { print $4 }')
	case "$available_kb" in
		'' | *[!0-9]*)
		echo "ERROR could not determine available database filesystem space" >&2
			return 1
			;;
	esac
	if [ "$available_kb" -lt 1048576 ]; then
		echo "ERROR less than 1 GiB is available on the prompt history filesystem" >&2
		return 1
	fi
	echo "database storage ok: bytes=$total_bytes available_kb=$available_kb"
}

ensure_service \
	"$RECORDER_SERVICE" \
	"$RECORDER_HEALTH" \
	/usr/local/bin/sub2api-prompt-recorder \
	"$LKG_DIR/sub2api-prompt-recorder"
ensure_service \
	"$VIEWER_SERVICE" \
	"$VIEWER_HEALTH" \
	/usr/local/bin/sub2api-prompt-history-viewer \
	"$LKG_DIR/sub2api-prompt-history-viewer"
prepare_auth_configs
check_recorder_stats
check_database_storage
check_recent_real_logs
if legacy_replicas_pending; then
	echo "WARN legacy prompt replicas remain; skipping the write/delete canary while permanent deletion is intentionally blocked"
else
	check_end_to_end
fi
check_recorder_stats
echo "prompt stack maintenance check passed"
