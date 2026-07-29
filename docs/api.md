# API Reference

## Conventions

- Recorder public APIs use `Authorization: Bearer <AUTH_TOKEN>`.
- Recorder admin APIs use `Authorization: Bearer <ADMIN_TOKEN>` and are served
  only by the dedicated LAN/admin listener. They are absent from the ingestion
  listener and must not be published through public NAT.
- Viewer APIs accept the signed browser session cookie or HTTP Basic
  authentication with the viewer username and password.
- JSON responses use UTF-8. Successful deletion responses are not cacheable.
- Record IDs are 32 lowercase hexadecimal characters.

## Recorder Public API

### `GET /healthz`

No authentication. Returns HTTP 200 while the writer is healthy:

```json
{"status":"ok","model":"prompt-recorder-safe"}
```

Writer failure returns HTTP 503 with `status` set to `storage_error`.

### `GET /v1/models`

Returns the configured safe model in an OpenAI-compatible list.

### `POST /v1/chat/completions`

Accepts an OpenAI-style `model` and `messages` body. The prompt is committed
before the response:

```json
{
  "model": "upstream-model",
  "messages": [
    {"role": "user", "content": "example prompt"}
  ]
}
```

The response always contains the safe text and an audit summary:

```json
{
  "audit": {
    "duplicate": false,
    "occurrence_count": 1
  },
  "choices": [
    {
      "message": {
        "role": "assistant",
        "content": "Safety: Safe\nCategories: None"
      }
    }
  ]
}
```

Exact retries return the original stable record ID and increment the occurrence
count.

### `POST /v1/moderations`

Accepts an OpenAI-style `model` and `input`. The response always contains
`flagged: false` and includes the same audit summary.

### `GET /stats`

Returns writer lifetime counters, queue pressure, durable count, current
database footprint, and the latest writer error.

## Recorder Admin API

These routes are absent from the public listener.

### `DELETE /admin/records/{id}`

Permanently deletes one record and all retained occurrences. Success is HTTP
204 with no body.

### `POST /admin/records/bulk-delete`

Permanently deletes a frozen set of up to 100,000 records:

```json
{
  "record_ids": [
    "0123456789abcdef0123456789abcdef",
    "fedcba9876543210fedcba9876543210"
  ]
}
```

Success is HTTP 200:

```json
{
  "deleted_records": 2,
  "deleted_occurrences": 9,
  "deleted_sources": 1
}
```

Duplicate IDs are collapsed by the store. Missing IDs are harmless and are not
included in `deleted_records`.

Admin deletion errors:

| Status | Meaning |
| --- | --- |
| 400 | Invalid ID or empty/oversized set |
| 401 | Missing or incorrect admin token |
| 409 | Legacy prompt replicas still exist |
| 504 | Secure deletion exceeded its deadline |
| 503 | Writer or storage failure |

## Viewer API

### `GET /healthz`

No authentication. Returns HTTP 200 only when the database overview can be
read.

### `GET /api/overview`

Returns unique records, retained requests, merged duplicate count, database
bytes, and oldest/newest retained timestamps.

### `GET /api/records`

Query parameters:

| Parameter | Meaning |
| --- | --- |
| `limit` | Page size up to configured `MAX_PAGE_SIZE` |
| `cursor` | Opaque next-page cursor |
| `q` | Case-insensitive full-text search, maximum 256 bytes |
| `model` | Exact model filter |
| `kind` | Exact request-kind filter |
| `from` | RFC 3339 lower bound on latest occurrence |
| `to` | RFC 3339 upper bound on latest occurrence |

Search covers the full decompressed prompt plus record ID, model, request kind,
prompt hash, latest source IP, and latest user agent.

A successful first page with non-empty `q` adds:

```json
{
  "search_receipt": "<signed receipt>",
  "search_receipt_expires_at": "2026-07-26T00:15:00Z"
}
```

No receipt is issued for an empty search or a cursor page.

### `GET /api/records/{id}`

Returns the complete decompressed prompt and aggregate metadata.

### `GET /api/records/{id}/occurrences`

Returns a newest-first occurrence timeline. Supports `limit` and an opaque
`cursor`.

### `DELETE /api/records/{id}`

Proxies one permanent deletion to the recorder admin listener over the local
loopback path. Success is HTTP 204.

## Search-Result Deletion

### 1. Prepare

`POST /api/search-deletions`

```json
{
  "search_receipt": "<receipt from GET /api/records?q=...>"
}
```

The viewer validates the receipt, scans every match in one read transaction,
and returns a five-minute plan:

```json
{
  "plan_token": "<single-use random token>",
  "record_count": 17,
  "occurrence_count": 83,
  "search": "exact query",
  "expires_at": "2026-07-26T00:05:00Z"
}
```

If the snapshot has no matches, both counts are zero and `plan_token` is
omitted.

### 2. Confirm

`DELETE /api/search-deletions/{plan_token}`

Success returns the recorder's actual deletion counts:

```json
{
  "deleted_records": 17,
  "deleted_occurrences": 83,
  "deleted_sources": 4
}
```

Search deletion errors:

| Status | Meaning |
| --- | --- |
| 400 | Receipt or plan contents are invalid |
| 401 | Viewer authentication is missing or expired |
| 404 | Plan is unknown or was already consumed |
| 409 | Plan is already running or legacy replicas block deletion |
| 410 | Receipt or plan expired |
| 413 | Request or result set exceeds its fixed limit |
| 429 | All in-memory plan slots are actively executing |
| 504 | Snapshot preparation or deletion timed out |
| 503 | Reader, recorder, or storage is unavailable |

Receipts and plans are opaque. Clients must not decode, edit, persist, or
reconstruct them.
