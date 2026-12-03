# Ingest and durability

`POST /v1/query` is read-only. Rows are written through the governed ingest doors, which the SDK
wraps in `IngestClient`, `ObjectClient`, `Namespace.Write` and `Client.Commit`. The important
question for each call is what its acknowledgement promises.

The server-side contract is in the [ingestion guide](https://relatadb.dev/docs/guides/ingestion).
This page shows the SDK calls for it.

## Which door does what

| SDK call | Route | Acknowledgement |
|---|---|---|
| `IngestClient.Bulk(ctx, type, rows, nil)` | `POST /v1/ingest` (NDJSON) | **Queued.** Rows validated and admitted to an in-process queue; returns `task_id`. Not yet in the WAL |
| `Bulk(..., &BulkOptions{Durability: "sync"})` | `POST /v1/ingest` + `X-Relata-Durability: sync` | Held until the rows are written and fsynced (up to 30 s on the server) |
| `Bulk(..., &BulkOptions{IdempotencyKey: ...})` (or `OnConflict`, `SourceCheckpoint`, `Contract`, `MediaWorkClaim`) | `POST /v1/ingest/bulk` | Synchronous: the rows are written before the response |
| `IngestClient.BulkCSV`, `IngestIter`, `IngestCDR` | `POST /v1/ingest` | Queued |
| `ObjectClient.Upsert(ctx, type, id, fields, nil)` | `POST /v1/ingest` | Queued |
| `ObjectClient.BatchUpsert(ctx, type, rows, nil)` | `POST /v1/ingest` | Queued (unlike the Python and TypeScript helpers, which use `/v1/ingest/bulk`) |
| `ObjectClient.Upsert` with `UpsertOptions.ExpectedVersion` or `IfAbsent` | `PUT /v1/objects/{type}/{id}` | Atomic, durable before it returns, returns the new `version` |
| `Client.Commit` / `ObjectClient.Commit` | `POST /v1/commit` | Up to 64 operations, all or nothing, one durable record |
| `IngestClient.IngestAuto`, `client.Namespace(name).Write` | `POST /v1/ingest/auto` | Schemaless: creates the type with inferred fields if missing |
| `Client.IngestDocument(ctx, objects, purpose)` | `POST /v1/ingest/bulk` (`queued: true`) | Queued mixed-type rows (each row carries `_type`); poll `IngestDocumentStatus` |
| `Client.AppendEvent(ctx, req)` | `POST /v1/ingest/events` | One event on an `append_only` type, after a local WAL fsync |

The `Durability` option is sent on both doors, so `Durability: "sync"` on a plain `Bulk` is enough
for a durable write. If the server's wait expires the answer is `202` with `durability: "queued"`,
and nothing is promised.

## Queued ingest and task polling

```go
ingest := relata.NewIngestClient(client)
receipt, err := ingest.Bulk(ctx, "Person", []map[string]any{{"id": "p1", "name": "Alice"}}, nil)
if err != nil {
	log.Fatal(err)
}
if n, _ := receipt["rows_rejected"].(float64); n > 0 {
	fmt.Println(receipt["errors"]) // schema rejections do not return an error
}

taskID, _ := receipt["task_id"].(string)
task, err := client.IngestDocumentStatus(ctx, taskID)
for err == nil && task.Status == "pending" {
	time.Sleep(200 * time.Millisecond)
	task, err = client.IngestDocumentStatus(ctx, taskID)
}
if err != nil {
	log.Fatal(err)
}
fmt.Println(task.Status, task.RowsWritten, task.RowsDropped, task.DropReasons)
```

`IngestClient` methods return the receipt as `map[string]any` (JSON numbers decode as `float64`).
`Client.IngestDocumentStatus` reads `GET /v1/ingest/tasks/{task_id}` for any ingest task and
returns a typed `*relata.IngestDocumentTaskStatus`. `pending` is the only non-terminal state;
`complete`, `partial`, `failed`, `uncertain` and `incomplete` are terminal, and only rows counted
in `RowsWritten` are stored. `uncertain` does not mean complete. Fields the SDK does not model are
kept as raw JSON in `task.Extensions`.

**What the queued acknowledgement does not promise.** The rows are not in the WAL yet. A crash
after the response and before the writer reaches the batch loses it with no error. If losing a
batch matters, use the synchronous forms below, or re-submit a batch whose task does not reach
`complete` (stable ids or an idempotency key keep the re-submission from duplicating rows).

## Synchronous, durable, idempotent ingest

```go
receipt, err := ingest.Bulk(ctx, "Person", rows, &relata.BulkOptions{
	IdempotencyKey: "persons-2026-12-04-batch-17",
	Durability:     "sync",
})
```

- `IdempotencyKey` is sent as `Idempotency-Key` and routes the call to `/v1/ingest/bulk`. A retry
  with the same key and rows replays the recorded response without a second write; the same key
  with different rows is `409 idempotency-conflict` (`errors.Is(err, relata.ErrConflict)`).
- Every `/v1/ingest/bulk` request gets an automatic key when you pass none, and the SDK reuses it
  across its own retries (`MaxRetries`). Pass your own key to keep a re-send from writing twice
  across separate calls (for example after your process restarts).
- `OnConflict: "upsert" | "skip" | "error"` sets the conflict policy.
- `SourceCheckpoint: &relata.SourceCheckpoint{Source: ..., Position: ...}` advances a durable
  source checkpoint only after a successful synchronous write (requires `Durability: "sync"`);
  read it back with `relata.NewIngestControlClient(client).Checkpoint(ctx, source)`.
- `Contract: &relata.ContractRef{Dataset: ...}` validates against a data contract; invalid rows are
  quarantined (`IngestControlClient.ListQuarantine`).
- `DetectPacks` overrides SmartIngest detector packs for the call (`"none"` disables it).

## Atomic multi-object commits

```go
v17, v4 := int64(17), int64(4)
result, err := client.Commit(ctx, []relata.CommitOperation{
	{Op: "update", Type: "Account", ID: "a1", ExpectedVersion: &v17, Data: map[string]any{"balance": 90}},
	{Op: "update", Type: "Account", ID: "a2", ExpectedVersion: &v4, Data: map[string]any{"balance": 110}},
	{Op: "create", Type: "Transfer", ID: "t-8841", Data: map[string]any{"from": "a1", "to": "a2"}},
}, &relata.CommitOptions{IdempotencyKey: "order-8841"})
var re *relata.RelataError
if errors.Is(err, relata.ErrPreconditionFailed) && errors.As(err, &re) && re.FailedOperation != nil {
	log.Fatalf("lost the race at operation %d; nothing was written", *re.FailedOperation)
} else if err != nil {
	log.Fatal(err)
}
fmt.Println(result.CommitID, result.Operations, result.Replayed)
```

A replay with the same `IdempotencyKey` returns the original result with `Replayed` set. For a
single object, `ObjectClient.Upsert(..., &relata.UpsertOptions{ExpectedVersion: &v})` and
`ObjectClient.Delete(..., &relata.DeleteOptions{ExpectedVersion: &v})` are the conditional forms;
`ObjectClient.Get` returns the current `_version`.

## Waiting until a write is searchable

An acknowledgement does not mean the full-text, vector and graph indexes reflect the write yet.
A completed ingest task carries a freshness block, kept in `task.Extensions["freshness"]`, and
`FreshnessClient.Barrier` waits on its token:

```go
var fresh struct {
	Token string `json:"token"`
}
if raw, ok := task.Extensions["freshness"]; ok && json.Unmarshal(raw, &fresh) == nil && fresh.Token != "" {
	_, err := relata.NewFreshnessClient(client).Barrier(ctx, fresh.Token, &relata.FreshnessOptions{
		Indexes: []string{"lexical", "vector"},
		WaitMS:  2000,
	})
	if err != nil {
		log.Println("not yet visible:", err)
	}
}
```

A token that is not visible within `WaitMS` (at most 30000) returns the server's
`freshness-not-ready` problem as an error. To gate a single read instead, put
`relata.FreshnessHeaders(token, opts)` into the `Headers` of a client used for that read.
`FreshnessClient.Status(ctx)` reads `GET /v1/freshness/status`.

## Other ingest helpers

- `IngestClient.IngestIter(ctx, type, rowsCh, purpose, batchSize)` streams a channel in batches.
  It returns the number of rows sent, not rows written, and discards task ids.
- `IngestClient.BulkCSV(ctx, type, csvText, opts)` lets the server parse CSV.
- `OTLPTraces`, `OTLPLogs`, `OTLPMetrics`, `ImportSTIX` and `IngestCDR` accept those formats.
- `Client.UpsertTyped(ctx, type, pk, structValue)` marshals a Go struct and queues it on
  `/v1/ingest`.
- `ObjectClient.Get`, `Delete` and `DeleteWhere` read and remove single objects.
- `client.RegisterType(ctx, name, spec)` registers a type before ingest; unknown types are refused
  with 400.

## Examples

[`examples/ingest`](../examples/ingest/main.go) ·
[`examples/document_ingest`](../examples/document_ingest/main.go) ·
[`examples/cdr_ingest`](../examples/cdr_ingest/main.go)
