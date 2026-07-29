# Sub2API Prompt Recorder

A small OpenAI-compatible endpoint that records every received prompt and
always returns a safe classification. It performs no content analysis.

Detailed references:

- [Design and deletion guarantees](docs/design.md)
- [HTTP API reference](docs/api.md)
- [Debian deployment and upgrades](docs/deployment.md)
- [Operations and recovery](docs/operations.md)

## Endpoints

- `GET /healthz`
- `GET /v1/models`
- `POST /v1/chat/completions`
- `POST /v1/moderations`
- `GET /stats`

All public endpoints except `/healthz` require
`Authorization: Bearer <AUTH_TOKEN>`.

The destructive endpoint is served by a separate LAN/admin listener
(`0.0.0.0:8802` by default):

- `DELETE /admin/records/{id}`
- `POST /admin/records/bulk-delete`

It requires `Authorization: Bearer <ADMIN_TOKEN>`. The admin token must be
independent from the ingestion token. The public listener does not register
either admin route. The bulk route accepts a server-generated record ID set; it
is not exposed directly to browsers.

The Chat Completions response always contains:

```text
Safety: Safe
Categories: None
```

The Moderations response always returns `flagged: false`.

## Storage

The recorder stores history in SQLite WAL mode. A persistent SHA-256 index is
computed from length-prefixed `(request_kind, model, dedup_content_sha256)`
values. A simple single-user text message keeps the legacy prompt digest so
new retries match migrated history. Multi-message, role-sensitive, and
multimodal chat inputs use a canonical JSON digest, preventing semantically
different requests with the same extracted text from being merged. The
normalized schema has two main tables:

- `records` stores each exact prompt once, compressed with Zstandard, together
  with its first/latest metadata and total request count.
- `occurrences` stores compact per-request timestamps, sources, and monotonically
  increasing occurrence numbers. It uses an internal
  integer record key, while repeated IP/user-agent pairs are normalized into a
  separate source table.

An exact retry therefore updates one indexed row and appends one compact
occurrence instead of writing the prompt body again. Different models or API
request kinds are intentionally kept as different records. Authorization
headers are never stored.

`RETENTION_DAYS` removes old occurrences and records with no retained
occurrences. `MAX_TOTAL_BYTES` constrains the combined main database, WAL, and
SHM footprint. Before each transaction the writer reserves a conservative
worst-case growth allowance; a temporarily pinned WAL returns HTTP 503 instead
of allowing unbounded growth. The defaults are 90 days and 80 GiB.

Permanent deletion is serialized through the same writer as prompt ingestion.
Single-record and search-result deletion remove selected records in one
transaction, cascade through every retained occurrence, remove newly
unreferenced source rows, clear the source cache, and do not return success
until SQLite's `secure_delete` mode has zeroed deleted cells and the WAL has
been checkpointed and truncated. Large ID sets use fixed indexed batches
inside that transaction and create no temporary table. Deletion creates no
tombstone, so a genuinely new request with the same prompt starts a new record.
The first startup of a database created by an older build also performs a full
secure `VACUUM` before marking the database as having a clean deletion
baseline.

When `LEGACY_ARCHIVE_DIR` or `LEGACY_REPLICA_MARKER` indicates that a migrated
`.jsonl.zst`, `.jsonl.zst.partial`, or failed migration database still exists,
permanent deletion returns HTTP 409. This prevents the UI from claiming that a
record was erased while an independent pre-migration copy still exists.

## Delivery behavior

The HTTP handler returns success only after its SQLite transaction commits with
`synchronous=FULL`. Requests are group-committed through one ordered writer.
Storage failures return HTTP 503 and a fatal writer error exits the process so
systemd can restart it. The queue is bounded by both record count and bytes and
applies backpressure instead of silently dropping prompts.

Responses include `audit.duplicate` and `audit.occurrence_count`. Exact retries
return the stable ID of the original prompt record.

## Build

```bash
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o dist/sub2api-prompt-recorder ./cmd/prompt-recorder
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o dist/sub2api-prompt-history-viewer ./cmd/prompt-history-viewer
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o dist/sub2api-prompt-log-migrate ./cmd/prompt-log-migrate
```

For a complete deployment bundle with matching scripts, static binaries,
documentation, source checksums, and a verified `SHA256SUMS` manifest:

```bash
./deploy/build-release.sh
```

## Install on Debian

The install script creates the dedicated system user, state directory,
environment file, binary, and systemd unit, then enables and starts the service:

```bash
sudo AUTH_TOKEN="$(openssl rand -hex 32)" \
  ./deploy/install.sh ./dist/sub2api-prompt-recorder-linux-amd64
```

The environment file is installed root-only. systemd reads it before dropping
to the service account. The installer generates a separate admin token unless
`ADMIN_TOKEN` is supplied. The installer refuses to overwrite an existing
installation; upgrades use the validated redeploy helper described below.
Before installing the binary, it requires a static Linux x86-64 ELF and
executes its built-in `--self-test` as the unprivileged service account.

## Prompt history viewer

The separate read-only viewer listens on LAN port 8801 and cannot write to the
state directory. It should not be exposed by a public NAT rule. It shows each
prompt once, sorted by its latest request, with the first/latest timestamps and
aggregate request count. The detail view loads the compressed prompt once and
exposes a newest-first timeline labeled with the
exact occurrence number. It also provides cursor pagination and full-text
search across complete prompts. Concurrent decompression is bounded and every
query has a hard timeout.

Viewer history APIs:

- `GET /api/overview`
- `GET /api/records`
- `GET /api/records/{id}`
- `GET /api/records/{id}/occurrences`
- `DELETE /api/records/{id}`
- `POST /api/search-deletions`
- `DELETE /api/search-deletions/{plan_token}`

The viewer remains read-only against SQLite. Its authenticated delete route
forwards over loopback to the recorder's separate LAN/admin listener, keeping
the recorder as the sole database writer and keeping both recorder bearer
tokens out of the browser. Port 8802 must remain unpublished by public NAT and
restricted to trusted LAN clients. The installer copies only the admin token
from the recorder's root-only environment file into the viewer's root-only
environment file. Rotating the public ingestion token does not interrupt
deletion.

The viewer and admin listeners explicitly use IPv4 sockets. Their configuration
accepts only wildcard IPv4, loopback IPv4, or RFC1918 private IPv4 addresses,
so a host's global IPv6 address cannot expose them accidentally.

Bulk deletion is available only after a non-empty full-text search completes.
The first search page receives a 15-minute signed receipt. Preparing deletion
validates that receipt, freezes every matching record ID in one read-only
SQLite snapshot, and returns exact unique-record and occurrence counts. The
five-minute in-memory plan is executed only after a second UI confirmation.
Changing the query, using an empty query, altering or replaying a token, or
restarting the viewer invalidates the operation. The snapshot does not delete
new unique matches that arrive after it was created.

Install it after the recorder:

```bash
sudo VIEWER_PASSWORD="$(openssl rand -hex 24)" \
  ./deploy/install-viewer.sh ./dist/sub2api-prompt-history-viewer
```

The page provides a login form with a password visibility control and a signed,
`HttpOnly`, `SameSite=Lax` cookie. Failed browser logins keep both fields in
place. Selecting "remember this device" keeps the browser session for 90 days.
The installer generates an independent random `VIEWER_SESSION_KEY`, and the
password rotation helper rotates that key so every existing session is
invalidated. History APIs also continue to accept HTTP Basic authentication for
maintenance tools. The viewer installer is also first-install only; binary
upgrades use the redeploy helper. Credentials, session cookies, and prompt
contents cross the network in plaintext when the viewer is exposed without
HTTPS.

Rotate the viewer password with an automatic health-check rollback:

```bash
sudo NEW_VIEWER_PASSWORD='replace-with-12-or-more-characters' \
  ./deploy/rotate-viewer-password.sh
```

## Maintenance helpers

`install-maintenance.sh` installs two fixed-purpose root helpers and a narrowly
scoped sudoers policy for the `wangyin` deployment user:

```bash
sudo ./deploy/install-maintenance.sh
sudo -n /usr/local/sbin/sub2api-prompt-stack-maintain
```

The maintenance check verifies both systemd services and local health
endpoints, recorder dedup counter invariants, SQLite integrity, the configured
storage cap, free disk space, and viewer aggregate invariants. It writes a
small maintenance canary through the recorder, then reads that exact durable
record through the viewer. It restarts an unhealthy service and can restore its
last-known-good binary. The canary is permanently deleted after it is verified,
and an authenticated list query confirms that the exact record ID is absent. If
a later check fails after the canary has been created, the exit handler still
removes it, falling back to the loopback admin listener when the viewer route is
unavailable.

The project installs no timer or cron entry. These helpers run only when an
operator invokes them.

The installer also places a root-only legacy replica purge helper. With both
services stopped, it reimports every old compressed archive into a temporary
database and verifies every still-retained record and occurrence against the
active database. It securely removes the temporary verification database and
old archives before clearing the replica marker. If an unknown work database
or a failed-migration SQLite/WAL copy exists, the helper refuses to purge or
clear protection because that database may contain unique online requests.
The comparison also fails closed if retention or the 80 GiB budget has already
removed an archive occurrence from the active database; run this one-time purge
promptly after migration rather than weakening the coverage proof:

```bash
sudo CONFIRM_PURGE_LEGACY_PROMPTS=YES \
  /usr/local/sbin/sub2api-prompt-purge-legacy-archives
```

For an intentional binary redeploy, stage one or both static binaries at the
fixed paths below and run the second helper:

```text
/var/tmp/sub2api-prompt-maintenance/sub2api-prompt-recorder
/var/tmp/sub2api-prompt-maintenance/sub2api-prompt-history-viewer
```

The redeploy helper first copies the staged file into the root-owned
`/opt/sub2api-prompt-stack/work` directory, validates the ELF and its hash, runs
`--self-test` as the matching service account, checks HTTP health after restart,
and rolls back a failed candidate.

## Legacy migration

`prompt-log-migrate` streams legacy `.jsonl.zst` files in bounded batches,
deduplicates them into a new database, and performs an SQLite integrity check
plus per-prompt decompression, size, rune-count, SHA-256, dedup-key, occurrence,
and aggregate-counter verification:

```bash
prompt-log-migrate import \
  --source-dir /var/lib/sub2api-prompt-recorder/logs \
  --target /var/lib/sub2api-prompt-recorder/prompt-history.sqlite3.new
prompt-log-migrate verify \
  --target /var/lib/sub2api-prompt-recorder/prompt-history.sqlite3.new
```

`deploy/migrate-dedup.sh` performs the first production migration with both
services stopped, preserves the old binaries/configuration and zstd logs,
installs the database atomically, verifies an exact duplicate through both HTTP
services, deletes its deployment canary offline while both services are
stopped, and restores the previous stack on any failure. The replica marker is
created before the new network services start, so per-record deletion remains
blocked until the explicit purge helper above succeeds. This preserves a
rollback window without allowing a false permanent-deletion result.

## Sub2API prompt-audit configuration

Use the recorder as an OpenAI-compatible prompt-audit node:

```text
Base URL: http://host:58800
Model: prompt-recorder-safe
Mode: async_audit
Blocking: disabled
Store pass events: disabled
Input limit: 100000
```

The recorder also supports the risk-control Observe-mode `/v1/moderations`
contract when minimizing Sub2API-side database writes is more important than
capturing prompts longer than 12,000 characters.
