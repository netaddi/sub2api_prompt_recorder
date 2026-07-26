#!/bin/sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUTPUT_DIR=${1:-"$ROOT_DIR/dist/release"}
case "$OUTPUT_DIR" in
	/*) ;;
	*) OUTPUT_DIR=$ROOT_DIR/$OUTPUT_DIR ;;
esac
DIST_DIR=$(dirname "$OUTPUT_DIR")
STAGE_DIR=
PREVIOUS_DIR=

cleanup() {
	status=$?
	trap - EXIT HUP INT TERM
	set +e
	if [ -n "$STAGE_DIR" ] && [ -d "$STAGE_DIR" ]; then
		rm -rf "$STAGE_DIR"
	fi
	if [ -n "$PREVIOUS_DIR" ] && [ -d "$PREVIOUS_DIR" ] && [ ! -e "$OUTPUT_DIR" ]; then
		mv "$PREVIOUS_DIR" "$OUTPUT_DIR"
	fi
	exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

for command in file find go install mktemp sha256sum sort; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "required command is missing: $command" >&2
		exit 1
	fi
done

mkdir -p "$DIST_DIR"
STAGE_DIR=$(mktemp -d "$DIST_DIR/.release.XXXXXX")

(
	cd "$ROOT_DIR"
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
		-o "$STAGE_DIR/sub2api-prompt-recorder" ./cmd/prompt-recorder
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
		-o "$STAGE_DIR/sub2api-prompt-history-viewer" ./cmd/prompt-history-viewer
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
		-o "$STAGE_DIR/sub2api-prompt-log-migrate" ./cmd/prompt-log-migrate
)

install -m 0755 "$ROOT_DIR/deploy/migrate-dedup.sh" "$STAGE_DIR/migrate-dedup.sh"
install -m 0755 "$ROOT_DIR/deploy/install-maintenance.sh" "$STAGE_DIR/install-maintenance.sh"
install -m 0755 "$ROOT_DIR/deploy/prompt-stack-maintain.sh" "$STAGE_DIR/prompt-stack-maintain.sh"
install -m 0755 "$ROOT_DIR/deploy/prompt-stack-redeploy.sh" "$STAGE_DIR/prompt-stack-redeploy.sh"
install -m 0755 "$ROOT_DIR/deploy/prompt-stack-maintain.sh" "$STAGE_DIR/sub2api-prompt-stack-maintain"
install -m 0755 "$ROOT_DIR/deploy/prompt-stack-redeploy.sh" "$STAGE_DIR/sub2api-prompt-stack-redeploy"
install -m 0755 "$ROOT_DIR/deploy/purge-legacy-archives.sh" "$STAGE_DIR/purge-legacy-archives.sh"
install -m 0755 "$ROOT_DIR/deploy/rotate-viewer-password.sh" "$STAGE_DIR/rotate-viewer-password.sh"
install -m 0644 "$ROOT_DIR/deploy/prompt-recorder.service" "$STAGE_DIR/sub2api-prompt-recorder.service"
install -m 0644 "$ROOT_DIR/deploy/prompt-history-viewer.service" "$STAGE_DIR/sub2api-prompt-history-viewer.service"
install -m 0644 "$ROOT_DIR/deploy/prompt-recorder.env.example" "$STAGE_DIR/prompt-recorder.env.example"
install -m 0644 "$ROOT_DIR/deploy/prompt-history-viewer.env.example" "$STAGE_DIR/prompt-history-viewer.env.example"
install -m 0644 "$ROOT_DIR/deploy/sub2api-prompt-maintenance.sudoers" "$STAGE_DIR/sub2api-prompt-maintenance.sudoers"
install -m 0644 "$ROOT_DIR/README.md" "$STAGE_DIR/README.md"
install -d -m 0755 "$STAGE_DIR/docs"
for document in "$ROOT_DIR"/docs/*.md; do
	install -m 0644 "$document" "$STAGE_DIR/docs/$(basename "$document")"
done

for binary in \
	"$STAGE_DIR/sub2api-prompt-recorder" \
	"$STAGE_DIR/sub2api-prompt-history-viewer" \
	"$STAGE_DIR/sub2api-prompt-log-migrate"
do
	info=$(file -b "$binary")
	case "$info" in
		*"ELF 64-bit"*"executable"*"x86-64"*"statically linked"*) ;;
		*)
			echo "release binary is not a static Linux x86-64 ELF: $binary ($info)" >&2
			exit 1
			;;
	esac
	go version -m "$binary" >/dev/null
done

(
	cd "$ROOT_DIR"
	{
		find cmd deploy docs internal -type f -print
		printf '%s\n' .gitignore README.md go.mod go.sum
	} | sort | while IFS= read -r source_path; do
		sha256sum "$source_path"
	done
) >"$STAGE_DIR/SOURCE-SHA256SUMS"

{
	printf 'built_at_utc=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	printf 'go_version=%s\n' "$(go version)"
	printf 'source_manifest_sha256=%s\n' \
		"$(sha256sum "$STAGE_DIR/SOURCE-SHA256SUMS" | awk '{ print $1 }')"
} >"$STAGE_DIR/BUILD-INFO"

(
	cd "$STAGE_DIR"
	find . -type f ! -name SHA256SUMS -print |
		sort |
		while IFS= read -r release_path; do
			sha256sum "${release_path#./}"
		done
) >"$STAGE_DIR/SHA256SUMS"
(
	cd "$STAGE_DIR"
	sha256sum -c SHA256SUMS >/dev/null
)

if [ -e "$OUTPUT_DIR" ]; then
	PREVIOUS_DIR=$OUTPUT_DIR.previous.$$
	if [ -e "$PREVIOUS_DIR" ]; then
		echo "temporary previous-release path already exists: $PREVIOUS_DIR" >&2
		exit 1
	fi
	mv "$OUTPUT_DIR" "$PREVIOUS_DIR"
fi
mv "$STAGE_DIR" "$OUTPUT_DIR"
STAGE_DIR=
if [ -n "$PREVIOUS_DIR" ]; then
	rm -rf "$PREVIOUS_DIR"
	PREVIOUS_DIR=
fi
echo "release built at $OUTPUT_DIR"
