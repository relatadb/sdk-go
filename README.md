# Relata Go SDK

Go client for [Relata DB](https://relatadb.dev), the governed temporal data engine.

- **Module:** `github.com/relatadb/sdk-go/v3` · package `relata` · Go 1.25+ · standard library
  only, no third-party dependencies
- **Repo:** [github.com/relatadb/sdk-go](https://github.com/relatadb/sdk-go). Open issues and pull
  requests there.
- **API reference:** [pkg.go.dev/github.com/relatadb/sdk-go/v3/relata](https://pkg.go.dev/github.com/relatadb/sdk-go/v3/relata)
- **By:** [ZySec AI](https://zysec.ai) · hello@zysec.ai

**Server compatibility.** SDK 3.0.x calls the `/v1` routes of a Relata DB 3.0.x server. Keep the
SDK and the server on the same major.minor version; 2.x SDKs (module path `/v2`) call unversioned
routes and get 404 from a 3.0 server. See [compatibility](https://relatadb.dev/docs/compatibility).

## Quick start (5 minutes)

### 1. Start a server and create an API key

Follow the [quickstart](https://relatadb.dev/docs/quickstart) to run `relata serve`. Then create
an API key with the admin token and export it:

```bash
RELATA_ADMIN_TOKEN_FILE=$PWD/admin.token relata token create --description go-sdk
export RELATA_API_KEY=<the secret it printed; it is shown once>
```

On your own machine you can skip keys with the loopback-only open mode
(`RELATA_AUTH_MODE=none RELATA_OPEN_DEV_ALLOWED=true relata serve`).

Relata DB 3.0 is single-tenant, so you do not set a tenant.

### 2. Install

```bash
go get github.com/relatadb/sdk-go/v3
```

### 3. Connect, ingest, query

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/relatadb/sdk-go/v3/relata"
)

func main() {
	ctx := context.Background()

	// The SDK reads no environment variables: pass the key yourself.
	// RELATA_API_KEY is the name the relata CLI uses; "" works in open mode.
	client := relata.New("http://localhost:9090", &relata.ClientOptions{
		BearerToken:    os.Getenv("RELATA_API_KEY"),
		DefaultPurpose: "analytics",
	})
	defer client.Close()

	health, err := client.Health(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(health.Status) // "ok"

	// Writes go through the governed ingest door: /v1/query is read-only.
	ingest := relata.NewIngestClient(client)
	receipt, err := ingest.Bulk(ctx, "Person", []map[string]any{
		{"id": "p1", "name": "Alice", "email": "alice@example.com"},
		{"id": "p2", "name": "Bob", "email": "bob@example.com"},
	}, nil)
	if err != nil {
		log.Fatal(err)
	}

	// The default ingest is queued: wait for the background writer.
	taskID, _ := receipt["task_id"].(string)
	task, err := client.IngestDocumentStatus(ctx, taskID)
	for err == nil && task.Status == "pending" {
		time.Sleep(200 * time.Millisecond)
		task, err = client.IngestDocumentStatus(ctx, taskID)
	}
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(task.Status, task.RowsWritten) // complete 2

	result, err := client.Query(ctx, "SELECT * FROM Person WHERE name = 'Alice'")
	if err != nil {
		log.Fatal(err)
	}
	for _, row := range result.Rows {
		fmt.Println(row)
	}

	hits, err := client.Search(ctx, "alice", "Person", relata.WithSearchLimit(5))
	if err != nil {
		log.Fatal(err)
	}
	for _, hit := range hits.Hits {
		fmt.Println(hit.ID, hit.Score)
	}
}
```

`Client.Query` needs a purpose: set `DefaultPurpose` (as above) or pass `relata.WithPurpose(...)`
per call. Without one the SDK returns `relata.ErrPurposeRequired` before sending the request (the
server does not require one; see #7179).

A bearer token is never sent over plain `http://` to a non-loopback host: such a request fails
with `relata.ErrCleartextBearerDisallowed`. Use `https://`, or set `AllowCleartextBearer: true`
on a trusted network. See [Auth and tokens](docs/auth-and-tokens.md).

> **Semantic search needs an embedder.** Without `RELATA_EMBED_URL` on the server, vector
> similarity, hybrid search and memory recall rank by token overlap, and results carry
> `embedding.mode=lexical-fallback`. The SDK logs a warning through `log/slog` when it sees one.
> See [Search](docs/search.md).

The [Go SDK page](https://relatadb.dev/docs/sdks/go) on the portal walks the same path with
memory and Cypher.

## Guides

| Guide | Covers |
|---|---|
| [Auth and tokens](docs/auth-and-tokens.md) | API keys, `BearerToken`, the cleartext guard, self-service rotation, the admin listener |
| [Ingest and durability](docs/ingest-and-durability.md) | Queued vs synchronous ingest, idempotency keys, task polling, freshness barriers, atomic commits |
| [Querying](docs/querying.md) | SQL, `PURPOSE`, `AS OF`, parameters, the query builder, Cypher, GQL, GraphQL, streaming, Arrow |
| [Search](docs/search.md) | Full-text search, `Namespace.Query`, `SearchClient`, hybrid search, `SIMILAR TO`, the lexical fallback |
| [Graph and links](docs/graph-and-links.md) | Typed links, link history, traversal, shortest path, graph algorithms |
| [Agent memory](docs/agent-memory.md) | `Memory`: add, recall, forget, procedures |
| [Change feed](docs/change-feed.md) | `ObjectClient.Changes` / `ChangePages` / `FollowChanges` over `GET /v1/changes` |
| [Files](docs/files.md) | `FilesClient`: buffered and resumable uploads, downloads, listing |
| [Errors and retries](docs/errors-and-retries.md) | Sentinel errors, `*RelataError` fields, what the SDK retries |
| [Adapters](docs/adapters.md) | Agent-framework integration from Go: MCP, A2A, RAG helpers |
| [API reference](docs/api-reference.md) | Every typed client and where the generated reference lives |

Runnable programs live in [`examples/`](examples/) (`go run ./examples/basic -token "$RELATA_API_KEY"`).

## Context and concurrency

Every network method takes a `context.Context` first; cancel it or give it a deadline to stop a
call. A `*relata.Client` is safe to share across goroutines. Typed clients built with
`relata.NewXxxClient(client)` reuse its transport, key and headers. `Close()` zeroes the key and
makes every later call fail with `relata.ErrClientClosed`.

## License

Apache-2.0. See [`LICENSE`](LICENSE).
