# Graph and links

Relata stores relationships as typed, bi-temporal **links** between objects. Links are written
through `/v1/links` and read by the graph doors and SQL graph operators.

## Declare an edge type

```go
_, err := client.RegisterEdgeType(ctx, "Person", "Organization", "WORKS_AT") // POST /v1/types/edges
edges, err := client.ListEdgeTypes(ctx)
```

## Create links

```go
_, err := client.CreateLink(ctx, map[string]any{
	"link_name":   "WORKS_AT",
	"source_id":   "p1",
	"source_type": "Person",
	"target_id":   "org-1",
	"target_type": "Organization",
	"properties":  map[string]any{"role": "engineer", "since": 2021},
	"valid_from":  "2021-03-01T00:00:00Z", // default: now; no valid_to = still open
})
```

`properties` is a flat map: up to 64 entries, names that do not start with `_`, values a string
(up to 4096 bytes), a bool or a finite number. Anything else is `400 invalid-link-properties`.
Times are integer nanoseconds or UTC ISO-8601.

For many edges use `CreateLinks`, which sends `POST /v1/links/batch` (up to 5000 edges). Its
arguments are the edges, an idempotency key, a durability (`"sync"`, `"async"` or `""` for the
server default) and an optional conflict policy:

```go
receipt, err := client.CreateLinks(ctx, []map[string]any{
	{"link_name": "KNOWS", "source_id": "p1", "source_type": "Person",
		"target_id": "p2", "target_type": "Person", "weight": 0.8},
	{"link_name": "KNOWS", "source_id": "p2", "source_type": "Person",
		"target_id": "p3", "target_type": "Person"},
}, "knows-batch-1", "sync", "skip") // or "update": replace a version whose weight/properties changed
```

Edge versions are keyed by `(link_name, source_id, target_id, valid_from, valid_to)`, so a retry
after a timeout or crash cannot duplicate an edge; existing versions are counted under
`already_present`.

## Read and end links

```go
page, err := client.ListLinks(ctx, &relata.ListLinksOptions{LinkName: "KNOWS", SourceID: "p1", Limit: 100})
links, _ := page["links"].([]any)
for _, l := range links {
	link := l.(map[string]any)
	fmt.Println(link["link_name"], link["source_id"], link["target_id"], link["properties"])
}
if next, ok := page["next_cursor"].(string); ok {
	page, err = client.ListLinks(ctx, &relata.ListLinksOptions{LinkName: "KNOWS", SourceID: "p1", Cursor: next})
}

// What did the graph look like at a valid time / system time?
client.ListLinks(ctx, &relata.ListLinksOptions{SourceID: "p1", AsOf: "2022-01-01T00:00:00Z"})
client.ListLinks(ctx, &relata.ListLinksOptions{SourceID: "p1", AsOfSystem: "2022-01-01T00:00:00Z"})

// Close the link now, keeping history; or record it as ended at a valid time.
client.DeleteLink(ctx, "WORKS_AT", "p1", "org-1")
client.DeleteLink(ctx, "WORKS_AT", "p1", "org-1", "2024-12-31T00:00:00Z")
```

`DeleteLink` never erases history: an `AsOf` read before the end time still sees the link.

## Traverse

```go
walk, err := client.GraphTraverse(ctx, "p1", &relata.GraphTraverseOptions{
	Direction: "out", // "out" | "in" | "both"; other values are refused before sending
	MaxDepth:  3,
	Limit:     500,
	AsOf:      "2024-06-01T00:00:00Z",
})

path, err := client.GraphShortestPath(ctx, "p1", "p9", &relata.GraphShortestPathOptions{MaxHops: 6})
```

Both read `GET /v1/graph/traverse` and `GET /v1/graph/shortest-path` and take `AsOf` /
`AsOfSystem`. In SQL, `relata.PathsBetween(from, to, maxHops)` builds a `PATHS_BETWEEN` query and
`MATCH` statements run as Cypher (see [Querying](querying.md#cypher-gql-and-graphql)).

## Graph algorithms

The algorithm helpers run SQL graph operators over one object type and return the decoded JSON.
Their first argument after `ctx` is the purpose; pass it explicitly, because these helpers do not
fall back to `DefaultPurpose`:

| Method | Operator |
|---|---|
| `GraphPageRank(ctx, purpose, type, &relata.GraphPageRankOptions{Damping: 0.85, MaxIter: 20})` | PageRank centrality |
| `GraphCommunity(ctx, purpose, type)` | Label-propagation communities |
| `GraphSCC(ctx, purpose, type)` | Strongly connected components |
| `GraphCycles(ctx, purpose, type)` | Cycles |
| `GraphTriangleCount(ctx, purpose, type)` | Triangle count |
| `GraphDijkstra(ctx, purpose, type, from, to)` | Weighted shortest path |
| `GraphNodeSimilarity(ctx, purpose, type, node)` | Nodes similar to a seed |
| `GraphLinkPredict(ctx, purpose, type, from, to)` | Link prediction |

```go
ranks, err := client.GraphPageRank(ctx, "analytics", "Person", nil) // nil: server defaults
```

Identity and domain operators sit next to them: `ResolveIdentity`, `IdentityCluster`,
`SameIdentity`, `FuseIdentities`, `SplitIdentities`, `ConvoyDetect`, `Geofence` and
`DnsTunnelDetect`.

## Watching graph changes

`relata.NewStreamingClient(client).GraphChanges(ctx, &relata.GraphChangesOptions{Type: "Person"})`
opens the `GET /v1/graph/changes` server-sent-event stream as an `*relata.SSEIterator`
(`Next`, `Event`, `Err`, `Close`). It reconnects with backoff unless `Reconnect` points to
`false`. For a resumable record of every committed change, use the [change feed](change-feed.md).

## Examples

[`examples/graph_traversal`](../examples/graph_traversal/main.go) ·
[`examples/graph_algorithms`](../examples/graph_algorithms/main.go)
