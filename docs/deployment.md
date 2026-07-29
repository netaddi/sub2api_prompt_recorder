# Deployment

## Supported Topology

The supplied deployment targets a systemd-based Debian AMD64 host:

| Listener | Default bind | Exposure |
| --- | --- | --- |
| Recorder ingestion | `0.0.0.0:58800` | Sub2API or a trusted network |
| History viewer | `0.0.0.0:8801` (`tcp4`) | LAN/operator networks; plaintext HTTP |
| Recorder admin | `0.0.0.0:8802` (`tcp4`) | Trusted LAN; bearer-authenticated |

The recorder and viewer use the same SQLite database but different Unix users.
Only `prompt-recorder` can write it.

## Prerequisites

Build host:

- Go 1.24 or newer
- `file`, `find`, `install`, `mktemp`, `sha256sum`, and a POSIX shell

Debian target:

- x86-64 Linux with systemd
- `curl`, `file`, `openssl`, `python3`, `sudo`/`visudo`, `util-linux`
  (`flock`, `runuser`), `sha256sum`, and standard GNU tools
- a deployment account with root or the installed narrow sudo policy
- enough free space for the configured 80 GiB application cap

Do not place secrets in this repository or in the release directory.

## Build A Release

Run tests first, then produce a complete static release:

```sh
go test ./...
go test -race ./...
go vet ./...
./deploy/build-release.sh
```

The default output is `dist/release/`. It contains static Linux AMD64
binaries, installers, service units, environment examples, maintenance
helpers, documentation, `SOURCE-SHA256SUMS`, `BUILD-INFO`, and `SHA256SUMS`.

Verify before transfer:

```sh
cd dist/release
sha256sum -c SHA256SUMS
file sub2api-prompt-recorder sub2api-prompt-history-viewer
./sub2api-prompt-recorder --self-test
./sub2api-prompt-history-viewer --self-test
```

The binaries are Linux executables, so run their self-tests on the target if
the build host is not Linux.

## First Installation

Copy the release to the target. From its directory:

```sh
sudo AUTH_TOKEN="$(openssl rand -hex 32)" \
  ./install.sh ./sub2api-prompt-recorder

sudo VIEWER_PASSWORD='replace-with-at-least-12-characters' \
  ./install-viewer.sh ./sub2api-prompt-history-viewer

sudo ./install-maintenance.sh
```

The installers:

- create `prompt-recorder` and `prompt-viewer` system users;
- create `/var/lib/sub2api-prompt-recorder` with group-readable state;
- install binaries under `/usr/local/bin`;
- install root-only environment files under `/etc`;
- install and enable both systemd units;
- generate independent admin and session secrets when not supplied;
- reject a non-static, non-AMD64, or wrong-contract binary;
- refuse to overwrite an existing installation.

The viewer installer reads the recorder admin token from the recorder's
root-only environment file when `RECORDER_ADMIN_TOKEN` is omitted.

## Configuration

Recorder environment: `/etc/sub2api-prompt-recorder.env`

| Variable | Production default | Notes |
| --- | --- | --- |
| `LISTEN_ADDR` | `0.0.0.0:58800` | Public ingestion listener |
| `ADMIN_LISTEN_ADDR` | `0.0.0.0:8802` | IPv4 LAN/wildcard; never public NAT |
| `DB_PATH` | `/var/lib/sub2api-prompt-recorder/prompt-history.sqlite3` | SQLite main file |
| `LEGACY_ARCHIVE_DIR` | `/var/lib/sub2api-prompt-recorder/logs` | Old compressed logs |
| `LEGACY_REPLICA_MARKER` | `/etc/sub2api-prompt-replicas-present` | Deletion safety guard |
| `AUTH_TOKEN` | generated | Sub2API ingestion bearer token |
| `ADMIN_TOKEN` | generated separately | LAN admin deletion bearer token |
| `RETENTION_DAYS` | `90` | Occurrence retention |
| `MAX_TOTAL_BYTES` | `85899345920` | 80 GiB across DB/WAL/SHM |
| `ZSTD_LEVEL` | `3` | Prompt compression level |
| `SHUTDOWN_TIMEOUT` | `150s` | Allows an accepted secure deletion to finish |
| `TRUST_PROXY_HEADERS` | `false` | Enable only behind a trusted proxy |

Viewer environment: `/etc/sub2api-prompt-history-viewer.env`

| Variable | Production default | Notes |
| --- | --- | --- |
| `LISTEN_ADDR` | `0.0.0.0:8801` | History UI |
| `DB_PATH` | same as recorder | Read-only access |
| `VIEWER_USERNAME` | `admin` | Single viewer account |
| `VIEWER_PASSWORD` | operator supplied | At least 12 characters |
| `VIEWER_SESSION_KEY` | generated | Signs sessions and search receipts |
| `VIEWER_REMEMBER_DAYS` | `90` | Optional remembered login |
| `MAX_CONCURRENT_READS` | `4` | Decompression concurrency |
| `SEARCH_CANDIDATE_SIZE` | `256` | Full-text scan batch |
| `QUERY_TIMEOUT` | `20s` | Normal history query limit |
| `DELETE_TIMEOUT` | `2m` | Preview and deletion limit |
| `SHUTDOWN_TIMEOUT` | `150s` | Graceful HTTP shutdown window |
| `RECORDER_ADMIN_URL` | `http://127.0.0.1:8802` | Must be loopback HTTP |
| `RECORDER_ADMIN_TOKEN` | copied from recorder | Root-only, never sent to browser |

After a manual environment edit:

```sh
sudo systemctl restart sub2api-prompt-recorder
sudo systemctl restart sub2api-prompt-history-viewer
```

## Network Policy

- Permit `58800/tcp` only from Sub2API or the required upstream.
- Permit `8801/tcp` only from the LAN or explicit operator networks.
- Permit `8802/tcp` only from the LAN or explicit admin clients.
- Both listeners reject public IPv4 and IPv6 bind addresses. Wildcard means
  IPv4 only; it does not open the host's global IPv6 address.
- The supplied service is HTTP-only. Viewer credentials, cookies, and prompt
  bodies are plaintext on the network. Put a trusted TLS reverse proxy in
  front if traffic crosses an untrusted network.
- Do not publish `8801/tcp` or `8802/tcp` through a public NAT rule.

## Verification

On the target:

```sh
systemctl is-active sub2api-prompt-recorder
systemctl is-active sub2api-prompt-history-viewer
ss -ltn '( sport = :58800 or sport = :8801 or sport = :8802 )'
curl -fsS http://127.0.0.1:58800/healthz
curl -fsS http://127.0.0.1:8801/healthz
sudo -n /usr/local/sbin/sub2api-prompt-stack-maintain
```

Expected listeners are public/trusted-ingestion `58800`, LAN viewer `8801`, and
LAN admin `8802`. A request to `/admin/records/...` on port 58800 must return
404.

Verify the Sub2API audit configuration with a unique canary prompt. Confirm it
appears in the viewer, search for the exact canary, prepare a search-result
deletion, confirm the displayed counts, delete it, and search again to confirm
zero results. Never use a broad production search as a deployment canary.

## Upgrades

Build and transfer a matching release. Stage one or both binaries:

```text
/var/tmp/sub2api-prompt-maintenance/sub2api-prompt-recorder
/var/tmp/sub2api-prompt-maintenance/sub2api-prompt-history-viewer
```

Then run:

```sh
sudo -n /usr/local/sbin/sub2api-prompt-stack-redeploy
```

The helper holds a stack-wide lock, validates the ELF and contract, saves a
last-known-good binary, installs the candidate atomically, restarts the service,
checks health, and rolls back a failed candidate. Staging only one binary
upgrades only that service, but contract changes that span recorder and viewer
must stage both.

## Legacy Migration

For a pre-SQLite deployment:

```sh
./migrate-dedup.sh
```

The migration stops both services, imports every legacy archive, verifies
record hashes and aggregate counts, installs the database atomically, and
creates the replica marker. Permanent deletion remains blocked while rollback
copies exist.

After the new stack and database have been verified:

```sh
sudo CONFIRM_PURGE_LEGACY_PROMPTS=YES \
  /usr/local/sbin/sub2api-prompt-purge-legacy-archives
```

The purge reimports archives into a temporary database and proves exact
retained-record, occurrence, and source coverage before securely removing old
copies and the marker. It fails closed on unknown databases or incomplete
coverage.

## Rollback

The redeploy helper automatically restores the last-known-good binary when
health checks fail. Manual rollback should use the same helper and a previously
verified binary rather than replacing a running executable directly.

Database schema changes are forward-only. Before a schema-changing release,
stop both services and create an explicitly tracked rollback copy. While any
copy containing prompts exists, create the configured replica marker so the UI
cannot claim permanent deletion. Remove the copy only through a documented,
verified purge.

## Scheduled Work

No timer or cron entry is installed. `sub2api-prompt-stack-maintain` is a
manual diagnostic and repair command. Scheduling it requires a separate,
explicit operator decision.
