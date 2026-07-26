#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "rotate-viewer-password.sh must run as root" >&2
	exit 1
fi

NEW_VIEWER_PASSWORD=${NEW_VIEWER_PASSWORD:-}
if [ "${#NEW_VIEWER_PASSWORD}" -lt 12 ]; then
	echo "NEW_VIEWER_PASSWORD must contain at least 12 characters" >&2
	exit 1
fi
case "$NEW_VIEWER_PASSWORD" in
	*[!A-Za-z0-9._~-]*)
		echo "NEW_VIEWER_PASSWORD contains unsupported characters" >&2
		exit 1
		;;
esac

VIEWER_ENV=/etc/sub2api-prompt-history-viewer.env
VIEWER_SERVICE=sub2api-prompt-history-viewer.service
VIEWER_URL=http://127.0.0.1:58801
BACKUP_ROOT=/opt/sub2api-prompt-stack/credential-backups
LOCK_FILE=/run/lock/sub2api-prompt-stack.lock
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
BACKUP_DIR=$BACKUP_ROOT/$STAMP-$$
PRIVATE_DIR=$(mktemp -d /run/sub2api-viewer-password.XXXXXX)
TEMP_ENV=$(mktemp /etc/sub2api-prompt-history-viewer.env.new.XXXXXX)
SUCCESS=0
chmod 0700 "$PRIVATE_DIR"

wait_for_health() {
	attempt=0
	while [ "$attempt" -lt 30 ]; do
		if systemctl is-active --quiet "$VIEWER_SERVICE" &&
			curl -fsS --max-time 3 "$VIEWER_URL/healthz" >/dev/null; then
			return 0
		fi
		attempt=$((attempt + 1))
		sleep 1
	done
	systemctl --no-pager --full status "$VIEWER_SERVICE" >&2 || true
	journalctl -u "$VIEWER_SERVICE" -n 80 --no-pager >&2 || true
	return 1
}

finish() {
	status=$?
	trap - EXIT HUP INT TERM
	if [ "$SUCCESS" -ne 1 ] && [ -f "$BACKUP_DIR/sub2api-prompt-history-viewer.env" ]; then
		echo "viewer password rotation failed; restoring previous credentials" >&2
		set +e
		install -o root -g root -m 0600 \
			"$BACKUP_DIR/sub2api-prompt-history-viewer.env" \
			"$VIEWER_ENV"
		systemctl restart "$VIEWER_SERVICE"
		wait_for_health
		if [ "$?" -ne 0 ]; then
			echo "ERROR previous viewer credentials could not be restored cleanly" >&2
			status=1
		fi
	fi
	rm -rf "$PRIVATE_DIR"
	rm -f "$TEMP_ENV"
	exit "$status"
}
trap finish EXIT
trap 'exit 1' HUP INT TERM

for command in awk curl flock grep install journalctl od readlink systemctl tr; do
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
if [ ! -f "$VIEWER_ENV" ] || [ -L "$VIEWER_ENV" ]; then
	echo "viewer environment file is missing or unsafe" >&2
	exit 1
fi

username=$(sed -n 's/^VIEWER_USERNAME=//p' "$VIEWER_ENV" | head -n 1)
if [ -z "$username" ]; then
	echo "VIEWER_USERNAME is missing" >&2
	exit 1
fi

install -d -o root -g root -m 0700 "$BACKUP_ROOT" "$BACKUP_DIR"
cp -a "$VIEWER_ENV" "$BACKUP_DIR/sub2api-prompt-history-viewer.env"

NEW_SESSION_KEY=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
if [ "${#NEW_SESSION_KEY}" -ne 64 ]; then
	echo "failed to generate a viewer session key" >&2
	exit 1
fi

awk -v password="$NEW_VIEWER_PASSWORD" -v session_key="$NEW_SESSION_KEY" '
	BEGIN {
		password_replaced = 0
		session_key_replaced = 0
		remember_replaced = 0
	}
	/^VIEWER_PASSWORD=/ {
		if (!password_replaced) {
			print "VIEWER_PASSWORD=" password
			password_replaced = 1
		}
		next
	}
	/^VIEWER_SESSION_KEY=/ {
		if (!session_key_replaced) {
			print "VIEWER_SESSION_KEY=" session_key
			session_key_replaced = 1
		}
		next
	}
	/^VIEWER_REMEMBER_DAYS=/ {
		if (!remember_replaced) {
			print "VIEWER_REMEMBER_DAYS=90"
			remember_replaced = 1
		}
		next
	}
	{ print }
	END {
		if (!password_replaced) {
			print "VIEWER_PASSWORD=" password
		}
		if (!session_key_replaced) {
			print "VIEWER_SESSION_KEY=" session_key
		}
		if (!remember_replaced) {
			print "VIEWER_REMEMBER_DAYS=90"
		}
	}
' "$VIEWER_ENV" >"$TEMP_ENV"
if [ "$(grep -c '^VIEWER_PASSWORD=' "$TEMP_ENV")" -ne 1 ] ||
	[ "$(grep -Ec '^VIEWER_SESSION_KEY=[A-Za-z0-9._~-]{32,}$' "$TEMP_ENV")" -ne 1 ] ||
	[ "$(grep -c '^VIEWER_REMEMBER_DAYS=90$' "$TEMP_ENV")" -ne 1 ]; then
	echo "new viewer environment failed validation" >&2
	exit 1
fi
install -o root -g root -m 0600 "$TEMP_ENV" "$VIEWER_ENV"
unset NEW_SESSION_KEY

systemctl restart "$VIEWER_SERVICE"
wait_for_health

umask 077
printf 'user = "%s:%s"\n' "$username" "$NEW_VIEWER_PASSWORD" >"$PRIVATE_DIR/basic.curl"
printf 'username=%s&password=%s&remember=1' \
	"$username" \
	"$NEW_VIEWER_PASSWORD" >"$PRIVATE_DIR/login.form"
unset NEW_VIEWER_PASSWORD

unauthenticated_code=$(curl -sS -o /dev/null -w '%{http_code}' \
	--max-time 10 "$VIEWER_URL/")
login_page_code=$(curl -sS -o "$PRIVATE_DIR/login.html" -w '%{http_code}' \
	--max-time 10 "$VIEWER_URL/login")
login_code=$(curl -sS -o /dev/null -D "$PRIVATE_DIR/login.headers" \
	-c "$PRIVATE_DIR/cookies.txt" -w '%{http_code}' \
	-H 'Content-Type: application/x-www-form-urlencoded' \
	--data-binary "@$PRIVATE_DIR/login.form" \
	--max-time 10 "$VIEWER_URL/login")
cookie_page_code=$(curl -sS -o /dev/null -w '%{http_code}' \
	-b "$PRIVATE_DIR/cookies.txt" --max-time 10 "$VIEWER_URL/")
cookie_api_code=$(curl -sS -o /dev/null -w '%{http_code}' \
	-b "$PRIVATE_DIR/cookies.txt" --max-time 10 "$VIEWER_URL/api/overview")
basic_api_code=$(curl -sS -o /dev/null -w '%{http_code}' \
	--config "$PRIVATE_DIR/basic.curl" --max-time 10 "$VIEWER_URL/api/overview")

test "$unauthenticated_code" = 303
test "$login_page_code" = 200
test "$login_code" = 303
test "$cookie_page_code" = 200
test "$cookie_api_code" = 200
test "$basic_api_code" = 200
grep -F '在此设备记住 90 天' "$PRIVATE_DIR/login.html" >/dev/null
grep -i '^Location: /' "$PRIVATE_DIR/login.headers" >/dev/null
grep -i '^Set-Cookie: prompt_history_session=' "$PRIVATE_DIR/login.headers" >/dev/null
grep -i 'Max-Age=7776000' "$PRIVATE_DIR/login.headers" >/dev/null
grep -i 'HttpOnly' "$PRIVATE_DIR/login.headers" >/dev/null
grep -i 'SameSite=Lax' "$PRIVATE_DIR/login.headers" >/dev/null

logout_code=$(curl -sS -o /dev/null -D "$PRIVATE_DIR/logout.headers" \
	-b "$PRIVATE_DIR/cookies.txt" -w '%{http_code}' \
	-X POST --max-time 10 "$VIEWER_URL/logout")
test "$logout_code" = 303
grep -i '^Location: /login' "$PRIVATE_DIR/logout.headers" >/dev/null
grep -i '^Set-Cookie: prompt_history_session=' "$PRIVATE_DIR/logout.headers" >/dev/null
grep -i 'Max-Age=0' "$PRIVATE_DIR/logout.headers" >/dev/null

/usr/local/sbin/sub2api-prompt-stack-maintain

SUCCESS=1
echo "viewer password rotated; backup=$BACKUP_DIR remember_days=90"
