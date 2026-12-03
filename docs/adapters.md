# Agent-framework integration

The Python SDK ships adapters for Python agent frameworks (LangChain, LlamaIndex, CrewAI, AutoGen
and others). **The Go SDK has no framework adapters**: those frameworks are Python and TypeScript
libraries. A Go agent connects to Relata through the surfaces below instead, each built from the
same `*relata.Client`.

## MCP tools

`McpClient` calls the server's MCP tool routes over HTTP (`/v1/mcp/*`). Use it to give an agent
the same governed tools an MCP host would see:

```go
mcp := relata.NewMcpClient(client)
if _, err := mcp.Initialize(ctx, nil); err != nil {
	log.Fatal(err)
}
tools, err := mcp.ListTools(ctx) // name, description and input schema per tool
out, err := mcp.CallTool(ctx, "query_knowledge", map[string]any{
	"sql":     "SELECT * FROM Person LIMIT 5",
	"purpose": "agent-research",
})
```

`McpClient` also has a typed wrapper per tool, for example `QueryKnowledge`, `SearchKnowledge`,
`HybridSearch`, `PathsBetween`, `GetEntityProfile`, `GetTimeline`, `Remember`, `Recall`, `Forget`
and `ExplainPolicy`. Pass the tool list to your model, then route its tool calls to `CallTool`.

## A2A tasks and checkpoints

`A2AClient` wraps the agent-to-agent routes: `AgentCard`, `SubmitTask`, `GetTask`, and the
LangGraph-shaped checkpoint store `SaveCheckpoint`, `LoadCheckpoint` and `ListCheckpoints` (keyed
by thread id). `relata.NewStreamingClient(client).A2ATaskStream(ctx, taskID, nil)` follows a
task's lifecycle events. A Go agent loop can keep its state in those checkpoints.

## Memory

`Memory` is the store-and-recall surface an agent framework's memory plugin would wrap. See
[Agent memory](agent-memory.md).

## RAG helpers

`RagClient.Query` calls the typed `/v1/rag/query` door. The package also has client-side helpers
built on it, which you can use as the retrieval step of your own agent:

- `relata.SmartRagQuery(ctx, ragClient, query, objectType, opts)` routes a question to retrieval
  or to a SQL shape (aggregation, ranking, negation, ...).
- `relata.RunAgenticLoop(ctx, ragClient, query, objectType, opts)` grades hits and re-queries.
- `relata.RunRagAnswer(ctx, ragClient, mcpClient, query, objectType, opts)` runs gate, retrieval,
  cited synthesis and a faithfulness check, then writes the reasoning trace back as governed rows.
- `relata.Synthesize(query, response, opts)` builds a cited answer from a `RagQueryResponse`.

These run in your process. The model calls they need are callbacks you pass in the options (for
example `SynthesizeOptions.LLM`, `RunRagAnswerOptions.EmbeddingFn`,
`SmartRagQueryOptions.HypothesisFn`); the SDK calls no model itself.

## Example

[`examples/a2a`](../examples/a2a/main.go) ·
[`examples/intelligence`](../examples/intelligence/main.go)
