# Relata Go SDK guides

Start with the [quick start](../README.md#quick-start-5-minutes), then pick a guide:

1. [Auth and tokens](auth-and-tokens.md)
2. [Ingest and durability](ingest-and-durability.md)
3. [Querying](querying.md): SQL, `PURPOSE`, `AS OF`, Cypher, GQL, GraphQL, streaming
4. [Search](search.md)
5. [Graph and links](graph-and-links.md)
6. [Agent memory](agent-memory.md)
7. [Change feed](change-feed.md)
8. [Files](files.md)
9. [Errors and retries](errors-and-retries.md)
10. [Adapters](adapters.md)
11. [API reference](api-reference.md)

These guides cover the SDK calls. Server behaviour (routes, limits, configuration) is documented
on the [Relata DB docs portal](https://relatadb.dev/docs), linked from each guide.

Samples assume `ctx` is a `context.Context` and `client` is a `*relata.Client` built as in the
quick start, with the package imported as `github.com/relatadb/sdk-go/v3/relata`.
