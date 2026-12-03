# API reference

## Generated reference

The Go SDK is documented by its doc comments. The rendered reference for every exported type,
function, method and field is on
[pkg.go.dev/github.com/relatadb/sdk-go/v3/relata](https://pkg.go.dev/github.com/relatadb/sdk-go/v3/relata),
built from the tagged module. Locally, `go doc` reads the same comments:

```bash
go doc github.com/relatadb/sdk-go/v3/relata Client.Query
go doc -all github.com/relatadb/sdk-go/v3/relata | less
```

The [SDK overview](https://relatadb.dev/docs/sdks/overview) compares the Python, TypeScript and Go
SDKs, and the [Go SDK page](https://relatadb.dev/docs/sdks/go) is the portal's Go entry point.

## `relata.New`

```go
func New(baseURL string, opts *relata.ClientOptions) *relata.Client

type ClientOptions struct {
	BearerToken          string            // API key, sent as Authorization: Bearer
	DefaultPurpose       string            // default purpose for queries
	Timeout              time.Duration     // per request; 0 = 30 s
	HTTPClient           *http.Client      // your own transport (mTLS, proxy, tracing)
	Tenant               string            // 3.0: leave empty
	ActingAs             string            // X-Acting-As
	DelegatedBy          string            // X-Delegated-By
	Headers              map[string]string // extra headers on every request
	MaxRetries           int               // see errors-and-retries.md; 0 = off
	RetryBackoff         time.Duration     // 0 = 500 ms
	PauseRetryBudget     time.Duration     // maintenance-pause resends per call; 0 = 30 s, < 0 = off
	AdminBaseURL         string            // admin listener, for BackupClient
	AllowCleartextBearer bool              // allow a key over http:// to a non-loopback host
	MaxResponseBytes     int64             // 0 = 64 MiB
}
```

`opts` may be nil. A `*Client` is safe for concurrent use; `Close()` zeroes the key.

| Area | Methods on `*relata.Client` |
|---|---|
| Query | `Query`, `QueryWithParams`, `GraphQL`, `Namespace`, `QueryInNaturalLanguage` |
| Search | `Search`, `MultiSearch`, `SimilarImage` |
| Writes | `Commit`, `IngestDocument`, `IngestDocumentStatus`, `AppendEvent`, `UpsertTyped`, `SubmitAlert` |
| Schema | `ListTypes`, `TypeDetail`, `TypeLifecycle`, `QuerySchema`, `RegisterType`, `DeregisterType`, `SchemaAlter`, `ListEdgeTypes`, `RegisterEdgeType`, `ListTypeDetectConfigs`, `SetTypeDetectConfig`, `CreateSchemaBranch`, `DeleteSchemaBranch`, `OntologyMigrate`, `EnrichmentRules` |
| Links and graph | `CreateLink`, `CreateLinks`, `ListLinks`, `DeleteLink`, `GraphTraverse`, `GraphShortestPath`, `GraphDijkstra`, `GraphPageRank`, `GraphCommunity`, `GraphSCC`, `GraphCycles`, `GraphTriangleCount`, `GraphNodeSimilarity`, `GraphLinkPredict` |
| Identity | `ResolveIdentity`, `DetectIdentities`, `IdentityCluster`, `SameIdentity`, `FuseIdentities`, `SplitIdentities`, `EraseSubject` |
| Domain operators | `ConvoyDetect`, `DnsTunnelDetect`, `Geofence` |
| Sessions and export | `SessionDiff`, `SessionCommit`, `SessionDiscard`, `ExportData` |
| Node | `Health`, `Ready`, `Status`, `Stats`, `Version`, `AuditCount`, `ObserveStream`, `Close` |

Query options: `WithPurpose`, `WithTimeout`, `WithDialect`, `WithMatcher`, `WithQueryVector`.
Search options: `WithSearchLimit`, `WithSearchFacets`, `WithHighlight`, `WithSearchFilter`,
`WithMatchingStrategy`, `WithTypoTolerance`, `WithMetric`, `WithWeights`. The query builder is
`relata.NewQuery(sql)` with `PathsBetween`, `MatchFace`, `LookupIdentity` and `HybridSearch`
helpers.

## Typed clients

Build them with `relata.NewXxxClient(client)` to reuse the parent's URL, key and headers.

| Constructor | Surface |
|---|---|
| `NewIngestClient` | Bulk NDJSON/CSV ingest, schemaless ingest, OTLP, STIX, CDR, `IngestIter` |
| `NewObjectClient` | Upsert, conditional writes, `Get`, `Delete`, `DeleteWhere`, `Commit`, change feed |
| `NewIngestControlClient` | Source checkpoints, data contracts, quarantine |
| `NewFreshnessClient` | Freshness status and barriers (plus `relata.FreshnessHeaders`) |
| `NewSearchClient` | The typed `/v1/search` door behind `Namespace.Query` |
| `NewVectorClient` | `HybridSearch`, `SimilarTo`, `KNNSearch`, `Embed`, `EmbedBatch` |
| `NewRagClient` | Typed `/v1/rag/query` |
| `NewStreamingClient` | Row streams, Arrow IPC, SSE consumers (`Watch`, `Alerts`, `GraphChanges`, `A2ATaskStream`) |
| `NewFilesClient` | Governed files, resumable uploads, media content |
| `NewMediaWorkClient` | OpenETL media work items |
| `NewTokenClient` | Self-service key list, audit, rotate, revoke |
| `NewAuditClient` | Audit count and log |
| `NewGovernanceClient` | Rules, retention, legal holds, WORM, alerts, DSAR, erasure |
| `NewIdentityClient` | Identity labels, lookup tables |
| `NewResolutionClient` | `/v1/resolution` rulesets, candidates, merges |
| `NewInvestigationClient` | Alert evidence, timeline, pivot, saved searches |
| `NewEvidenceClient` | Evidence records |
| `NewAssertionsClient` | `/v1/assertions` |
| `NewExtractionClient` | Extraction review, entity existence |
| `NewOntologyDefinitionsClient` | `/v1/ontology/definitions` |
| `NewMcpClient` | Typed MCP tool wrappers and `CallTool` |
| `NewA2AClient` | A2A tasks, checkpoints and agent card |
| `NewSystemClient` | Jobs, notification rules, system config |
| `NewAppPrimitivesClient` | Sequences and the durable job queue |
| `NewBackupClient` | Backup, restore and compaction (admin listener) |
| `NewTenantAdminClient` | The caller's own tenant record (`Me`) |

Built differently:

| Constructor | Surface |
|---|---|
| `NewMemory(baseURL, purpose, *MemoryOptions)` | Agent memory, with its own transport |
| `NewCorefResolver(*Memory)` | Session-scoped pronoun resolution over `Memory` |
| `NewFeedBrokerClient(brokerURL, *ClientOptions)` | A separately deployed feed broker, at its own URL |
| `NewStructuralNavigator(...)` | Document-structure tree navigation for RAG |

The package also has pure client-side helpers with no server call: identifier validation and
normalisation (`ValidateEmail`, `NormalizePhone`, `ValidateIban`, ...), RAG ranking and routing
(`MMRSelect`, `RrfMerge`, `ClassifyQueryShape`, `SmartRagQuery`, `RunAgenticLoop`, ...), and
decoders for operator results (`DecodeSanctionsHits`, `DecodePathHops`, ...).

## Response types

| Type | Fields |
|---|---|
| `QueryResult` | `Rows`, `RowCount`, `Columns`, `QueryID`, `ProcessingTimeMs`, `NextCursor`, `Truncated`, `Partial`, `Provenance`, `Embedding`; `Each`, `Column` |
| `SearchResponse` | `Hits`, `Total`, `EstimatedTotalHits`, `Facets`, `FacetStats`, `ProcessingTimeMs` |
| `SearchHit` | `ID`, `ObjectType`, `Fields`, `Score`, `Highlights`, `HighlightSpans`, `Snippet`, `Definition` |
| `HealthResponse` | `Status`, `Profile`, `NodeID`; `IsHealthy()` |
| `ReadyReport` | `IsReady`, `Status`, `Reason`, `Detail` |
| `IngestDocumentResponse` | `TaskID`, `RowsQueued`, `RowsRejected`, `Errors`, `QueueDepth`, `Extensions` |
| `IngestDocumentTaskStatus` | `TaskID`, `Status`, `RowsTotal`, `RowsWritten`, `RowsDropped`, `DropReasons`, `OutcomeUncertain`, `Code`, `DerivedError`, `Retryable`, `WriteToken`, `Extensions` |
| `CommitResult` | `CommitID`, `Operations`, `Replayed` |
| `ChangesPage` / `ChangeEvent` | See [Change feed](change-feed.md) |
| `FileMetadata` / `FileContent` / `UploadSession` | See [Files](files.md) |
| `EmbeddingFlag` | `Mode`, `Semantic`, `Model`, `Reason` |

Most typed-client methods return the server's JSON as `map[string]any`. Errors are listed in
[Errors and retries](errors-and-retries.md).
