#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "install.sh must run as root" >&2
	exit 1
fi

BINARY_PATH=${1:-}
if [ -z "$BINARY_PATH" ] || [ ! -f "$BINARY_PATH" ] || [ ! -r "$BINARY_PATH" ] || [ ! -x "$BINARY_PATH" ]; then
	echo "usage: [AUTH_TOKEN=<token>] [ADMIN_TOKEN=<token>] [RESET_CONFIG=1] deploy/install.sh <linux-amd64-binary>" >&2
	exit 1
fi

AUTH_TOKEN=${AUTH_TOKEN:-}
ADMIN_TOKEN=${ADMIN_TOKEN:-}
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
if ! command -v file >/dev/null 2>&1; then
	echo "the file command is required to validate the binary" >&2
	exit 1
fi
for command in od runuser tr; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "$command is required to install the recorder" >&2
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

SERVICE_USER=prompt-recorder
SERVICE_GROUP=prompt-recorder
STATE_DIR=/var/lib/sub2api-prompt-recorder
ENV_FILE=/etc/sub2api-prompt-recorder.env
SERVICE_FILE=/etc/systemd/system/sub2api-prompt-recorder.service
VIEWER_ENV_FILE=/etc/sub2api-prompt-history-viewer.env
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

if [ -e "$ENV_FILE" ] ||
	[ -e "$SERVICE_FILE" ] ||
	[ -e /usr/local/bin/sub2api-prompt-recorder ]; then
	echo "install.sh is only for a first installation; use sub2api-prompt-stack-redeploy for upgrades" >&2
	exit 1
fi

validate_token() {
	if [ "${#AUTH_TOKEN}" -lt 32 ]; then
		echo "AUTH_TOKEN must contain at least 32 characters" >&2
		exit 1
	fi
	case "$AUTH_TOKEN" in
		*[!A-Za-z0-9._~-]*)
			echo "AUTH_TOKEN contains unsupported characters" >&2
			exit 1
			;;
	esac
}

generate_admin_token() {
	od -An -N32 -tx1 /dev/urandom | tr -d ' \n'
}

validate_admin_token() {
	if [ "${#ADMIN_TOKEN}" -lt 32 ]; then
		echo "ADMIN_TOKEN must contain at least 32 characters" >&2
		exit 1
	fi
	case "$ADMIN_TOKEN" in
		*[!A-Za-z0-9._~-]*)
			echo "ADMIN_TOKEN contains unsupported characters" >&2
			exit 1
			;;
	esac
	if [ "$ADMIN_TOKEN" = "$EFFECTIVE_AUTH_TOKEN" ]; then
		echo "ADMIN_TOKEN must differ from AUTH_TOKEN" >&2
		exit 1
	fi
}

if [ ! -f "$ENV_FILE" ] || [ "$RESET_CONFIG" = "1" ]; then
	validate_token
	EFFECTIVE_AUTH_TOKEN=$AUTH_TOKEN
	if [ -z "$ADMIN_TOKEN" ]; then
		ADMIN_TOKEN=$(generate_admin_token)
	fi
	validate_admin_token
elif [ -n "$AUTH_TOKEN" ]; then
	validate_token
	EFFECTIVE_AUTH_TOKEN=$AUTH_TOKEN
elif ! grep -Eq '^AUTH_TOKEN=[A-Za-z0-9._~-]{32,}$' "$ENV_FILE"; then
	echo "existing environment file does not contain a valid AUTH_TOKEN" >&2
	exit 1
else
	EFFECTIVE_AUTH_TOKEN=$(sed -n 's/^AUTH_TOKEN=//p' "$ENV_FILE" | head -n 1)
fi
if [ -f "$ENV_FILE" ] && [ "$RESET_CONFIG" != "1" ]; then
	if [ -z "$ADMIN_TOKEN" ]; then
		ADMIN_TOKEN=$(sed -n 's/^ADMIN_TOKEN=//p' "$ENV_FILE" | head -n 1)
	fi
	if [ "${#ADMIN_TOKEN}" -lt 32 ]; then
		ADMIN_TOKEN=$(generate_admin_token)
	fi
	validate_admin_token
fi

if ! getent group "$SERVICE_GROUP" >/dev/null 2>&1; then
	groupadd --system "$SERVICE_GROUP"
fi
if ! id "$SERVICE_USER" >/dev/null 2>&1; then
	useradd \
		--system \
		--gid "$SERVICE_GROUP" \
		--home-dir "$STATE_DIR" \
		--shell /usr/sbin/nologin \
		"$SERVICE_USER"
fi

install -d -o root -g root -m 0755 /opt/sub2api-prompt-stack/work
TEST_DIR=$(mktemp -d /opt/sub2api-prompt-stack/work/recorder-install.XXXXXX)
chmod 0755 "$TEST_DIR"
TEST_BINARY="$TEST_DIR/sub2api-prompt-recorder"
install -o root -g root -m 0755 "$BINARY_PATH" "$TEST_BINARY"
if [ "$(runuser -u "$SERVICE_USER" -- "$TEST_BINARY" --self-test)" != \
	"sub2api-prompt-recorder/bulk-delete-v2" ]; then
	rm -rf "$TEST_DIR"
	echo "binary self-test failed or lacks the required deletion contract" >&2
	exit 1
fi

install -d -o "$SERVICE_USER" -g "$SERVICE_GROUP" -m 0750 "$STATE_DIR"
install -o root -g root -m 0755 "$TEST_BINARY" /usr/local/bin/sub2api-prompt-recorder
rm -rf "$TEST_DIR"
install -o root -g root -m 0644 "$SCRIPT_DIR/prompt-recorder.service" "$SERVICE_FILE"

if [ ! -f "$ENV_FILE" ] || [ "$RESET_CONFIG" = "1" ]; then
	umask 077
	TEMP_ENV=$(mktemp)
	trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
	{
			printf '%s\n' \
					'LISTEN_ADDR=0.0.0.0:58800' \
					'ADMIN_LISTEN_ADDR=127.0.0.1:58802' \
					"DB_PATH=$STATE_DIR/prompt-history.sqlite3" \
					"LEGACY_ARCHIVE_DIR=$STATE_DIR/logs" \
					'LEGACY_REPLICA_MARKER=/etc/sub2api-prompt-replicas-present' \
					"AUTH_TOKEN=$AUTH_TOKEN" \
					"ADMIN_TOKEN=$ADMIN_TOKEN" \
			'MODEL_ID=prompt-recorder-safe' \
			'MAX_BODY_BYTES=2097152' \
				'QUEUE_CAPACITY=8192' \
				'MAX_QUEUE_BYTES=134217728' \
				'MAX_BATCH_ENTRIES=256' \
				'BATCH_WINDOW=10ms' \
				'RETENTION_DAYS=90' \
				'MAX_TOTAL_BYTES=85899345920' \
				'ZSTD_LEVEL=3' \
				'CLEANUP_INTERVAL=15m' \
				'SHUTDOWN_TIMEOUT=150s' \
				'TRUST_PROXY_HEADERS=false' \
				'PREVIEW_RUNES=320'
	} >"$TEMP_ENV"
	install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
elif [ -n "$AUTH_TOKEN" ]; then
	umask 077
	TEMP_ENV=$(mktemp)
	trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
	awk -v token="$AUTH_TOKEN" '
		BEGIN { replaced = 0 }
		/^AUTH_TOKEN=/ {
			if (!replaced) {
				print "AUTH_TOKEN=" token
				replaced = 1
			}
			next
		}
		{ print }
		END {
			if (!replaced) {
				print "AUTH_TOKEN=" token
			}
		}
	' "$ENV_FILE" >"$TEMP_ENV"
		install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
	fi

umask 077
TEMP_ENV=$(mktemp)
trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
awk '
	!/^ADMIN_LISTEN_ADDR=/ && !/^ADMIN_TOKEN=/ { print }
' "$ENV_FILE" >"$TEMP_ENV"
printf '%s\n' 'ADMIN_LISTEN_ADDR=127.0.0.1:58802' >>"$TEMP_ENV"
printf 'ADMIN_TOKEN=%s\n' "$ADMIN_TOKEN" >>"$TEMP_ENV"
install -o root -g root -m 0600 "$TEMP_ENV" "$ENV_FILE"
rm -f "$TEMP_ENV"
trap - EXIT HUP INT TERM

VIEWER_WAS_ACTIVE=0
if [ -f "$VIEWER_ENV_FILE" ]; then
	if systemctl is-active --quiet sub2api-prompt-history-viewer.service; then
		VIEWER_WAS_ACTIVE=1
	fi
	TEMP_ENV=$(mktemp)
	trap 'rm -f "$TEMP_ENV"' EXIT HUP INT TERM
	awk '
		!/^RECORDER_ADMIN_URL=/ && !/^RECORDER_ADMIN_TOKEN=/ { print }
	' "$VIEWER_ENV_FILE" >"$TEMP_ENV"
	printf '%s\n' 'RECORDER_ADMIN_URL=http://127.0.0.1:58802' >>"$TEMP_ENV"
	printf 'RECORDER_ADMIN_TOKEN=%s\n' "$ADMIN_TOKEN" >>"$TEMP_ENV"
	install -o root -g root -m 0600 "$TEMP_ENV" "$VIEWER_ENV_FILE"
	rm -f "$TEMP_ENV"
	trap - EXIT HUP INT TERM
fi
unset AUTH_TOKEN ADMIN_TOKEN EFFECTIVE_AUTH_TOKEN
chown root:root "$ENV_FILE"
chmod 0600 "$ENV_FILE"

systemctl daemon-reload
systemctl enable --now sub2api-prompt-recorder.service
systemctl restart sub2api-prompt-recorder.service
if [ "$VIEWER_WAS_ACTIVE" -eq 1 ]; then
	systemctl restart sub2api-prompt-history-viewer.service
fi
systemctl --no-pager --full status sub2api-prompt-recorder.service
