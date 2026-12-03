# Search

The SDK has four search entry points. All of them run through the governed read path, so purpose,
ACL and cell masking apply as they do to a SQL query.

| Entry point | Route | Use it for |
|---|---|---|
| `client.Search(ctx, query, type, opts...)` | `POST /v1/search` | Full-text (BM25) search with highlights, facets and filters; hybrid when you set a metric or weights |
| `client.Namespace(type).Query(ctx, req)` / `relata.NewSearchClient(client).Query(ctx, req)` | `POST /v1/search` | The typed JSON retrieval door: text, filters, `RankBy`, caller vectors |
| `VectorClient.HybridSearch`, `SimilarTo`, `KNNSearch` | `POST /v1/query` | BM25 + vector fusion, multi-vector similarity, pure KNN |
| `client.Query(ctx, "HYBRID_SEARCH FROM ...")` | `POST /v1/query` | The same operators in SQL, with the result's `Embedding` flag |

See the [search reference](https://relatadb.dev/docs/reference/search) for ranking, typo
tolerance and index behaviour.

## The lexical fallback

Vector similarity needs an embedder. **Without `RELATA_EMBED_URL` on the server, vector
similarity, hybrid search and memory recall fall back to token overlap**, and results carry
`embedding.mode = "lexical-fallback"` (`embedding.semantic = false`). The SDK decodes that flag
into `QueryResult.Embedding` and `RecallResult.Embedding`, and logs a warning through `log/slog`:

```go
result, err := client.Query(ctx, "HYBRID_SEARCH FROM Document QUERY 'graph retrieval' LIMIT 10")
if err != nil {
	log.Fatal(err)
}
if e := result.Embedding; e != nil && !e.Semantic {
	reason := ""
	if e.Reason != nil {
		reason = *e.Reason
	}
	fmt.Println("lexical fallback:", e.Mode, reason)
}
```

`EmbeddingFlag.Mode` is `"semantic"`, `"lexical-fallback"` or `"caller-vector"`. The
`VectorClient` helpers return only rows, so use `Client.Query` with the SQL form when you need to
inspect the flag. Set `RELATA_QUERY_EMBED_POLICY=strict` on the server to refuse instead of falling
back. See the [embedding guide](https://relatadb.dev/docs/guides/llm-embedding).

## Full-text search

```go
hits, err := client.Search(ctx, "alice", "Person",
	relata.WithSearchLimit(5),
	relata.WithHighlight(),
	relata.WithSearchFacets("city"),
	relata.WithSearchFilter("status", "active"),
)
if err != nil {
	log.Fatal(err)
}
for _, hit := range hits.Hits {
	fmt.Println(hit.ID, hit.Score, hit.Fields["name"], hit.Snippet)
}
fmt.Println(hits.EstimatedTotalHits, hits.Facets)
```

Other options: `relata.WithMatchingStrategy("all" | "last" | "frequency" | "boolean" | "any")`
and `relata.WithTypoTolerance(map[string]any{...})`. `SearchHit` carries `ID`, `ObjectType`,
`Fields`, `Score`, `Highlights`, `HighlightSpans`, `Snippet` and `Definition`.

`Client.Search` is BM25-only by default. `relata.WithMetric("cosine")` and/or
`relata.WithWeights(graph, bm25, vector)` route the same call through `HYBRID_SEARCH` fusion.
`SearchResponse` does not carry the embedding flag; use the SQL form above to check for the
lexical fallback.

`client.MultiSearch(ctx, []map[string]any{{"query": "alice", "type": "Person"}, ...})` runs several
searches in one round trip and returns the decoded JSON.

## The namespace door

```go
docs := client.Namespace("Document")
_, err := docs.Write(ctx, []map[string]any{{"id": "d1", "title": "Graph retrieval at scale"}}, nil)

res, err := docs.Query(ctx, relata.SearchRequest{
	Text:        "retrieval",
	MatchColumn: "title",
	Filters:     []relata.SearchFilter{{Field: "status", Op: "eq", Value: "open"}},
	Limit:       20,
})
```

`Namespace.Query` is `SearchClient.Query` with `From` set to the namespace. `Text` is shorthand for
`RankBy: []any{"bm25", MatchColumn, Text}`; set `RankBy` yourself for `["field_weight", ...]` or
`["vector", "ann", query]`. `QueryVector` (with an optional `QueryVectorModel`) sends a ready
embedding so the server makes no embedding call. The result is a `*relata.QueryResult`.
`Namespace.Get(ctx, id, nil)` reads one row and `Namespace.DeleteAll` tombstones every row of the
type.

## Hybrid, similarity and KNN

```go
vectors := relata.NewVectorClient(client)

rows, err := vectors.HybridSearch(ctx, "Document", "graph retrieval", &relata.HybridSearchOptions{
	K:      10,
	Metric: "cosine",
})
similar, err := vectors.SimilarTo(ctx, "Document", "d1", &relata.SimilarToOptions{K: 5})
emb, err := vectors.Embed(ctx, "graph retrieval", "") // POST /v1/embed; emb.Semantic reports the mode
```

`HybridSearch` builds `HYBRID_SEARCH FROM <type> QUERY '<text>' LIMIT <k>` with optional
`Rerank`, `Metric` and `Weights`. `SimilarTo` ranks by the reference row's embeddings.
`KNNSearch(ctx, type, slot, vector, k, opts)` emits `ORDER BY <slot> <=> '[...]'`, which the server
parser does not accept; send a caller vector through `SearchRequest.QueryVector` or
`relata.WithQueryVector` instead. `Client.SimilarImage(ctx, mediaRef, opts...)` runs the
`SIMILAR_IMAGE` near-duplicate operator. `relata.NewRagClient(client).Query(ctx,
relata.RagQueryRequest{...})` calls the typed `/v1/rag/query` door.

## Examples

[`examples/hybrid_search_quickstart`](../examples/hybrid_search_quickstart/main.go) ·
[`examples/hybrid_search`](../examples/hybrid_search/main.go) ·
[`examples/multi_search`](../examples/multi_search/main.go)
