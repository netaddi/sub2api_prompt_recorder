# Operations

## Service Inventory

| Item | Path or command |
| --- | --- |
| Recorder unit | `sub2api-prompt-recorder.service` |
| Viewer unit | `sub2api-prompt-history-viewer.service` |
| Recorder binary | `/usr/local/bin/sub2api-prompt-recorder` |
| Viewer binary | `/usr/local/bin/sub2api-prompt-history-viewer` |
| Recorder environment | `/etc/sub2api-prompt-recorder.env` |
| Viewer environment | `/etc/sub2api-prompt-history-viewer.env` |
| SQLite database | `/var/lib/sub2api-prompt-recorder/prompt-history.sqlite3` |
| Legacy archive directory | `/var/lib/sub2api-prompt-recorder/logs` |
| Maintenance helper | `/usr/local/sbin/sub2api-prompt-stack-maintain` |
| Redeploy helper | `/usr/local/sbin/sub2api-prompt-stack-redeploy` |
| Password rotation | `/usr/local/sbin/sub2api-prompt-viewer-rotate-password` |

## Routine Health Check

```sh
systemctl is-active sub2api-prompt-recorder
systemctl is-active sub2api-prompt-history-viewer
systemctl --no-pager --full status sub2api-prompt-recorder
systemctl --no-pager --full status sub2api-prompt-history-viewer
curl -fsS http://127.0.0.1:58800/healthz
curl -fsS http://127.0.0.1:58801/healthz
ss -ltn '( sport = :58800 or sport = :58801 or sport = :58802 )'
df -h /var/lib/sub2api-prompt-recorder
du -sh /var/lib/sub2api-prompt-recorder
```

Run the deeper check manually:

```sh
sudo -n /usr/local/sbin/sub2api-prompt-stack-maintain
```

It validates services, health endpoints, database integrity and foreign keys,
storage limits, disk space, dedup counters, viewer aggregates, and a
write/read/delete canary. It can restart an unhealthy service and restore a
last-known-good binary.

No recurring timer is installed.

## Start, Stop, And Restart

Restart the writer before the viewer when both need a restart:

```sh
sudo systemctl restart sub2api-prompt-recorder
sudo systemctl restart sub2api-prompt-history-viewer
```

Stop in the opposite order for offline database work:

```sh
sudo systemctl stop sub2api-prompt-history-viewer
sudo systemctl stop sub2api-prompt-recorder
```

Start:

```sh
sudo systemctl start sub2api-prompt-recorder
sudo systemctl start sub2api-prompt-history-viewer
```

Both units are enabled for boot. Verify with:

```sh
systemctl is-enabled sub2api-prompt-recorder
systemctl is-enabled sub2api-prompt-history-viewer
```

Normal stop/restart can wait up to three minutes. This is intentional: an
accepted deletion is allowed to commit and truncate its WAL before systemd
terminates the process.

## Logs

```sh
journalctl -u sub2api-prompt-recorder --since -2h --no-pager
journalctl -u sub2api-prompt-history-viewer --since -2h --no-pager
journalctl -fu sub2api-prompt-recorder
```

Recorder logs contain state and errors, not prompt bodies or bearer tokens.
Viewer login diagnostics record lengths and character properties but never the
submitted password.

## Viewer Password

Rotate the password and invalidate every browser session:

```sh
sudo NEW_VIEWER_PASSWORD='at-least-12-characters' \
  /usr/local/sbin/sub2api-prompt-viewer-rotate-password
```

The helper also rotates the session key, restarts the viewer, verifies health,
and rolls back on failure.

## Permanent Deletion

Single record:

1. Open the record detail.
2. Select `Delete log`.
3. Confirm the record and occurrence count.

All results of a full-text search:

1. Enter a non-empty full-text query and submit it.
2. Wait for the result page; only then is `Delete all search results` enabled.
3. Select it to create a server-side snapshot.
4. Verify the exact unique-record and request counts in the dialog.
5. Confirm permanent deletion.
6. Search again. New matching requests received after the snapshot can appear.

Do not use a one-character or otherwise broad query without checking the
reported count. Empty searches and ordinary kind-only filters cannot be bulk
deleted.

Deletion returning HTTP 409 means a legacy archive, failed migration database,
or explicit replica marker still protects a prompt copy. Find and reconcile
that copy; do not bypass the guard.

## Capacity And Retention

The normal production policy is:

```text
RETENTION_DAYS=90
MAX_TOTAL_BYTES=85899345920
```

The byte limit includes the SQLite main file, WAL, and SHM. The writer reserves
worst-case transaction growth and returns 503 before exceeding the cap. Oldest
retained history is removed when required by age or size.

Useful checks:

```sh
sudo sed -n '/^RETENTION_DAYS=/p;/^MAX_TOTAL_BYTES=/p' \
  /etc/sub2api-prompt-recorder.env
find /var/lib/sub2api-prompt-recorder -maxdepth 1 -type f \
  -printf '%f %s bytes\n'
```

If ingestion returns 503:

1. Check recorder health and journal errors.
2. Check filesystem free space and DB/WAL sizes.
3. Check whether a long viewer query is pinning the WAL.
4. Run the maintenance helper.
5. Reduce retention or increase the cap only after confirming actual disk
   capacity.

## Upgrade And Rollback

Use a release produced by `deploy/build-release.sh`. Verify
`SHA256SUMS`, stage binaries under `/var/tmp/sub2api-prompt-maintenance`, and
run:

```sh
sudo -n /usr/local/sbin/sub2api-prompt-stack-redeploy
```

Do not overwrite `/usr/local/bin` while a service is running. The helper
serializes maintenance, validates contract versions, health-checks each
service, and rolls back bad binaries.

## Backup And Restore

Prompt copies conflict with the permanent-deletion guarantee. There is no
automatic backup job.

Before intentionally copying the database:

1. create `/etc/sub2api-prompt-replicas-present`;
2. stop the viewer and recorder;
3. checkpoint or copy the main DB together with any WAL/SHM sidecars;
4. record the copy's owner, path, creation time, and destruction procedure;
5. keep deletion disabled until every copy is reconciled and securely removed.

Never make an untracked VM snapshot or filesystem snapshot containing this
database while presenting deletion as permanent.

Restore only with both services stopped. Preserve ownership
`prompt-recorder:prompt-recorder`, mode `0640`, and the writer lock sidecar.
Run the migration verifier and maintenance helper before reopening ingestion.

## Incident Guide

### Recorder unhealthy

```sh
curl -i http://127.0.0.1:58800/healthz
journalctl -u sub2api-prompt-recorder -n 200 --no-pager
sudo systemctl restart sub2api-prompt-recorder
```

If it exits repeatedly, do not delete the database. Inspect configuration,
permissions, disk space, the writer lock, and SQLite integrity.

### Viewer unhealthy

```sh
curl -i http://127.0.0.1:58801/healthz
journalctl -u sub2api-prompt-history-viewer -n 200 --no-pager
sudo systemctl restart sub2api-prompt-history-viewer
```

A viewer failure does not stop ingestion. A recorder failure makes viewer
deletion unavailable but existing history may remain readable.

### Login rejected

- Confirm the current username from the root-only viewer environment.
- Use the password visibility control to detect input mistakes.
- Wait five minutes after repeated failures trigger rate limiting.
- Rotate the password with the helper instead of editing hashes or cookies.

### Deletion times out

- Do not assume it failed; the writer can finish after the browser disconnects.
- Refresh and search for the exact record or query again.
- Check for pinned WAL readers and recorder journal errors.
- Retrying a frozen record set is idempotent.

### Writer lock conflict

Only one writer may open the database. Stop any manually launched recorder or
migration process, then restart the systemd recorder. Never remove the lock
file to override a live lock.

## Recovery Verification

After any repair:

```sh
sudo -n /usr/local/sbin/sub2api-prompt-stack-maintain
curl -fsS http://127.0.0.1:58800/healthz
curl -fsS http://127.0.0.1:58801/healthz
systemctl is-active sub2api-prompt-recorder
systemctl is-active sub2api-prompt-history-viewer
```

Then send one uniquely named canary through the authenticated ingestion API,
verify it in the viewer, and delete only that exact canary.
