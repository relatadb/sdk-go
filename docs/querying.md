# Querying

`Client.Query(ctx, sql, opts...)` sends `POST /v1/query` and returns a `*relata.QueryResult`. The
query path is read-only: write with the [ingest doors](ingest-and-durability.md).

```go
result, err := client.Query(ctx, "SELECT id, name FROM Person ORDER BY name LIMIT 10")
if err != nil {
	log.Fatal(err)
}
for _, row := range result.Rows { // []map[string]any
	fmt.Println(row["name"])
}
fmt.Println(result.RowCount, result.QueryID, result.ProcessingTimeMs)
names := result.Column("name") // one column, in row order
```

`QueryResult` fields: `Rows`, `RowCount`, `Columns`, `QueryID`, `ProcessingTimeMs`,
`NextCursor`, `Truncated`, `Partial`, `Provenance` (for `WITH PROVENANCE`) and `Embedding` on
retrieval results (see [Search](search.md#the-lexical-fallback)). `result.Each(func(row
map[string]any) {...})` iterates the rows. JSON numbers decode as `float64`. The SQL dialect has
its own rules (for example `SELECT *` row shapes and unsupported aggregates); see the
[SQL reference](https://relatadb.dev/docs/reference/sql) and the
[query cookbook](https://relatadb.dev/docs/reference/query-cookbook).

## Purpose

Every query declares why it runs. The SDK sends it as the `purpose` field of the request:

```go
client := relata.New(url, &relata.ClientOptions{BearerToken: key, DefaultPurpose: "analytics"}) // client default
client.Query(ctx, "SELECT COUNT(*) FROM Person", relata.WithPurpose("audit"))                     // per-call override
```

`Client.Query`, `Client.QueryWithParams` and `QueryBuilder.Execute` return
`relata.ErrPurposeRequired` before sending when neither a per-call nor a default purpose is set
(the server does not require one; see #7179). On the server, purpose mode is `open` by default:
the purpose is recorded in the audit log and not checked against a registry. Under enforcement an
unregistered purpose is refused.

The SQL `PURPOSE '<id>'` prefix is also accepted inside the statement text, for example
`PURPOSE 'investigation:CASE-42' SELECT * FROM CallEvent`. See
[governance](https://relatadb.dev/docs/concepts/governance).

## Time travel with `AS OF`

Relata keeps every version of a row on two time axes: valid time and system time.

```go
// Valid time: what was true on 1 June 2024
client.Query(ctx, "SELECT * FROM Person AS OF '2024-06-01T00:00:00Z' WHERE id = 'p1'")

// System time: what the database knew on 1 June 2024
client.Query(ctx, "SELECT * FROM Person AS OF SYSTEM TIME '2024-06-01T00:00:00Z' WHERE id = 'p1'")
```

A query carries at most one `AS OF` clause. See
[bi-temporal queries](https://relatadb.dev/docs/reference/bitemporal) for the combinations that are
supported. Link and graph reads take `AsOf` / `AsOfSystem` option fields instead (see
[Graph and links](graph-and-links.md)).

## Parameters

Never format user input into SQL. `QueryWithParams` binds `$1`, `$2`, ... server-side:

```go
result, err := client.QueryWithParams(ctx,
	"SELECT * FROM Person WHERE age = $1 AND city = $2",
	[]any{25, "Karachi"},
)
```

`QueryWithParams` takes `WithPurpose`, `WithTimeout` and `WithMatcher`; it does not send
`WithDialect` or `WithQueryVector`.

## Query options

| Option | Effect |
|---|---|
| `relata.WithPurpose(p)` | Purpose for this call |
| `relata.WithTimeout(d)` | Per-call deadline, on top of `ctx` |
| `relata.WithDialect("sql" \| "cypher" \| "gql")` | Sends `x-query-dialect`; GQL is never auto-detected |
| `relata.WithMatcher(relata.MatcherVf3)` | Subgraph-matcher hint for multi-hop Cypher (`MatcherAuto`, `MatcherVf3`, `MatcherBfs`) |
| `relata.WithQueryVector(vec, model)` | A ready query embedding for `HYBRID_SEARCH` / `RAG_RETRIEVE`; the server makes no embedding call |

## Query builder

```go
result, err := relata.NewQuery("SELECT * FROM Person").
	Purpose("investigation").
	Where("nationality = 'IN'").
	Where("age > 25").
	AsOf("2025-01-01").
	WithProvenance().
	Limit(20).
	Execute(ctx, client)
```

`QueryBuilder.SQL()` returns the assembled statement without sending it. `Where` takes a raw
predicate, so bind user input with `QueryWithParams` instead. Helpers return a builder for common
operators: `relata.PathsBetween(from, to, maxHops)`, `relata.LookupIdentity(id)`,
`relata.MatchFace(imageRef, topK)` and `relata.HybridSearch(type, text, topK)` (which also returns
an error for an invalid type name).

## Cypher, GQL and GraphQL

A `MATCH`-prefixed statement is treated as Cypher on the same `Query` call:

```go
client.Query(ctx, "MATCH (n:Person {id: 'p1'}) RETURN *")
client.Query(ctx,
	"MATCH (n:Person) WHERE n.age > 35 RETURN n.name ORDER BY n.age DESC LIMIT 5",
	relata.WithDialect("gql"))

data, err := client.GraphQL(ctx, `{ Person(limit: 5) { _pk name } }`, nil, "")
```

`GraphQL` sends `POST /v1/graphql` and returns the `data` member as `any`; a non-empty `errors`
array is returned as an error.

## Streaming large results

`StreamingClient.QueryRows` streams NDJSON rows instead of buffering the whole response:

```go
stream := relata.NewStreamingClient(client)
it, err := stream.QueryRows(ctx, "SELECT * FROM Event", nil)
if err != nil {
	log.Fatal(err)
}
defer it.Close()
for it.Next() {
	row := it.Row() // shared map: copy it if you keep it
	_ = row
}
if err := it.Err(); err != nil {
	var inc *relata.IncompleteQueryStreamError
	if errors.As(err, &inc) {
		log.Printf("stream ended early after %d rows (query %s)", inc.RowsReceived, inc.QueryID)
	}
}
```

A stream is complete only when `Err()` is nil after `Next()` returns false. On
`*relata.IncompleteQueryStreamError` the rows you already consumed are not the full answer; do not
retry and append. `ClientOptions.MaxResponseBytes` caps each NDJSON frame (64 MiB by default).

## Arrow

`StreamingClient.QueryArrowRaw(ctx, sql, opts)` returns a `*relata.BytesIterator` over the raw
Arrow IPC stream from `POST /v1/query/arrow`. It implements `io.Reader`, so hand it to your Arrow
IPC reader. The SDK does not depend on an Arrow library.

## Schema and types

`ListTypes`, `TypeDetail`, `TypeLifecycle`, `QuerySchema`, `RegisterType`, `DeregisterType`,
`SchemaAlter`, `ListEdgeTypes`, `RegisterEdgeType`, `CreateSchemaBranch`, `DeleteSchemaBranch`,
`OntologyMigrate` and `EnrichmentRules` are methods on `*relata.Client`. Schema-changing routes
need a `schema-admin` key ([Auth and tokens](auth-and-tokens.md#create-a-key)).
`Client.QueryInNaturalLanguage` composes one read-only `SELECT` through a callback you supply.

## Examples

[`examples/basic`](../examples/basic/main.go) ·
[`examples/advanced_query`](../examples/advanced_query/main.go) ·
[`examples/parameterized`](../examples/parameterized/main.go) ·
[`examples/bitemporal`](../examples/bitemporal/main.go) ·
[`examples/graphql`](../examples/graphql/main.go) ·
[`examples/streaming`](../examples/streaming/main.go)
