# Design

## Goals

Sub2API Prompt Recorder is a small, durable prompt audit sink. It accepts the
OpenAI-compatible requests used by Sub2API, records prompt material, and always
returns a safe result. Its primary goals are:

- acknowledge a request only after its prompt is durably committed;
- store one compressed prompt body for exact retries;
- retain a compact, ordered occurrence history for every request;
- keep ingestion, browsing, and destructive access in separate trust zones;
- support permanent deletion from every service-managed SQLite file;
- bound memory, queue, query, WAL, retention, and total disk usage.

It is not a content classifier, a multi-user authorization system, a backup
system, or a forensic secure-erase tool for storage hardware and external VM
snapshots.

## Components And Trust Boundaries

```mermaid
flowchart LR
    S["Sub2API async audit"] -->|"Bearer token, HTTP :58800"| R["Prompt recorder"]
    B["Authenticated browser"] -->|"HTTP :8801"| V["History viewer"]
    V -->|"Read-only SQLite"| D[("SQLite database")]
    R -->|"Single writer"| D
    V -->|"Admin bearer, loopback :8802"| A["Recorder LAN admin listener"]
    O["Trusted LAN admin client"] -->|"Admin bearer, HTTP :8802"| A
    A --> R
```

- Port `58800` is the public ingestion listener. It does not register any
  deletion route.
- Port `8801` is the password-protected, LAN-only history viewer.
- Port `8802` is the recorder admin listener. It may bind IPv4 wildcard,
  loopback, or an RFC1918 private address, but the deployment must restrict it
  to trusted LAN clients and must not publish it through NAT.
- Ports `8801` and `8802` use `tcp4` listeners and reject IPv6 or public IPv4
  bind addresses. This prevents direct exposure through a host's global IPv6
  address; IPv4 NAT and firewall policy remain deployment responsibilities.
- The recorder is the only process with write permission to the state
  directory. The viewer joins the recorder group but receives read-only
  filesystem access through systemd.
- The ingestion token, recorder admin token, viewer password, and viewer
  session key are independent secrets. The browser never receives either
  recorder bearer token.

## Ingestion And Deduplication

The recorder extracts the prompt and computes a SHA-256 deduplication key over
length-prefixed request kind, model, and content digest values. Simple
single-user text messages retain compatibility with the legacy prompt digest.
Structured chat and moderation inputs use canonical JSON-derived digests so
role changes or non-text content cannot collapse into the same record.

One ordered writer owns the SQLite connection:

1. HTTP handlers validate and normalize entries.
2. A queue bounded by entry count and bytes applies backpressure.
3. The writer group-commits accepted entries with `synchronous=FULL`.
4. A new dedup key stores a Zstandard-compressed prompt body in `records`.
5. A retry updates aggregate metadata and appends only an `occurrences` row.
6. The HTTP success response is written after the transaction commits.

The queue never silently drops an accepted prompt. A fatal writer error stops
the process so systemd can restart it.

## Data Model

The normalized schema has three data tables:

| Table | Purpose |
| --- | --- |
| `records` | One compressed prompt per dedup key, aggregate counts, hashes, model, kind, and first/latest metadata |
| `occurrences` | One compact timestamp and source reference per retained request, keyed by record and occurrence number |
| `sources` | Deduplicated remote IP and user-agent pairs |

`occurrences.record_pk` references `records.record_pk` with `ON DELETE
CASCADE`. Source rows are removed when no retained occurrence references them.
Authorization headers are never stored.

## Reader Consistency

The viewer opens the database read-only and limits concurrent reads and
decompression. Normal history pagination uses a stable `(last_seen_ns,
dedup_key)` cursor.

Preparing a bulk deletion is stricter: the reader starts one read-only SQLite
transaction and scans every candidate inside that transaction. The resulting
record ID set and occurrence count therefore come from one database snapshot,
even while ingestion continues.

## Permanent Deletion

SQLite is configured with `secure_delete=ON`, WAL mode, incremental auto-vacuum,
foreign keys, and full synchronous commits. A database created by an older
build is fully vacuumed once before it receives the secure-deletion baseline
marker.

Single-record and bulk deletion share the same writer path:

1. reject deletion if a legacy archive or replica marker exists;
2. stop new append admission and flush already accepted appends;
3. delete all selected records in one SQLite transaction;
4. issue indexed ID batches of 500 records without a temporary table;
5. cascade every occurrence and remove every newly orphaned source;
6. commit, clear the source cache, reclaim free pages, and truncate the WAL;
7. return success only after the WAL checkpoint is no longer pinned.

No tombstone is written. A later request with the same prompt creates a new
record. Application-level deletion covers the main database, WAL, SHM, and
managed legacy archives. SSD wear-leveling, hypervisor snapshots, filesystem
snapshots, and copies outside the configured paths are outside the process's
control.

## Search-Result Deletion Protocol

Bulk deletion is deliberately a two-stage server-side workflow. The browser
cannot submit an arbitrary query or list of IDs directly.

1. `GET /api/records?q=...` runs a non-empty full-text search.
2. A successful first page receives a 15-minute HMAC-signed search receipt.
   The receipt binds the exact text, model, kind, and time filters. It contains
   a random nonce and is signed with a domain-separated viewer session key.
3. `POST /api/search-deletions` accepts only that receipt. The server validates
   its signature and expiration, scans one SQLite snapshot, and stores the
   exact matching ID set in a short-lived in-memory plan.
4. The response reports the exact record and occurrence counts. The UI shows a
   second confirmation dialog.
5. `DELETE /api/search-deletions/{plan_token}` claims the five-minute,
   single-use plan and forwards its frozen ID set over loopback.
6. The recorder deletes the set in one transaction and returns physical
   deletion counts.

An empty search never receives a usable control. Editing the search or filter
invalidates the browser state. Invalid, altered, expired, concurrent, and
replayed plans are rejected by the server.

The plan is a snapshot, not a standing rule. A new unique matching prompt that
arrives after plan creation is not deleted. A new duplicate appended to an ID
already in the plan is deleted with that record. A new search is required for
another deletion.

## Limits

| Limit | Default or fixed value | Reason |
| --- | --- | --- |
| Ingestion body | `MAX_BODY_BYTES`, default 2 MiB | Bound request memory |
| Readable prompt | `MAX_RECORD_BYTES`, default 4 MiB | Bound decompression |
| Search candidate batch | `SEARCH_CANDIDATE_SIZE`, default 256 | Bound scan memory |
| Concurrent viewer reads | `MAX_CONCURRENT_READS`, default 4 | Bound CPU and file descriptors |
| Bulk deletion | 100,000 unique records | Bound plan memory and admin request size |
| Search receipt | 15 minutes | Require a recent completed search |
| Deletion plan | 5 minutes | Keep confirmation close to its snapshot |
| Active plans | 16, with oldest idle plan eviction | Bound process memory |
| Delete operation | `DELETE_TIMEOUT`, default 2 minutes | Bound blocked ingestion |
| Retention | `RETENTION_DAYS`, default 90 days | Bound history age |
| SQLite footprint | `MAX_TOTAL_BYTES`, default 80 GiB | Bound local storage |

## Failure And Restart Semantics

- A viewer restart invalidates all in-memory deletion plans.
- Rotating the viewer session key invalidates browser sessions and signed
  search receipts.
- A failed or canceled deletion plan remains retryable unless the recorder
  already completed it. Repeating the frozen ID set is idempotent.
- The writer serializes deletion with append transactions. It can finish an
  accepted deletion after an HTTP client disconnects.
- Application shutdown allows 150 seconds and systemd allows 180 seconds, so
  the 115-second secure-delete deadline can complete before process teardown.
- The legacy replica marker fails closed: deletion stays unavailable until
  every rollback copy is verified and securely purged.
- No periodic job is installed by this project. Maintenance and redeploy
  helpers run only when an operator invokes them.

## Rejected Alternatives

- Direct `DELETE ... WHERE search_query`: rejected because compressed prompt
  matching cannot be expressed safely in SQL and confirmation counts could
  drift.
- Client-supplied record IDs: rejected because browser state could be altered
  and large ID lists would expose internal authority to the client.
- SQLite temporary tables for the deletion set: rejected to avoid depending on
  temporary-database storage and erasure behavior.
- One deletion transaction per record: rejected because repeated WAL
  checkpoints and vacuums perform poorly and create partial-result semantics.
