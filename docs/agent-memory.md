# Agent memory

`Memory` is a small, Mem0-style surface over the governed `/v1/memory/*` routes. Every memory
write and recall is recorded with a purpose. `relata.NewMemory` returns `relata.ErrPurposeRequired`
for an empty purpose (the server does not require one; see #7179).

```go
mem, err := relata.NewMemory("http://localhost:9090", "agent-notes", &relata.MemoryOptions{
	BearerToken: os.Getenv("RELATA_API_KEY"),
	SessionID:   "chat-42", // default session for Add/AddBatch/Search/Episodes
})
if err != nil {
	log.Fatal(err)
}

id, err := mem.Add(ctx, "Alice prefers dark mode", relata.WithConfidence(0.9))
hits, err := mem.Search(ctx, "ui preferences", relata.WithTopK(3))
for _, h := range hits {
	fmt.Println(h["id"], h["content"], h["score"])
}
_, err = mem.Forget(ctx, id)
```

`Memory` is built from a URL, not from a `*relata.Client`: it owns its own transport.
`MemoryOptions` takes `BearerToken`, `SessionID`, `Timeout`, `HTTPClient` and `Headers` only, so
the cleartext guard applies without an opt-out (use `https://` or a loopback URL) and there are no
retries. Leave `MemoryOptions.Tenant` empty on 3.0.

> **Recall without an embedder is lexical.** Without `RELATA_EMBED_URL` on the server, recall
> ranks by token overlap, not meaning; the result's `embedding.mode` is `lexical-fallback` and the
> SDK logs a warning through `log/slog`. See [Search](search.md#the-lexical-fallback).

## Store

| Method | What it does |
|---|---|
| `Add(ctx, content, opts...)` | Store one memory; returns its id. `WithConfidence(f)`, `WithMemoryClass("episodic" \| "semantic" \| "procedural")` (default `semantic`), `WithSessionID(id)` |
| `AddBatch(ctx, items, opts...)` | Store many (`[]any` of strings or maps with `content` and optional `confidence`, `memory_class`, `session_id`, `purpose`); returns ids in order, `""` for an item that failed validation |
| `Update(ctx, id, content)` | Supersede a memory; returns the new id |
| `Associate(ctx, sourceID, targetID, relation)` / `AssociateBatch(ctx, items)` | Link memories with a typed relation |
| `Summarise(ctx, sourceIDs, opts...)` | Produce a summary memory from sources (`WithSummaryContent(s)` supplies the text) |
| `Review(ctx, id, "approve" \| "reject", reason)` | Approve or reject a pending memory (memory from an `external:` origin is hidden from recall until reviewed) |

## Recall

```go
hits, err := mem.Search(ctx, "ui preferences",
	relata.WithTopK(5),
	relata.WithMinConfidence(0.5),     // CONFIDENCE
	relata.WithBudgetTokens(200),      // BUDGET: bound the tokens one recall can return
	relata.WithRecencyHalfLife(86400), // RECENCY, in seconds
)

detailed, err := mem.SearchDetailed(ctx, "ui preferences", relata.WithBudgetTokens(200))
fmt.Println(len(detailed.Rows), detailed.RecallCostTokens, detailed.Cancelled, detailed.Embedding)

stream, err := mem.SearchStream(ctx, "ui preferences") // raw text/event-stream body
if err == nil {
	defer stream.Close()
	// each "data:" frame is JSON with "type": meta | memory | done | error
}
```

`Search` returns ranked rows (`[]map[string]any`) with `id`, `content`, `confidence`, `score` and
`memory_class`. It ranks by confidence, recency and relevance and also takes `WithSessionID`,
`WithAsOf(ts)` (bi-temporal), `WithStabilityDays(d)` and `WithCancelThreshold(t)`.
`SearchDetailed` returns a `relata.RecallResult` with the same rows plus the cost, cancellation
and embedding fields. `SearchStream` returns an `io.ReadCloser`; parse the SSE frames yourself.

## Inspect and retract

- `Get(ctx, id)` returns one memory, or nil when it does not exist.
- `Episodes(ctx, opts...)` lists episodes (`WithSessionID`, `WithAsOf`).
- `Justify(ctx, id)` returns the provenance chain; `Resolve(ctx, id)` follows supersession to the
  current head.
- `Forget(ctx, id)` schedules a governed retention retract. It is not a hard delete; it returns
  the policy decision (`memory_item_id`, `policy`, `forget_at_ns`).

## Procedures

Versioned agent procedures:

```go
mem.RememberProcedure(ctx, "agent-1", "onboarding", "Greet, then verify identity")
mem.RecallProcedure(ctx, "agent-1", &relata.RecallProcedureOptions{Name: "onboarding"})
mem.RecallProcedure(ctx, "agent-1", &relata.RecallProcedureOptions{AllVersions: true, Limit: 10})
```

## Pronoun resolution

`relata.NewCorefResolver(mem)` keeps a session-scoped subject so a follow-up like "what does she
prefer?" can be rewritten against the last subject before recall (`RememberSubject`, `Resolve`).

## Server reference

See [agent memory](https://relatadb.dev/docs/reference/agent-memory). The same verbs are also
callable as MCP tools through `McpClient` (`Remember`, `Recall`, `Forget`, ...); see
[Adapters](adapters.md).

## Example

[`examples/memory_quickstart`](../examples/memory_quickstart/main.go)
