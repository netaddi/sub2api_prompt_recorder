#!/bin/sh
set -eu

if [ "$(id -u)" -ne 0 ]; then
	echo "install-maintenance.sh must run as root" >&2
	exit 1
fi

MAINTENANCE_USER=${MAINTENANCE_USER:-wangyin}
SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
STAGING_DIR=/var/tmp/sub2api-prompt-maintenance
LKG_DIR=/opt/sub2api-prompt-stack/last-known-good
SUDOERS_FILE=/etc/sudoers.d/zz-sub2api-prompt-maintenance
LEGACY_SUDOERS_FILE=/etc/sudoers.d/sub2api-prompt-maintenance

if ! id "$MAINTENANCE_USER" >/dev/null 2>&1; then
	echo "maintenance user does not exist: $MAINTENANCE_USER" >&2
	exit 1
fi
if [ "$MAINTENANCE_USER" != "wangyin" ]; then
	echo "the bundled sudoers policy is restricted to wangyin" >&2
	exit 1
fi
for command in file curl python3 stat visudo runuser sha256sum; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "required command is missing: $command" >&2
		exit 1
	fi
done

install -o root -g root -m 0755 "$SCRIPT_DIR/prompt-stack-maintain.sh" /usr/local/sbin/sub2api-prompt-stack-maintain
install -o root -g root -m 0755 "$SCRIPT_DIR/prompt-stack-redeploy.sh" /usr/local/sbin/sub2api-prompt-stack-redeploy
install -o root -g root -m 0700 "$SCRIPT_DIR/purge-legacy-archives.sh" /usr/local/sbin/sub2api-prompt-purge-legacy-archives
install -o root -g root -m 0700 "$SCRIPT_DIR/rotate-viewer-password.sh" /usr/local/sbin/sub2api-prompt-viewer-rotate-password
install -d -o "$MAINTENANCE_USER" -g "$MAINTENANCE_USER" -m 0750 "$STAGING_DIR"
install -d -o root -g root -m 0755 "$LKG_DIR"

if [ -x /usr/local/bin/sub2api-prompt-recorder ]; then
	install -o root -g root -m 0755 /usr/local/bin/sub2api-prompt-recorder "$LKG_DIR/sub2api-prompt-recorder"
fi
if [ -x /usr/local/bin/sub2api-prompt-history-viewer ]; then
	install -o root -g root -m 0755 /usr/local/bin/sub2api-prompt-history-viewer "$LKG_DIR/sub2api-prompt-history-viewer"
fi
for environment_file in \
	/etc/sub2api-prompt-recorder.env \
	/etc/sub2api-prompt-history-viewer.env
do
	if [ -f "$environment_file" ]; then
		chown root:root "$environment_file"
		chmod 0600 "$environment_file"
	fi
done

visudo -cf "$SCRIPT_DIR/sub2api-prompt-maintenance.sudoers"
install -o root -g root -m 0440 "$SCRIPT_DIR/sub2api-prompt-maintenance.sudoers" "$SUDOERS_FILE"
visudo -cf "$SUDOERS_FILE"
rm -f "$LEGACY_SUDOERS_FILE"
echo "prompt stack maintenance entry installed"
