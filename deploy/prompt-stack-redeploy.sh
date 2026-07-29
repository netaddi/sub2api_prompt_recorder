#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "prompt-stack-redeploy must run as root" >&2
	exit 1
fi

STAGING_DIR=/var/tmp/sub2api-prompt-maintenance
LKG_DIR=/opt/sub2api-prompt-stack/last-known-good
WORK_ROOT=/opt/sub2api-prompt-stack/work
RECORDER_NAME=sub2api-prompt-recorder
VIEWER_NAME=sub2api-prompt-history-viewer
RECORDER_SERVICE=sub2api-prompt-recorder.service
VIEWER_SERVICE=sub2api-prompt-history-viewer.service
VIEWER_ENV=/etc/sub2api-prompt-history-viewer.env
RECORDER_ENV=/etc/sub2api-prompt-recorder.env
RECORDER_HEALTH=http://127.0.0.1:58800/healthz
VIEWER_HEALTH=http://127.0.0.1:8801/healthz
LEGACY_ARCHIVE_DIR=/var/lib/sub2api-prompt-recorder/logs
LEGACY_REPLICA_MARKER=/etc/sub2api-prompt-replicas-present
LOCK_FILE=/run/lock/sub2api-prompt-stack.lock
SELECTED=0
PROMOTION_STARTED=0
VIEWER_ENV_CHANGED=0
RECORDER_ENV_CHANGED=0
SUCCESS=0

atomic_install() {
	source_path=$1
	destination_path=$2
	temporary_path=$(mktemp "${destination_path}.new.XXXXXX") || return 1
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

validate_binary() {
	path=$1
	run_as=$2
	expected_self_test=$3
	if [ ! -f "$path" ] || [ -L "$path" ] || [ ! -x "$path" ]; then
		echo "candidate is not a regular executable: $path" >&2
		return 1
	fi
	info=$(file -b "$path")
	case "$info" in
		*"ELF 64-bit"*"executable"*"x86-64"*"statically linked"*) ;;
		*)
			echo "candidate must be a static Linux x86-64 ELF: $info" >&2
			return 1
			;;
	esac
	if ! id "$run_as" >/dev/null 2>&1; then
		echo "service account does not exist: $run_as" >&2
		return 1
	fi
	self_test=$(runuser -u "$run_as" -- "$path" --self-test) || return 1
	if [ "$self_test" != "$expected_self_test" ]; then
		echo "candidate does not implement the required deletion contract: $path" >&2
		return 1
	fi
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
	stop_and_confirm "$VIEWER_SERVICE" || stop_failed=1
	stop_and_confirm "$RECORDER_SERVICE" || stop_failed=1
	return "$stop_failed"
}

wait_for_health() {
	service=$1
	health_url=$2
	attempt=0
	while [ "$attempt" -lt 30 ]; do
		if systemctl is-active --quiet "$service" &&
			curl -fsS --max-time 3 "$health_url" >/dev/null; then
			return 0
		fi
		attempt=$((attempt + 1))
		sleep 1
	done
	systemctl --no-pager --full status "$service" >&2 || true
	journalctl -u "$service" -n 80 --no-pager >&2 || true
	return 1
}

prepare_candidate() {
	name=$1
	run_as=$2
	expected_self_test=$3
	source_path=$STAGING_DIR/$name
	if [ ! -e "$source_path" ]; then
		return 0
	fi
	if [ ! -f "$source_path" ] || [ -L "$source_path" ] || [ ! -x "$source_path" ]; then
		echo "staged candidate is not a regular executable: $source_path" >&2
		return 1
	fi
	candidate_path=$WORK_DIR/$name.candidate
	install -o root -g root -m 0755 "$source_path" "$candidate_path"
	validate_binary "$candidate_path" "$run_as" "$expected_self_test"
	touch "$WORK_DIR/$name.selected"

	destination_path=/usr/local/bin/$name
	if [ -x "$destination_path" ]; then
		install -o root -g root -m 0755 "$destination_path" "$WORK_DIR/$name.previous"
		touch "$WORK_DIR/$name.had-current"
	fi
	lkg_path=$LKG_DIR/$name
	if [ -x "$lkg_path" ]; then
		install -o root -g root -m 0755 "$lkg_path" "$WORK_DIR/$name.previous-lkg"
		touch "$WORK_DIR/$name.had-lkg"
	fi
	SELECTED=$((SELECTED + 1))
}

install_selected() {
	name=$1
	if [ ! -f "$WORK_DIR/$name.selected" ]; then
		return 0
	fi
	atomic_install "$WORK_DIR/$name.candidate" "/usr/local/bin/$name"
}

restore_selected() {
	name=$1
	if [ ! -f "$WORK_DIR/$name.selected" ]; then
		return 0
	fi
	if [ -f "$WORK_DIR/$name.had-current" ]; then
		atomic_install "$WORK_DIR/$name.previous" "/usr/local/bin/$name" || return 1
	else
		rm -f "/usr/local/bin/$name" || return 1
	fi
	if [ -f "$WORK_DIR/$name.had-lkg" ]; then
		atomic_install "$WORK_DIR/$name.previous-lkg" "$LKG_DIR/$name" || return 1
	else
		rm -f "$LKG_DIR/$name" || return 1
	fi
}

start_original_services() {
	start_failed=0
	if [ -f "$WORK_DIR/recorder-active" ]; then
		if systemctl start "$RECORDER_SERVICE"; then
			wait_for_health "$RECORDER_SERVICE" "$RECORDER_HEALTH" || start_failed=1
		else
			start_failed=1
		fi
	fi
	if [ -f "$WORK_DIR/viewer-active" ]; then
		if systemctl start "$VIEWER_SERVICE"; then
			wait_for_health "$VIEWER_SERVICE" "$VIEWER_HEALTH" || start_failed=1
		else
			start_failed=1
		fi
	fi
	return "$start_failed"
}

restore_original_runtime_state() {
	state_failed=0
	if [ -f "$WORK_DIR/recorder-active" ]; then
		if systemctl start "$RECORDER_SERVICE"; then
			wait_for_health "$RECORDER_SERVICE" "$RECORDER_HEALTH" || state_failed=1
		else
			state_failed=1
		fi
	else
		stop_and_confirm "$RECORDER_SERVICE" || state_failed=1
	fi
	if [ -f "$WORK_DIR/viewer-active" ]; then
		if systemctl start "$VIEWER_SERVICE"; then
			wait_for_health "$VIEWER_SERVICE" "$VIEWER_HEALTH" || state_failed=1
		else
			state_failed=1
		fi
	else
		stop_and_confirm "$VIEWER_SERVICE" || state_failed=1
	fi
	return "$state_failed"
}

verify_selected_install() {
	name=$1
	if [ ! -f "$WORK_DIR/$name.selected" ]; then
		return 0
	fi
	candidate_hash=$(sha256sum "$WORK_DIR/$name.candidate" | awk '{ print $1 }')
	installed_hash=$(sha256sum "/usr/local/bin/$name" | awk '{ print $1 }')
	if [ "$candidate_hash" != "$installed_hash" ]; then
		echo "installed $name changed during post-deploy maintenance" >&2
		return 1
	fi
}

ensure_viewer_session_key() {
	if [ ! -f "$WORK_DIR/$VIEWER_NAME.selected" ]; then
		return 0
	fi
	if [ ! -f "$VIEWER_ENV" ] || [ -L "$VIEWER_ENV" ]; then
		echo "viewer environment file is missing or unsafe: $VIEWER_ENV" >&2
		return 1
	fi
	if grep -Eq '^VIEWER_SESSION_KEY=[A-Za-z0-9._~-]{32,}$' "$VIEWER_ENV"; then
		return 0
	fi

	session_key=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
	if [ "${#session_key}" -ne 64 ]; then
		echo "failed to generate a viewer session key" >&2
		return 1
	fi
	backup_viewer_environment
	temporary_path=$(mktemp "$WORK_DIR/viewer-env.XXXXXX")
	awk -v session_key="$session_key" '
		BEGIN { replaced = 0 }
		/^VIEWER_SESSION_KEY=/ {
			if (!replaced) {
				print "VIEWER_SESSION_KEY=" session_key
				replaced = 1
			}
			next
		}
		{ print }
		END {
			if (!replaced) {
				print "VIEWER_SESSION_KEY=" session_key
			}
		}
	' "$VIEWER_ENV" >"$temporary_path"
	unset session_key
	destination_path=$(mktemp "${VIEWER_ENV}.new.XXXXXX")
	if ! install -o root -g root -m 0600 "$temporary_path" "$destination_path"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	if ! mv -f "$destination_path" "$VIEWER_ENV"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	rm -f "$temporary_path"
	VIEWER_ENV_CHANGED=1
}

backup_viewer_environment() {
	if [ "$VIEWER_ENV_CHANGED" -eq 0 ]; then
		install -o root -g root -m 0600 "$VIEWER_ENV" "$WORK_DIR/viewer-env.previous"
	fi
}

backup_recorder_environment() {
	if [ "$RECORDER_ENV_CHANGED" -eq 0 ]; then
		install -o root -g root -m 0600 "$RECORDER_ENV" "$WORK_DIR/recorder-env.previous"
	fi
}

ensure_recorder_replica_guards() {
	if [ ! -f "$RECORDER_ENV" ] || [ -L "$RECORDER_ENV" ]; then
		echo "recorder environment file is missing or unsafe: $RECORDER_ENV" >&2
		return 1
	fi
	current_archive=$(sed -n 's/^LEGACY_ARCHIVE_DIR=//p' "$RECORDER_ENV" | head -n 1)
	current_marker=$(sed -n 's/^LEGACY_REPLICA_MARKER=//p' "$RECORDER_ENV" | head -n 1)
	if [ -n "$current_archive" ] && [ "$current_archive" != "$LEGACY_ARCHIVE_DIR" ]; then
		echo "refusing to replace unmanaged LEGACY_ARCHIVE_DIR=$current_archive" >&2
		return 1
	fi
	if [ -n "$current_marker" ] && [ "$current_marker" != "$LEGACY_REPLICA_MARKER" ]; then
		echo "refusing to replace unmanaged LEGACY_REPLICA_MARKER=$current_marker" >&2
		return 1
	fi
	if [ "$current_archive" = "$LEGACY_ARCHIVE_DIR" ] &&
		[ "$current_marker" = "$LEGACY_REPLICA_MARKER" ]; then
		return 0
	fi

	backup_recorder_environment
	temporary_path=$(mktemp "$WORK_DIR/recorder-env.XXXXXX")
	awk '
		!/^LEGACY_ARCHIVE_DIR=/ && !/^LEGACY_REPLICA_MARKER=/ { print }
	' "$RECORDER_ENV" >"$temporary_path"
	printf 'LEGACY_ARCHIVE_DIR=%s\n' "$LEGACY_ARCHIVE_DIR" >>"$temporary_path"
	printf 'LEGACY_REPLICA_MARKER=%s\n' "$LEGACY_REPLICA_MARKER" >>"$temporary_path"
	destination_path=$(mktemp "${RECORDER_ENV}.new.XXXXXX")
	if ! install -o root -g root -m 0600 "$temporary_path" "$destination_path"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	if ! mv -f "$destination_path" "$RECORDER_ENV"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	rm -f "$temporary_path"
	RECORDER_ENV_CHANGED=1
}

ensure_recorder_admin_credentials() {
	if [ ! -f "$RECORDER_ENV" ] || [ -L "$RECORDER_ENV" ]; then
		echo "recorder environment file is missing or unsafe: $RECORDER_ENV" >&2
		return 1
	fi
	auth_token=$(sed -n 's/^AUTH_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
	admin_token=$(sed -n 's/^ADMIN_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
	admin_listen_addr=$(sed -n 's/^ADMIN_LISTEN_ADDR=//p' "$RECORDER_ENV" | head -n 1)
	if printf '%s\n' "$admin_token" | grep -Eq '^[A-Za-z0-9._~-]{32,}$' &&
		[ "$admin_token" != "$auth_token" ] &&
		[ "$admin_listen_addr" = "0.0.0.0:8802" ]; then
		unset auth_token admin_token admin_listen_addr
		return 0
	fi
	if [ ! -f "$WORK_DIR/$RECORDER_NAME.selected" ]; then
		unset auth_token admin_token admin_listen_addr
		echo "a recorder candidate is required to initialize the admin listener" >&2
		return 1
	fi
	if ! printf '%s\n' "$admin_token" | grep -Eq '^[A-Za-z0-9._~-]{32,}$' ||
		[ "$admin_token" = "$auth_token" ]; then
		admin_token=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
		if [ "${#admin_token}" -ne 64 ] || [ "$admin_token" = "$auth_token" ]; then
			unset auth_token admin_token admin_listen_addr
			echo "failed to generate a distinct recorder admin token" >&2
			return 1
		fi
	fi
	unset auth_token admin_listen_addr

	backup_recorder_environment
	temporary_path=$(mktemp "$WORK_DIR/recorder-env.XXXXXX")
	awk '
		!/^ADMIN_LISTEN_ADDR=/ && !/^ADMIN_TOKEN=/ { print }
	' "$RECORDER_ENV" >"$temporary_path"
	printf '%s\n' 'ADMIN_LISTEN_ADDR=0.0.0.0:8802' >>"$temporary_path"
	printf 'ADMIN_TOKEN=%s\n' "$admin_token" >>"$temporary_path"
	unset admin_token
	destination_path=$(mktemp "${RECORDER_ENV}.new.XXXXXX")
	if ! install -o root -g root -m 0600 "$temporary_path" "$destination_path"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	if ! mv -f "$destination_path" "$RECORDER_ENV"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	rm -f "$temporary_path"
	RECORDER_ENV_CHANGED=1
}

ensure_viewer_recorder_credentials() {
	if [ ! -f "$VIEWER_ENV" ] || [ -L "$VIEWER_ENV" ]; then
		echo "viewer environment file is missing or unsafe: $VIEWER_ENV" >&2
		return 1
	fi
	if [ ! -f "$RECORDER_ENV" ] || [ -L "$RECORDER_ENV" ]; then
		echo "recorder environment file is missing or unsafe: $RECORDER_ENV" >&2
		return 1
	fi
	recorder_token=$(sed -n 's/^ADMIN_TOKEN=//p' "$RECORDER_ENV" | head -n 1)
	if ! printf '%s\n' "$recorder_token" | grep -Eq '^[A-Za-z0-9._~-]{32,}$'; then
		unset recorder_token
		echo "recorder environment does not contain a valid admin token" >&2
		return 1
	fi
	current_token=$(sed -n 's/^RECORDER_ADMIN_TOKEN=//p' "$VIEWER_ENV" | head -n 1)
	current_url=$(sed -n 's/^RECORDER_ADMIN_URL=//p' "$VIEWER_ENV" | head -n 1)
	current_listen_addr=$(sed -n 's/^LISTEN_ADDR=//p' "$VIEWER_ENV" | head -n 1)
	if [ "$current_token" = "$recorder_token" ] &&
		[ "$current_url" = "http://127.0.0.1:8802" ] &&
		[ "$current_listen_addr" = "0.0.0.0:8801" ]; then
		unset recorder_token current_token current_url current_listen_addr
		return 0
	fi
	unset current_token current_url current_listen_addr

	backup_viewer_environment
	temporary_path=$(mktemp "$WORK_DIR/viewer-env.XXXXXX")
	awk '
		!/^LISTEN_ADDR=/ &&
		!/^RECORDER_ADMIN_URL=/ &&
		!/^RECORDER_ADMIN_TOKEN=/ { print }
	' "$VIEWER_ENV" >"$temporary_path"
	printf '%s\n' 'LISTEN_ADDR=0.0.0.0:8801' >>"$temporary_path"
	printf '%s\n' 'RECORDER_ADMIN_URL=http://127.0.0.1:8802' >>"$temporary_path"
	printf 'RECORDER_ADMIN_TOKEN=%s\n' "$recorder_token" >>"$temporary_path"
	unset recorder_token
	destination_path=$(mktemp "${VIEWER_ENV}.new.XXXXXX")
	if ! install -o root -g root -m 0600 "$temporary_path" "$destination_path"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	if ! mv -f "$destination_path" "$VIEWER_ENV"; then
		rm -f "$temporary_path" "$destination_path"
		return 1
	fi
	rm -f "$temporary_path"
	VIEWER_ENV_CHANGED=1
}

restore_viewer_environment() {
	if [ "$VIEWER_ENV_CHANGED" -ne 1 ]; then
		return 0
	fi
	destination_path=$(mktemp "${VIEWER_ENV}.rollback.XXXXXX") || return 1
	if ! install -o root -g root -m 0600 "$WORK_DIR/viewer-env.previous" "$destination_path"; then
		rm -f "$destination_path"
		return 1
	fi
	if ! mv -f "$destination_path" "$VIEWER_ENV"; then
		rm -f "$destination_path"
		return 1
	fi
	VIEWER_ENV_CHANGED=0
}

restore_recorder_environment() {
	if [ "$RECORDER_ENV_CHANGED" -ne 1 ]; then
		return 0
	fi
	destination_path=$(mktemp "${RECORDER_ENV}.rollback.XXXXXX") || return 1
	if ! install -o root -g root -m 0600 "$WORK_DIR/recorder-env.previous" "$destination_path"; then
		rm -f "$destination_path"
		return 1
	fi
	if ! mv -f "$destination_path" "$RECORDER_ENV"; then
		rm -f "$destination_path"
		return 1
	fi
	RECORDER_ENV_CHANGED=0
}

invalidate_secure_delete_baseline() {
	if [ ! -f "$RECORDER_ENV" ] || [ -L "$RECORDER_ENV" ]; then
		echo "recorder environment file is missing or unsafe: $RECORDER_ENV" >&2
		return 1
	fi
	database_path=$(sed -n 's/^DB_PATH=//p' "$RECORDER_ENV" | head -n 1)
	case "$database_path" in
		/*) ;;
		*)
			echo "recorder environment has no absolute DB_PATH" >&2
			return 1
			;;
	esac
	if [ ! -f "$database_path" ] || [ -L "$database_path" ]; then
		echo "prompt database is missing or unsafe: $database_path" >&2
		return 1
	fi
	runuser -u prompt-recorder -- python3 - "$database_path" <<'PY'
import sqlite3
import sys

database_path = sys.argv[1]
connection = sqlite3.connect(database_path, timeout=5)
try:
    connection.execute(
        "DELETE FROM schema_metadata WHERE key = 'secure_delete_baseline'"
    )
    connection.commit()
    busy, _, _ = connection.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()
    if busy:
        raise SystemExit("could not truncate WAL while invalidating secure-delete baseline")
finally:
    connection.close()
PY
}

rollback_stack() {
	echo "prompt stack redeploy failed; restoring the previous stack" >&2
	if ! stop_stack; then
		echo "ERROR rollback stopped before replacing files because a service is still running" >&2
		rollback_failed=0
		restore_recorder_environment || rollback_failed=1
		restore_viewer_environment || rollback_failed=1
		if [ "$rollback_failed" -eq 0 ]; then
			restore_original_runtime_state || rollback_failed=1
		fi
		echo "ERROR rollback state is uncertain; preserving deployment evidence" >&2
		return 1
	fi
	rollback_failed=0
	restore_selected "$RECORDER_NAME" || rollback_failed=1
	restore_selected "$VIEWER_NAME" || rollback_failed=1
	restore_recorder_environment || rollback_failed=1
	restore_viewer_environment || rollback_failed=1
	if [ -f "$WORK_DIR/$RECORDER_NAME.selected" ]; then
		invalidate_secure_delete_baseline || rollback_failed=1
	fi
	if [ "$rollback_failed" -eq 0 ]; then
		restore_original_runtime_state || rollback_failed=1
	fi
	if [ "$rollback_failed" -ne 0 ]; then
		echo "ERROR prompt stack rollback was incomplete; inspect $WORK_DIR" >&2
		return 1
	fi
	echo "previous prompt stack restored" >&2
}

finish() {
	status=$?
	remove_work=1
	trap - EXIT HUP INT TERM
	if [ "$SUCCESS" -ne 1 ] && [ "$PROMOTION_STARTED" -eq 1 ]; then
		set +e
		rollback_stack
		if [ "$?" -ne 0 ]; then
			status=1
			remove_work=0
		fi
	fi
	if [ "$SUCCESS" -ne 1 ] && [ "$VIEWER_ENV_CHANGED" -eq 1 ]; then
		if ! restore_viewer_environment; then
			echo "ERROR viewer environment rollback was incomplete" >&2
			status=1
			remove_work=0
		fi
	fi
	if [ "$SUCCESS" -ne 1 ] && [ "$RECORDER_ENV_CHANGED" -eq 1 ]; then
		if ! restore_recorder_environment; then
			echo "ERROR recorder environment rollback was incomplete" >&2
			status=1
			remove_work=0
		fi
	fi
	if [ "$remove_work" -eq 1 ]; then
		rm -rf "$WORK_DIR"
	else
		echo "rollback evidence preserved at $WORK_DIR" >&2
	fi
	exit "$status"
}

for command in awk curl file flock grep head journalctl od python3 runuser sed sha256sum systemctl tr; do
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

install -d -o root -g root -m 0755 "$LKG_DIR"
install -d -o root -g root -m 0755 "$WORK_ROOT"
WORK_DIR=$(mktemp -d "$WORK_ROOT/deploy.XXXXXX")
chmod 0755 "$WORK_DIR"
trap finish EXIT
trap 'exit 1' HUP INT TERM

prepare_candidate "$RECORDER_NAME" prompt-recorder sub2api-prompt-recorder/bulk-delete-v2
prepare_candidate "$VIEWER_NAME" prompt-viewer sub2api-prompt-history-viewer/bulk-delete-v2
if [ "$SELECTED" -eq 0 ]; then
	echo "no staged prompt stack binaries were found" >&2
	exit 1
fi
ensure_viewer_session_key
ensure_recorder_replica_guards
ensure_recorder_admin_credentials
ensure_viewer_recorder_credentials

if systemctl is-active --quiet "$RECORDER_SERVICE"; then
	touch "$WORK_DIR/recorder-active"
fi
if systemctl is-active --quiet "$VIEWER_SERVICE"; then
	touch "$WORK_DIR/viewer-active"
fi

PROMOTION_STARTED=1
stop_stack
install_selected "$RECORDER_NAME"
install_selected "$VIEWER_NAME"
start_original_services

if [ -f "$WORK_DIR/recorder-active" ] &&
	[ -f "$WORK_DIR/viewer-active" ]; then
	/usr/local/sbin/sub2api-prompt-stack-maintain
else
	echo "skipping full maintenance because the original stack was not fully active"
fi
verify_selected_install "$RECORDER_NAME"
verify_selected_install "$VIEWER_NAME"

if [ -f "$WORK_DIR/$RECORDER_NAME.selected" ]; then
	atomic_install "$WORK_DIR/$RECORDER_NAME.candidate" "$LKG_DIR/$RECORDER_NAME"
fi
if [ -f "$WORK_DIR/$VIEWER_NAME.selected" ]; then
	atomic_install "$WORK_DIR/$VIEWER_NAME.candidate" "$LKG_DIR/$VIEWER_NAME"
fi

if [ -f "$WORK_DIR/$RECORDER_NAME.selected" ]; then
	rm -f "$STAGING_DIR/$RECORDER_NAME" || true
fi
if [ -f "$WORK_DIR/$VIEWER_NAME.selected" ]; then
	rm -f "$STAGING_DIR/$VIEWER_NAME" || true
fi

SUCCESS=1
echo "deployed $SELECTED prompt stack binaries"
