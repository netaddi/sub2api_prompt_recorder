#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "install-viewer.sh must run as root" >&2
	exit 1
fi

BINARY_PATH=${1:-}
if [ -z "$BINARY_PATH" ] || [ ! -f "$BINARY_PATH" ] || [ ! -r "$BINARY_PATH" ] || [ ! -x "$BINARY_PATH" ]; then
	echo "usage: [VIEWER_PASSWORD=<password>] [VIEWER_SESSION_KEY=<key>] [RECORDER_ADMIN_TOKEN=<token>] [RESET_CONFIG=1] deploy/install-viewer.sh <linux-amd64-binary>" >&2
	exit 1
fi

VIEWER_PASSWORD=${VIEWER_PASSWORD:-}
VIEWER_SESSION_KEY=${VIEWER_SESSION_KEY:-}
VIEWER_USERNAME=${VIEWER_USERNAME:-admin}
RECORDER_ADMIN_URL=${RECORDER_ADMIN_URL:-http://127.0.0.1:8802}
RECORDER_ADMIN_TOKEN=${RECORDER_ADMIN_TOKEN:-}
RESET_CONFIG=${RESET_CONFIG:-0}
case "$RESET_CONFIG" in
	0 | 1) ;;
	*)
		echo "RESET_CONFIG must be 0 or 1" >&2
		exit 1
		;;
esac

if [ "$(uname -m)" != "x86_64" ]; then
	echo "this installer expects an x86_64 Debian host" >&2
	exit 1
fi
for command in file head od runuser sed tr; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "$command is required to install the viewer" >&2
		exit 1
	fi
done
BINARY_INFO=$(file -b "$BINARY_PATH")
case "$BINARY_INFO" in
	*"ELF 64-bit"*"executable"*"x86-64"*"statically linked"*) ;;
	*)
		echo "binary must be a static Linux x86-64 ELF executable: $BINARY_INFO" >&2
		exit 1
		;;
esac

SERVICE_USER=prompt-viewer
SERVICE_GROUP=prompt-recorder
STATE_DIR=/var/lib/sub2api-prompt-recorder
DB_PATH=$STATE_DIR/prompt-history.sqlite3
ENV_FILE=/etc/sub2api-prompt-history-viewer.env
RECORDER_ENV_FILE=/etc/sub2api-prompt-recorder.env
SERVICE_FILE=/etc/systemd/system/sub2api-prompt-history-viewer.service
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

if [ -e "$ENV_FILE" ] ||
	[ -e "$SERVICE_FILE" ] ||
	[ -e /usr/local/bin/sub2api-prompt-history-viewer ]; then
	echo "install-viewer.sh is only for a first installation; use sub2api-prompt-stack-redeploy for upgrades" >&2
	exit 1
fi

validate_credentials() {
	if [ -z "$VIEWER_USERNAME" ]; then
		echo "VIEWER_USERNAME is required" >&2
		exit 1
	fi
	case "$VIEWER_USERNAME" in
		*[!A-Za-z0-9._~-]*)
			echo "VIEWER_USERNAME contains unsupported characters" >&2
			exit 1
			;;
	esac
	if [ "${#VIEWER_PASSWORD}" -lt 12 ]; then
		echo "VIEWER_PASSWORD must contain at least 12 characters" >&2
		exit 1
	fi
	case "$VIEWER_PASSWORD" in
		*[!A-Za-z0-9._~-]*)
			echo "VIEWER_PASSWORD contains unsupported characters" >&2
			exit 1
			;;
	esac
}

generate_session_key() {
	od -An -N32 -tx1 /dev/urandom | tr -d ' \n'
}

validate_session_key() {
	if [ "${#VIEWER_SESSION_KEY}" -lt 32 ]; then
		echo "VIEWER_SESSION_KEY must contain at least 32 characters" >&2
		exit 1
	fi
	case "$VIEWER_SESSION_KEY" in
		*[!A-Za-z0-9._~-]*)
			echo "VIEWER_SESSION_KEY contains unsupported characters" >&2
			exit 1
			;;
	esac
}

load_and_validate_recorder_credentials() {
	case "$RECORDER_ADMIN_URL" in
		http://127.0.0.1:* | http://localhost:* | http://localhost) ;;
		*)
			echo "RECORDER_ADMIN_URL must use a local HTTP address" >&2
			exit 1
			;;
	esac
	if [ -z "$RECORDER_ADMIN_TOKEN" ] && [ -f "$RECORDER_ENV_FILE" ]; then
		RECORDER_ADMIN_TOKEN=$(sed -n 's/^ADMIN_TOKEN=//p' "$RECORDER_ENV_FILE" | head -n 1)
	fi
	if [ "${#RECORDER_ADMIN_TOKEN}" -lt 32 ]; then
		echo "RECORDER_ADMIN_TOKEN must contain at least 32 characters" >&2
		exit 1
	fi
	case "$RECORDER_ADMIN_TOKEN" in
		*[!A-Za-z0-9._~-]*)
			echo "RECORDER_ADMIN_TOKEN contains unsupported characters" >&2
			exit 1
			;;
	esac
}

load_and_validate_recorder_credentials

if [ ! -f "$ENV_FILE" ] || [ "$RESET_CONFIG" = "1" ]; then
	validate_credentials
elif [ -n "$VIEWER_PASSWORD" ]; then
	validate_credentials
elif ! grep -Eq '^VIEWER_PASSWORD=[A-Za-z0-9._~-]{12,}$' "$ENV_FILE"; then
	echo "existing environment file does not contain a valid VIEWER_PASSWORD" >&2
	exit 1
fi

if ! getent group "$SERVICE_GROUP" >/dev/null 2>&1; then
	echo "the prompt-recorder group does not exist; install the recorder first" >&2
	exit 1
fi
if ! id "$SERVICE_USER" >/dev/null 2>&1; then
	useradd \
		--system \
		--gid "$SERVICE_GROUP" \
		--home-dir /nonexistent \
		--shell /usr/sbin/nologin \
		"$SERVICE_USER"
fi
if [ ! -d "$STATE_DIR" ]; then
	echo "prompt state directory does not exist: $STATE_DIR" >&2
	exit 1
fi

install -d -o root -g root -m 0755 /opt/sub2api-prompt-stack/work
TEST_DIR=$(mktemp -d /opt/sub2api-prompt-stack/work/viewer-install.XXXXXX)
chmod 0755 "$TEST_DIR"
TEST_BINARY="$TEST_DIR/sub2api-prompt-history-viewer"
install -o root -g root -m 0755 "$BINARY_PATH" "$TEST_BINARY"
if [ "$(runuser -u "$SERVICE_USER" -- "$TEST_BINARY" --self-test)" != \
	"sub2api-prompt-history-viewer/bulk-delete-v2" ]; then
	rm -rf "$TEST_DIR"
	echo "binary self-test failed or lacks the required deletion contract" >&2
	exit 1
fi

install -o root -g root -m 0755 "$TEST_BINARY" /usr/local/bin/sub2api-prompt-history-viewer
rm -rf "$TEST_DIR"
install -o root -g root -m 0644 "$SCRIPT_DIR/prompt-history-viewer.service" "$SERVICE_FILE"

if [ ! -f "$ENV_FILE" ] || [ "$RESET_CONFIG" = "1" ]; then
	umask 077
	TEMP_ENV=$(mktemp)
	trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
	{
		printf '%s\n' \
			'LISTEN_ADDR=0.0.0.0:8801' \
			"DB_PATH=$DB_PATH" \
			"VIEWER_USERNAME=$VIEWER_USERNAME" \
			"VIEWER_PASSWORD=$VIEWER_PASSWORD" \
			'VIEWER_REMEMBER_DAYS=90' \
			'DEFAULT_PAGE_SIZE=50' \
			'MAX_PAGE_SIZE=100' \
			'MAX_RECORD_BYTES=4194304' \
			'MAX_CONCURRENT_READS=4' \
			'SEARCH_CANDIDATE_SIZE=256' \
			'QUERY_TIMEOUT=20s' \
			'DELETE_TIMEOUT=2m' \
			"RECORDER_ADMIN_URL=$RECORDER_ADMIN_URL" \
			"RECORDER_ADMIN_TOKEN=$RECORDER_ADMIN_TOKEN" \
			'SHUTDOWN_TIMEOUT=150s'
	} >"$TEMP_ENV"
	install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
	rm -f "$TEMP_ENV"
	trap - EXIT HUP INT TERM
elif [ -n "$VIEWER_PASSWORD" ]; then
	umask 077
	TEMP_ENV=$(mktemp)
	trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
	awk -v username="$VIEWER_USERNAME" -v password="$VIEWER_PASSWORD" '
		BEGIN { username_replaced = 0; password_replaced = 0 }
		/^VIEWER_USERNAME=/ {
			if (!username_replaced) {
				print "VIEWER_USERNAME=" username
				username_replaced = 1
			}
			next
		}
		/^VIEWER_PASSWORD=/ {
			if (!password_replaced) {
				print "VIEWER_PASSWORD=" password
				password_replaced = 1
			}
			next
		}
		{ print }
		END {
			if (!username_replaced) {
				print "VIEWER_USERNAME=" username
			}
			if (!password_replaced) {
				print "VIEWER_PASSWORD=" password
			}
		}
	' "$ENV_FILE" >"$TEMP_ENV"
	install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
	rm -f "$TEMP_ENV"
	trap - EXIT HUP INT TERM
fi

umask 077
TEMP_ENV=$(mktemp)
trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
awk '
	!/^LISTEN_ADDR=/ { print }
' "$ENV_FILE" >"$TEMP_ENV"
printf '%s\n' 'LISTEN_ADDR=0.0.0.0:8801' >>"$TEMP_ENV"
install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
rm -f "$TEMP_ENV"
trap - EXIT HUP INT TERM

if [ -n "$VIEWER_SESSION_KEY" ] ||
	[ -n "$VIEWER_PASSWORD" ] ||
	! grep -Eq '^VIEWER_SESSION_KEY=[A-Za-z0-9._~-]{32,}$' "$ENV_FILE"; then
	if [ -z "$VIEWER_SESSION_KEY" ]; then
		VIEWER_SESSION_KEY=$(generate_session_key)
	fi
	validate_session_key
	umask 077
	TEMP_ENV=$(mktemp)
	trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
	awk -v session_key="$VIEWER_SESSION_KEY" '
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
	' "$ENV_FILE" >"$TEMP_ENV"
	install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
	rm -f "$TEMP_ENV"
	trap - EXIT HUP INT TERM
fi

umask 077
TEMP_ENV=$(mktemp)
trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
awk '
	!/^RECORDER_ADMIN_URL=/ && !/^RECORDER_ADMIN_TOKEN=/ { print }
' "$ENV_FILE" >"$TEMP_ENV"
printf 'RECORDER_ADMIN_URL=%s\n' "$RECORDER_ADMIN_URL" >>"$TEMP_ENV"
printf 'RECORDER_ADMIN_TOKEN=%s\n' "$RECORDER_ADMIN_TOKEN" >>"$TEMP_ENV"
install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
rm -f "$TEMP_ENV"
trap - EXIT HUP INT TERM

unset VIEWER_PASSWORD VIEWER_SESSION_KEY RECORDER_ADMIN_TOKEN
chown root:root "$ENV_FILE"
chmod 0600 "$ENV_FILE"

systemctl daemon-reload
systemctl enable --now sub2api-prompt-history-viewer.service
systemctl restart sub2api-prompt-history-viewer.service
systemctl --no-pager --full status sub2api-prompt-history-viewer.service
