package relata

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTimeout      = 30 * time.Second
	defaultContentType  = "application/json"
	defaultRetryBackoff = 500 * time.Millisecond

	headerAuthorization      = "Authorization"
	headerContentType        = "Content-Type"
	headerAccept             = "Accept"
	headerRequestID          = "X-Request-ID"
	headerTenant             = "X-Relata-Tenant-Id" // #1228 canonical tenant header
	headerActingAs           = "X-Acting-As"
	headerDelegatedBy        = "X-Delegated-By"
	headerRetryAfter         = "Retry-After"
	headerRateLimitLimit     = "X-RateLimit-Limit"
	headerRateLimitRemaining = "X-RateLimit-Remaining"
	headerRateLimitReset     = "X-RateLimit-Reset"

	// userAgent tracks Version (version.go), which itself tracks Cargo.toml's
	// [workspace.package].version — see scripts/check_versions.py (#2758).
	userAgent = "relata-go/" + Version

	// defaultRetryMaxAttempts caps the retry loop even when MaxRetries is large.
	defaultRetryMaxAttempts = 5
)

// Client is a thread-safe HTTP client for the Relata data engine.
// A single Client may be shared across goroutines.
type Client struct {
	baseURL        string
	adminBaseURL   string
	bearerToken    string
	defaultPurpose string
	tenant         string
	actingAs       string
	delegatedBy    string
	headers        map[string]string
	http           *http.Client
	maxRetries     int
	retryBackoff   time.Duration
	// pauseRetryBudget bounds maintenance-pause resends per call (#6302).
	pauseRetryBudget time.Duration
	// allowCleartextBearer opts in to sending the bearer over a plaintext
	// http:// transport to a non-loopback host (#3217). Default false: such
	// requests fail closed with ErrCleartextBearerDisallowed.
	allowCleartextBearer bool
	// maxResponseBytes caps buffered responses and individual QueryRows frames.
	maxResponseBytes int64
	// destroyed marks the client closed via Close(); the bearer token is
	// zeroized and further requests fail closed (#3214).
	destroyed bool
}

// defaultMaxResponseBytes is the built-in response-body cap (#3214): 64 MiB.
const defaultMaxResponseBytes int64 = 64 << 20

// refuseRedirects is a http.Client.CheckRedirect override that refuses to
// follow any HTTP redirect, returning ErrRedirectRefused instead. net/http's
// default policy (follow up to 10 redirects, stripping Authorization only on
// a cross-host hop) would otherwise let a server misconfiguration, a
// compromised reverse proxy, or a malicious same-host response silently
// exfiltrate the bearer token to a redirect target — the exact class of leak
// #1416/#2364 closed for the Rust/TypeScript SDKs. See #3046.
func refuseRedirects(_ *http.Request, _ []*http.Request) error {
	return ErrRedirectRefused
}

// New constructs a Client that targets baseURL. opts may be nil, in which case
// all defaults apply (30 s timeout, no authentication, no default purpose, no
// retry).
//
// baseURL must not have a trailing slash, e.g. "http://localhost:9090".
func New(baseURL string, opts *ClientOptions) *Client {
	baseURL = strings.TrimRight(baseURL, "/")

	c := &Client{
		baseURL:          baseURL,
		retryBackoff:     defaultRetryBackoff,
		pauseRetryBudget: defaultPauseRetryBudget,
		maxResponseBytes: defaultMaxResponseBytes,
	}
	if opts == nil {
		c.http = &http.Client{Timeout: defaultTimeout, CheckRedirect: refuseRedirects}
		return c
	}

	c.bearerToken = opts.BearerToken
	c.defaultPurpose = opts.DefaultPurpose
	c.adminBaseURL = strings.TrimRight(opts.AdminBaseURL, "/")
	c.tenant = opts.Tenant
	c.actingAs = opts.ActingAs
	c.delegatedBy = opts.DelegatedBy
	c.maxRetries = opts.MaxRetries
	c.allowCleartextBearer = opts.AllowCleartextBearer
	c.maxResponseBytes = opts.MaxResponseBytes
	if c.maxResponseBytes <= 0 {
		c.maxResponseBytes = defaultMaxResponseBytes
	}
	if opts.RetryBackoff > 0 {
		c.retryBackoff = opts.RetryBackoff
	}
	if opts.PauseRetryBudget != 0 {
		c.pauseRetryBudget = opts.PauseRetryBudget // negative disables
	}
	if len(opts.Headers) > 0 {
		c.headers = make(map[string]string, len(opts.Headers))
		for k, v := range opts.Headers {
			c.headers[k] = v
		}
	}

	if opts.HTTPClient != nil {
		c.http = opts.HTTPClient
	} else {
		timeout := opts.Timeout
		if timeout == 0 {
			timeout = defaultTimeout
		}
		c.http = &http.Client{Timeout: timeout, CheckRedirect: refuseRedirects}
	}

	return c
}

// Query executes sql against the Relata engine and returns the result set.
//
// The purpose is the WithPurpose QueryOption, else DefaultPurpose on
// ClientOptions. PURPOSE is optional on the server, so with neither set the
// query is sent without one and the server's purpose mode decides (#7184); a
// strict-mode server answers HTTP 400.
//
// Example:
//
//	result, err := client.Query(ctx,
//	    "SELECT * FROM Person AS OF '2025-01-01' LIMIT 20",
//	    relata.WithPurpose("investigation"),
//	)
func (c *Client) Query(ctx context.Context, sql string, opts ...QueryOption) (*QueryResult, error) {
	return c.runQuery(ctx, sql, nil, opts)
}

// QueryWithParams executes a parameterized SQL query (#1162).
//
// Positional placeholders `$1`, `$2`, … in sql are substituted server-side
// with the corresponding values from params. The same QueryOptions as Query
// apply: purpose, timeout, matcher, dialect and query vector (#7184).
//
// Example:
//
//	result, err := client.QueryWithParams(ctx,
//	    "SELECT * FROM Person WHERE age = $1 AND city = $2",
//	    []any{25, "Karachi"},
//	    relata.WithPurpose("analytics"),
//	)
func (c *Client) QueryWithParams(ctx context.Context, sql string, params []any, opts ...QueryOption) (*QueryResult, error) {
	return c.runQuery(ctx, sql, params, opts)
}

// runQuery is the shared body of Query and QueryWithParams.
func (c *Client) runQuery(ctx context.Context, sql string, params []any, opts []QueryOption) (*QueryResult, error) {
	cfg := &queryConfig{
		purpose: c.defaultPurpose,
	}
	for _, opt := range opts {
		opt(cfg)
	}

	hinted, err := injectMatcherHint(sql, cfg.matcher)
	if err != nil {
		return nil, err
	}

	payload := QueryRequest{
		Purpose:          cfg.purpose,
		SQL:              hinted,
		Params:           params,
		QueryVector:      cfg.queryVector,
		QueryVectorModel: cfg.queryVectorModel,
	}

	var extraHeaders map[string]string
	if cfg.dialect != "" {
		switch strings.ToLower(cfg.dialect) {
		case "sql", "cypher", "gql":
			extraHeaders = map[string]string{"x-query-dialect": strings.ToLower(cfg.dialect)}
		default:
			return nil, fmt.Errorf("relata: unknown query dialect %q; expected sql, cypher, or gql", cfg.dialect)
		}
	}

	if cfg.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.timeout)
		defer cancel()
	}

	var result QueryResult
	if err := c.postJSONHeaders(ctx, "/v1/query", payload, &result, extraHeaders); err != nil {
		return nil, err
	}
	return &result, nil
}

// Search calls POST /v1/search and returns matching documents for the given query
// and object type (#670). Optional functional options control limit, facets,
// highlight, and per-field filters.
//
// By default Search is BM25-only — it never touches the vector channel. Pass
// WithMetric and/or WithWeights to route the request through the server's
// real HYBRID_SEARCH fusion (BM25 + vector reciprocal-rank fusion) instead;
// either one alone is enough to switch the request onto the hybrid path (#2672).
//
//	results, err := client.Search(ctx, "alice smith", "Person",
//	    WithSearchLimit(10), WithHighlight(), WithSearchFacets("tenant_id"))
//
//	// Real hybrid fusion (BM25 + vector RRF) — set metric/weights.
//	hybrid, err := client.Search(ctx, "alice smith", "Person",
//	    WithMetric("cosine"), WithWeights(0, 0.5, 0.5))
func (c *Client) Search(ctx context.Context, query, objectType string, opts ...SearchOption) (*SearchResponse, error) {
	p := &searchParams{}
	for _, o := range opts {
		o(p)
	}
	body := map[string]any{
		"query":     query,
		"type":      objectType,
		"highlight": p.highlight,
	}
	if p.limit > 0 {
		body["limit"] = p.limit
	}
	if len(p.facets) > 0 {
		body["facets"] = p.facets
	}
	if len(p.filters) > 0 {
		// The simple search door applies field equality filters from the singular
		// "filter" object; "filters" is the typed door's condition list (and the
		// tenant_id scope), so a {"field": "value"} map there was silently ignored.
		body["filter"] = p.filters
		if tenant, ok := p.filters["tenant_id"]; ok {
			body["filters"] = map[string]string{"tenant_id": tenant}
		}
	}
	if p.matchingStrategy != "" {
		body["matching_strategy"] = p.matchingStrategy
	}
	if p.typoTolerance != nil {
		body["typo_tolerance"] = p.typoTolerance
	}
	if p.metric != "" {
		body["metric"] = p.metric
	}
	if p.weights != nil {
		body["weights"] = []float64{p.weights[0], p.weights[1], p.weights[2]}
	}
	var resp SearchResponse
	if err := c.postJSON(ctx, "/v1/search", body, &resp); err != nil {
		return nil, err
	}
	for i := range resp.Hits {
		if resp.Hits[i].ObjectType == "" {
			resp.Hits[i].ObjectType = objectType
		}
	}
	return &resp, nil
}

// MultiSearch runs N federated queries in one round-trip (#967).
// Each query is a map with "query", "type", and optional "limit".
func (c *Client) MultiSearch(ctx context.Context, queries []map[string]any) (map[string]any, error) {
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/search/multi", map[string]any{"queries": queries}, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ── Type management & ontology (#967) ───────────────────────────────────────

// ListTypes lists all registered object types with row counts.
func (c *Client) ListTypes(ctx context.Context) (map[string]any, error) {
	var resp map[string]any
	if err := c.get(ctx, "/v1/types", &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// QuerySchema returns names-only object/link types the authenticated principal
// may read. Use this as context for application-owned query composition; send
// any generated statement through Query for server-side authorization and
// validation.
func (c *Client) QuerySchema(ctx context.Context, purpose string) (map[string]any, error) {
	path := "/v1/query/schema"
	if purpose != "" {
		path += "?purpose=" + url.QueryEscape(purpose)
	}
	var resp map[string]any
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// RegisterType registers a custom object type at runtime (POST /v1/types).
// spec mirrors the server's full TypeDef body
// (crates/relata-cli/src/serve/types_routes.rs) and accepts any of:
//
//   - "description", "owner" (string) — free-text, not schema-enforced.
//   - "properties" ([]map[string]any) — each
//     {"name": string, "required": bool, "state_machine":
//     {"initial_state": string, "transitions": [{"from": string, "to": string}]}}.
//   - "computed_columns" ([]map[string]any) — each
//     {"name": string, "kind": "concat" | "static", "fields": []string,
//     "separator": string, "value": string}.
//   - "graph_triggers" ([]map[string]any) — each
//     {"link_type": string, "src_field": string, "dst_field": string}: on
//     every ingested row of this type, materialise a LinkStore edge from
//     src_field's value to dst_field's value, typed link_type — the
//     mechanism behind automatic graph wiring on ingest.
//   - "bm25_params" (map[string]any) — {"k1": float64, "b": float64},
//     overrides the full-text scoring preset for this type only.
//   - "force" (bool) — required to redefine a computed_columns formula or
//     state_machine on a type that already has rows (otherwise 409);
//     existing rows are never retroactively revalidated.
func (c *Client) RegisterType(ctx context.Context, name string, spec map[string]any) (map[string]any, error) {
	body := map[string]any{"name": name}
	for k, v := range spec {
		body[k] = v
	}
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/types", body, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DeregisterType deregisters an empty custom type. Admin token required; types with history or protected data are rejected.
func (c *Client) DeregisterType(ctx context.Context, name string) (map[string]any, error) {
	var resp map[string]any
	if err := c.delete(ctx, "/v1/types/"+pathSegment(name), &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// TypeDetail gets type detail (properties, owner, row count).
func (c *Client) TypeDetail(ctx context.Context, name string) (map[string]any, error) {
	var resp map[string]any
	if err := c.get(ctx, "/v1/types/"+pathSegment(name), &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// TypeLifecycle returns a type's lifecycle progress (#5724): the durable
// register/alter/deregister outcome journal (survives restart and restore) plus
// derived-index progress and a freshness token.
func (c *Client) TypeLifecycle(ctx context.Context, name string) (map[string]any, error) {
	var resp map[string]any
	if err := c.get(ctx, "/v1/types/"+pathSegment(name)+"/lifecycle", &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SchemaAlterOptions configures an online schema evolution (#1307).
type SchemaAlterOptions struct {
	NewColumn string // rename target (action == "rename")
	ColType   string // new column type (action == "add" | "retype")
	Optional  *bool  // nullability override
	// ExpectedSchemaVersion makes the alter a compare-and-set against the
	// schema_version from TypeDetail / a prior alter; stale -> 412 (#5724).
	ExpectedSchemaVersion string
}

// schemaAlterActions maps SchemaAlter's documented short action verbs to the
// server's long-form verbs (crates/relata-cli/src/serve/types_routes.rs
// schema_alter_handler). The server only ever understood the long form —
// this SDK previously sent the short verbs through unchanged, so every call
// following the method's own doc comment 400'd (#4704).
var schemaAlterActions = map[string]string{
	"add":    "add_column",
	"drop":   "remove_column",
	"rename": "rename_column",
	"retype": "change_type",
}

// SchemaAlter applies online schema evolution via PATCH /v1/types/:name/schema
// (#1307). action is "add" | "drop" | "rename" | "retype", translated to the
// server's add_column | remove_column | rename_column | change_type on the
// wire (#4704); the server's own long-form verbs are also accepted
// unchanged. column is the target.
func (c *Client) SchemaAlter(ctx context.Context, name, action, column string, opts *SchemaAlterOptions) (map[string]any, error) {
	wireAction := action
	if translated, ok := schemaAlterActions[action]; ok {
		wireAction = translated
	}
	body := map[string]any{"action": wireAction, "column": column}
	if opts != nil {
		if opts.NewColumn != "" {
			body["new_column"] = opts.NewColumn
		}
		if opts.ColType != "" {
			body["col_type"] = opts.ColType
		}
		if opts.Optional != nil {
			body["optional"] = *opts.Optional
		}
		if opts.ExpectedSchemaVersion != "" {
			body["expected_schema_version"] = opts.ExpectedSchemaVersion
		}
	}
	var resp map[string]any
	if err := c.patchJSON(ctx, "/v1/types/"+pathSegment(name)+"/schema", body, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// OntologyMigrate applies a SHACL schema migration.
func (c *Client) OntologyMigrate(ctx context.Context, schema map[string]any) (map[string]any, error) {
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/ontology/migrate", schema, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// EnrichmentRules registers identity enrichment rules for SmartIngest.
func (c *Client) EnrichmentRules(ctx context.Context, rules map[string]any) (map[string]any, error) {
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/ontology/enrichment-rules", rules, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// CreateLink creates a typed governed link (edge) between two objects. params
// holds link_name, source_id, source_type, target_id, target_type and an
// optional "properties" map of relationship properties: up to 64 entries, names
// 1-128 bytes not starting with "_", values a string of up to 4096 bytes, a bool
// or a finite number. The server refuses anything else with 400
// invalid-link-properties. Optional valid_from and valid_to (integer
// nanoseconds or UTC ISO-8601) set the relationship's valid time: valid_from
// defaults to now, an omitted valid_to leaves it open.
func (c *Client) CreateLink(ctx context.Context, params map[string]any) (map[string]any, error) {
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/links", params, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// CreateLinks bulk-creates up to 5000 edges in one idempotent, durable request
// (POST /v1/links/batch). Each edge is a map with link_name, source_id,
// source_type, target_id, target_type, an optional weight and an optional
// properties map (same rules as CreateLink), plus optional valid_from and
// valid_to. Edge versions are keyed by (link_name, source_id, target_id,
// valid_from, valid_to) within the tenant: an existing version is reported as
// already_present and never written twice, so a retry after a timeout or crash
// cannot duplicate. A non-empty idempotencyKey is sent as Idempotency-Key and
// replays the first response; durability is "sync", "async" or "" for the
// server default. An optional onConflict is "skip" (server default) or
// "update", which replaces a version whose weight or properties changed.
func (c *Client) CreateLinks(ctx context.Context, edges []map[string]any, idempotencyKey, durability string, onConflict ...string) (map[string]any, error) {
	headers := map[string]string{}
	if idempotencyKey != "" {
		headers["Idempotency-Key"] = idempotencyKey
	}
	if durability != "" {
		headers["X-Relata-Durability"] = durability
	}
	var resp map[string]any
	body := map[string]any{"edges": edges}
	if len(onConflict) > 0 && onConflict[0] != "" {
		body["on_conflict"] = onConflict[0]
	}
	if err := c.postJSONHeaders(ctx, "/v1/links/batch", body, &resp, headers); err != nil {
		return nil, err
	}
	return resp, nil
}

// ListLinksOptions filters and pages GET /v1/links. Empty strings and a
// non-positive Limit are omitted. AsOf and AsOfSystem are integer nanoseconds
// or a UTC ISO-8601 datetime; both default to now.
type ListLinksOptions struct {
	LinkName   string
	SourceID   string
	TargetID   string
	AsOf       string
	AsOfSystem string
	// Cursor is the next_cursor of the previous page.
	Cursor string
	// Limit is 1-1000 (server default 100).
	Limit int
}

// ListLinks lists native edges visible at (AsOf, AsOfSystem) via GET /v1/links.
// The response is {"links": [...], "next_cursor"?}; each link carries
// link_name, source_id, target_id, weight, the four bi-temporal bounds and,
// when the edge has any, properties masked by cell policies.
func (c *Client) ListLinks(ctx context.Context, opts *ListLinksOptions) (map[string]any, error) {
	params := map[string]string{}
	if opts != nil {
		params = map[string]string{
			"link_name": opts.LinkName, "source_id": opts.SourceID, "target_id": opts.TargetID,
			"as_of": opts.AsOf, "as_of_system": opts.AsOfSystem, "cursor": opts.Cursor,
		}
		if opts.Limit > 0 {
			params["limit"] = strconv.Itoa(opts.Limit)
		}
	}
	var resp map[string]any
	if err := c.get(ctx, encodeGetURL("/v1/links", params), &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DeleteLink closes matching current native edges in the caller's tenant, retaining history.
// An optional validTo (integer nanoseconds or UTC ISO-8601) records that the
// relationship ended at that valid time instead; it stays visible before it.
func (c *Client) DeleteLink(ctx context.Context, linkName, sourceID, targetID string, validTo ...string) (map[string]any, error) {
	body := map[string]string{"link_name": linkName, "source_id": sourceID, "target_id": targetID}
	if len(validTo) > 0 && validTo[0] != "" {
		body["valid_to"] = validTo[0]
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var resp map[string]any
	if err := c.doRequest(ctx, http.MethodDelete, "/v1/links", data, defaultContentType, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// UpsertTyped inserts a typed object (any struct). The struct is JSON-marshalled
// and sent to /v1/ingest — the Go compiler ensures field-name correctness at build
// time (#967 Tier 2a).
//
//	type Person struct {
//	    PK   string `json:"_pk"`
//	    Name string `json:"name"`
//	}
//	client.UpsertTyped(ctx, "Person", "p1", Person{PK: "p1", Name: "Alice"})
func (c *Client) UpsertTyped(ctx context.Context, objectType, pk string, obj any) (map[string]any, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("relata: marshal typed object: %w", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("relata: unmarshal typed object: %w", err)
	}
	fields["_pk"] = pk
	ndjson, _ := json.Marshal(fields)
	status, respBody, _, err := c.rawHTTPRequest(ctx, "POST",
		encodeGetURL("/v1/ingest", map[string]string{"object_type": objectType, "purpose": "typed-crud"}),
		ndjson, "application/x-ndjson")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, errorFromStatus(status, respBody, "", 0, "", "")
	}
	var resp map[string]any
	if len(respBody) > 0 {
		if err := json.Unmarshal(respBody, &resp); err != nil {
			return nil, fmt.Errorf("relata: decode response: %w", err)
		}
	}
	return resp, nil
}

// ── Identity resolution & entity lifecycle (#967) ───────────────────────────

// ResolveIdentity resolves an identity value to all known objects/clusters.
// mode selects the resolution strategy ("canonical", "cluster", or "fuse");
// pass "" to use the server default (cluster) — same as IdentityCluster.
func (c *Client) ResolveIdentity(ctx context.Context, purpose, value, mode string) (map[string]any, error) {
	escaped := escapeSQLString(value)
	sql := fmt.Sprintf("RESOLVE_IDENTITY('%s')", escaped)
	if mode != "" {
		sql = fmt.Sprintf("RESOLVE_IDENTITY('%s', MODE => '%s')", escaped, escapeSQLString(mode))
	}
	return c.query(ctx, purpose, sql)
}

// DetectIdentities detects identities in free text via SmartIngest.
func (c *Client) DetectIdentities(ctx context.Context, purpose, text string) (map[string]any, error) {
	sql := fmt.Sprintf("DETECT_IDENTITIES('%s')", escapeSQLString(text))
	return c.query(ctx, purpose, sql)
}

// EraseSubject requests scoped GDPR erasure. Destructive steps are irreversible.
// Controller access revocation is not certified cryptographic erasure; inspect receipt_scope and incomplete copy states.
func (c *Client) EraseSubject(ctx context.Context, purpose, subject, reason string) (map[string]any, error) {
	s := escapeSQLString(subject)
	r := escapeSQLString(reason)
	if reason == "" {
		r = "gdpr-art17-request"
	}
	sql := fmt.Sprintf("ERASE SUBJECT '%s' REASON '%s' CERTIFY", s, r)
	return c.query(ctx, purpose, sql)
}

// ── Sessions & cluster (#967 Tier 2d) ───────────────────────────────

// ExportData bulk-exports all rows of a type (#967 Tier 5c). The response
// Content-Type decides the shape: JSON-shaped exports (json, stix) are
// returned as the decoded object; a text export such as format "csv" or
// "jsonl" is returned as {"type", "format", "content"} with the body as a
// string ("" when the type has no rows). The type and format are routed
// through url.Values so a caller-supplied '&', '?', or '#' cannot smuggle
// extra query params (#3212).
func (c *Client) ExportData(ctx context.Context, objectType, format string) (map[string]any, error) {
	if format == "" {
		format = "json"
	}
	path := encodeGetURL("/v1/export", map[string]string{"type": objectType, "format": format, "purpose": "export"})
	status, body, headers, err := c.rawHTTPRequest(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, errorFromStatus(status, body, "", 0, "", "")
	}
	decoded, err := decodeBodyByMediaType(headers[headerContentType], body)
	if err != nil {
		return nil, fmt.Errorf("relata: decode export: %w", err)
	}
	if obj, ok := decoded.(map[string]any); ok {
		return obj, nil
	}
	return map[string]any{"type": objectType, "format": format, "content": decoded}, nil
}

// decodeBodyByMediaType decodes a success body by its media type (#6778):
// JSON (application/json, *+json, or no type) is unmarshalled, an empty body
// as an empty object; text/* and application/x-ndjson return a string; any
// other type returns the raw bytes.
func decodeBodyByMediaType(contentType string, body []byte) (any, error) {
	media, _, _ := strings.Cut(contentType, ";")
	media = strings.ToLower(strings.TrimSpace(media))
	switch {
	case media == "" || media == "application/json" || strings.HasSuffix(media, "+json"):
		if len(bytes.TrimSpace(body)) == 0 {
			return map[string]any{}, nil
		}
		var v any
		if err := json.Unmarshal(body, &v); err != nil {
			return nil, err
		}
		return v, nil
	case strings.HasPrefix(media, "text/") || media == "application/x-ndjson":
		return string(body), nil
	default:
		return body, nil
	}
}

// SessionDiff views uncommitted session changes.
func (c *Client) SessionDiff(ctx context.Context, sessionID string) (map[string]any, error) {
	var resp map[string]any
	if err := c.get(ctx, "/v1/sessions/"+pathSegment(sessionID)+"/diff", &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SessionCommit commits a session's draft writes.
func (c *Client) SessionCommit(ctx context.Context, sessionID string) (map[string]any, error) {
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/sessions/"+pathSegment(sessionID)+"/commit", map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SessionDiscard discards uncommitted session changes.
func (c *Client) SessionDiscard(ctx context.Context, sessionID string) (map[string]any, error) {
	var resp map[string]any
	if err := c.delete(ctx, "/v1/sessions/"+pathSegment(sessionID)+"/draft", &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ── Entity merge, dedup & identity (#967) ───────────────────────────────────

// IdentityCluster resolves an identity to its full cluster of linked identifiers.
func (c *Client) IdentityCluster(ctx context.Context, purpose, value string) (map[string]any, error) {
	sql := fmt.Sprintf("RESOLVE_IDENTITY('%s', MODE => 'cluster')", escapeSQLString(value))
	return c.query(ctx, purpose, sql)
}

// SameIdentity is a predicate: do two identifiers resolve to the same entity?
// It executes `SAME_IDENTITY('<a>', '<b>')` via `POST /v1/query` and decodes the
// `match` verdict as a boolean (#2246).
func (c *Client) SameIdentity(ctx context.Context, purpose, idA, idB string) (bool, error) {
	sql := fmt.Sprintf("SAME_IDENTITY('%s', '%s')", escapeSQLString(idA), escapeSQLString(idB))
	resp, err := c.query(ctx, purpose, sql)
	if err != nil {
		return false, err
	}
	if data, ok := resp["data"].([]any); ok && len(data) > 0 {
		if row, ok := data[0].(map[string]any); ok {
			if m, ok := row["match"].(bool); ok {
				return m, nil
			}
		}
	}
	return false, nil
}

// FuseIdentities merges two identities — writes an IdentityLink with
// link_type='fused' and returns the merged cluster (#967).
func (c *Client) FuseIdentities(ctx context.Context, purpose, idA, idB string) (map[string]any, error) {
	sql := fmt.Sprintf("FUSE_IDENTITIES('%s', '%s')", escapeSQLString(idA), escapeSQLString(idB))
	return c.query(ctx, purpose, sql)
}

// SplitIdentities unmerges two identities — inverse of FuseIdentities (#967).
func (c *Client) SplitIdentities(ctx context.Context, purpose, idA, idB string) (map[string]any, error) {
	sql := fmt.Sprintf("SPLIT_IDENTITIES('%s', '%s')", escapeSQLString(idA), escapeSQLString(idB))
	return c.query(ctx, purpose, sql)
}

// ── Graph algorithm operators (#967) ─────────────────────────────────────────

// GraphDijkstra finds the shortest path between two entities.
func (c *Client) GraphDijkstra(ctx context.Context, purpose, objectType, from, to string) (map[string]any, error) {
	sql := fmt.Sprintf("GRAPH_DIJKSTRA(%s, FROM => %s, TO => %s)", sqlLiteral(objectType), sqlLiteral(from), sqlLiteral(to))
	return c.query(ctx, purpose, sql)
}

// GraphShortestPathOptions configures the governed GET /v1/graph/shortest-path door.
type GraphShortestPathOptions struct {
	// MaxHops caps the path length. <= 0 omits the param (server default).
	MaxHops int
	// AsOf reads the graph at this valid time (nanoseconds or UTC ISO-8601); "" = now.
	AsOf string
	// AsOfSystem reads the graph at this system time; "" = now.
	AsOfSystem string
}

// GraphShortestPath finds the shortest path via the governed GET /v1/graph/shortest-path
// HTTP door (#2344). Unlike GraphDijkstra (a SQL operator), it exposes MaxHops.
func (c *Client) GraphShortestPath(ctx context.Context, from, to string, opts *GraphShortestPathOptions) (map[string]any, error) {
	params := map[string]string{"from": from, "to": to}
	if opts != nil && opts.MaxHops > 0 {
		params["max_hops"] = strconv.Itoa(opts.MaxHops)
	}
	if opts != nil && opts.AsOf != "" {
		params["as_of"] = opts.AsOf
	}
	if opts != nil && opts.AsOfSystem != "" {
		params["as_of_system"] = opts.AsOfSystem
	}
	var resp map[string]any
	if err := c.get(ctx, encodeGetURL("/v1/graph/shortest-path", params), &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// GraphTraverseOptions configures the governed GET /v1/graph/traverse door.
type GraphTraverseOptions struct {
	// Direction: "out" | "in" | "both" ("" = server default out). The SDK
	// translates these to the server's "outbound" | "inbound" | "any"; the
	// server's own spellings are also accepted unchanged. The server silently
	// treats any other value as matching nothing, so unknown values are
	// rejected client-side.
	Direction string
	// MaxDepth caps the BFS depth. <= 0 omits the param.
	MaxDepth int
	// Limit caps the number of visited nodes. <= 0 omits the param.
	Limit int
	// AsOf reads the graph at this valid time (nanoseconds or UTC ISO-8601); "" = now.
	AsOf string
	// AsOfSystem reads the graph at this system time; "" = now.
	AsOfSystem string
}

// graphTraverseDirections maps the SDK's short direction names to the wire
// vocabulary of GET /v1/graph/traverse (crates/relata-cli/src/serve/graph.rs
// TraverseParams.direction); wire spellings map to themselves.
var graphTraverseDirections = map[string]string{
	"out": "outbound", "in": "inbound", "both": "any",
	"outbound": "outbound", "inbound": "inbound", "any": "any",
}

// GraphTraverse runs a breadth-first traversal via GET /v1/graph/traverse.
func (c *Client) GraphTraverse(ctx context.Context, from string, opts *GraphTraverseOptions) (map[string]any, error) {
	params := map[string]string{"from": from}
	if opts != nil {
		if opts.Direction != "" {
			wire, ok := graphTraverseDirections[opts.Direction]
			if !ok {
				return nil, fmt.Errorf("relata: unknown traverse direction %q; expected out, in, both (or outbound, inbound, any)", opts.Direction)
			}
			params["direction"] = wire
		}
		if opts.MaxDepth > 0 {
			params["max_depth"] = strconv.Itoa(opts.MaxDepth)
		}
		if opts.Limit > 0 {
			params["limit"] = strconv.Itoa(opts.Limit)
		}
		if opts.AsOf != "" {
			params["as_of"] = opts.AsOf
		}
		if opts.AsOfSystem != "" {
			params["as_of_system"] = opts.AsOfSystem
		}
	}
	var resp map[string]any
	if err := c.get(ctx, encodeGetURL("/v1/graph/traverse", params), &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// GraphPageRankOptions configures the optional GraphPageRank tunables. The
// server (`parse_graph_pagerank`) treats both as optional, defaulting DAMPING
// to 0.85 and MAX_ITER to 20 when omitted — leave a field <= 0 (or pass nil)
// to fall back to the server default instead of sending a literal 0 (#2319).
type GraphPageRankOptions struct {
	// Damping is the PageRank damping factor. <= 0 omits the clause (server
	// default 0.85).
	Damping float64
	// MaxIter caps the iteration count. <= 0 omits the clause (server default
	// 20).
	MaxIter int
}

// GraphPageRank computes PageRank centrality. opts may be nil; DAMPING/MAX_ITER
// are only appended to the SQL when explicitly set (#2319 — a Go caller who
// left the zero value in a mandatory int/float arg used to silently send
// "MAX_ITER => 0", not "use the default").
func (c *Client) GraphPageRank(ctx context.Context, purpose, objectType string, opts *GraphPageRankOptions) (map[string]any, error) {
	parts := []string{}
	if opts != nil {
		if opts.Damping > 0 {
			parts = append(parts, fmt.Sprintf("DAMPING => %f", opts.Damping))
		}
		if opts.MaxIter > 0 {
			parts = append(parts, fmt.Sprintf("MAX_ITER => %d", opts.MaxIter))
		}
	}
	sql := fmt.Sprintf("GRAPH_PAGERANK(%s)", sqlLiteral(objectType))
	if len(parts) > 0 {
		sql = fmt.Sprintf("GRAPH_PAGERANK(%s, %s)", sqlLiteral(objectType), strings.Join(parts, ", "))
	}
	return c.query(ctx, purpose, sql)
}

// GraphSCC finds strongly connected components (fraud-ring detection).
func (c *Client) GraphSCC(ctx context.Context, purpose, objectType string) (map[string]any, error) {
	return c.query(ctx, purpose, fmt.Sprintf("GRAPH_SCC(%s)", sqlLiteral(objectType)))
}

// GraphCycles detects cycles in the graph.
func (c *Client) GraphCycles(ctx context.Context, purpose, objectType string) (map[string]any, error) {
	return c.query(ctx, purpose, fmt.Sprintf("GRAPH_CYCLES(%s)", sqlLiteral(objectType)))
}

// GraphCommunity detects communities via label propagation.
func (c *Client) GraphCommunity(ctx context.Context, purpose, objectType string) (map[string]any, error) {
	return c.query(ctx, purpose, fmt.Sprintf("GRAPH_COMMUNITY(%s)", sqlLiteral(objectType)))
}

// GraphNodeSimilarity finds entities similar to a seed node.
func (c *Client) GraphNodeSimilarity(ctx context.Context, purpose, objectType, node string) (map[string]any, error) {
	sql := fmt.Sprintf("GRAPH_NODE_SIMILARITY(%s, NODE => %s)", sqlLiteral(objectType), sqlLiteral(node))
	return c.query(ctx, purpose, sql)
}

// GraphLinkPredict predicts a missing relationship between two nodes (#4633).
// The engine requires both FROM => and TO => — mirrors GraphDijkstra's
// from/to shape.
func (c *Client) GraphLinkPredict(ctx context.Context, purpose, objectType, from, to string) (map[string]any, error) {
	sql := fmt.Sprintf("GRAPH_LINK_PREDICT(%s, FROM => %s, TO => %s)", sqlLiteral(objectType), sqlLiteral(from), sqlLiteral(to))
	return c.query(ctx, purpose, sql)
}

// GraphTriangleCount counts triangles (graph density / cohesion).
func (c *Client) GraphTriangleCount(ctx context.Context, purpose, objectType string) (map[string]any, error) {
	return c.query(ctx, purpose, fmt.Sprintf("TRIANGLE_COUNT(%s)", sqlLiteral(objectType)))
}

// ── Intelligence operators (#967) ────────────────────────────────────────────

// ConvoyDetectOptions configures the optional CONVOY tunables. The server
// treats RADIUS/TIME_TOL/MIN_POINTS as all optional, defaulting to 100.0
// meters / 60 s / 2 points respectively (#2319).
type ConvoyDetectOptions struct {
	// RadiusM is the co-location radius in meters. <= 0 omits the clause
	// (server default 100.0).
	RadiusM float64
	// TimeTolSecs is the time tolerance in seconds. <= 0 omits the clause
	// (server default 60 s).
	TimeTolSecs int
	// MinPoints is the minimum convoy size. <= 0 omits the clause (server
	// default 2).
	MinPoints int
}

// ConvoyDetect finds entities traveling together. opts may be nil to use all
// server defaults.
func (c *Client) ConvoyDetect(ctx context.Context, purpose string, opts *ConvoyDetectOptions) (map[string]any, error) {
	parts := []string{}
	if opts != nil {
		if opts.RadiusM > 0 {
			parts = append(parts, fmt.Sprintf("RADIUS => %f", opts.RadiusM))
		}
		if opts.TimeTolSecs > 0 {
			parts = append(parts, fmt.Sprintf("TIME_TOL => %d", int64(opts.TimeTolSecs)*1_000_000_000))
		}
		if opts.MinPoints > 0 {
			parts = append(parts, fmt.Sprintf("MIN_POINTS => %d", opts.MinPoints))
		}
	}
	sql := "CONVOY()"
	if len(parts) > 0 {
		sql = fmt.Sprintf("CONVOY(%s)", strings.Join(parts, ", "))
	}
	return c.query(ctx, purpose, sql)
}

// Geofence finds entities within a geographic fence.
func (c *Client) Geofence(ctx context.Context, purpose, fence, targetType string) (map[string]any, error) {
	sql := fmt.Sprintf("GEOFENCE(%s, TARGET_TYPE => %s)", sqlLiteral(fence), sqlLiteral(targetType))
	return c.query(ctx, purpose, sql)
}

// query is a helper that posts SQL to /v1/query. An empty purpose falls back
// to the client's DefaultPurpose (#7184); with neither set no purpose is sent.
func (c *Client) query(ctx context.Context, purpose, sql string) (map[string]any, error) {
	if purpose == "" {
		purpose = c.defaultPurpose
	}
	body := map[string]any{"sql": sql}
	if purpose != "" {
		body["purpose"] = purpose
	}
	var resp map[string]any
	if err := c.postJSON(ctx, "/v1/query", body, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// Health calls GET /health and returns the node health status.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var resp HealthResponse
	if err := c.get(ctx, "/health", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Status calls GET /v1/system/status and returns the node operational status.
func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	var resp StatusResponse
	if err := c.get(ctx, "/v1/system/status", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AuditCount calls GET /v1/audit/count and returns the audit log summary.
// If the returned ChainValid field is false, this method also returns
// ErrChainCorrupted so that callers who do not inspect the struct still
// receive an actionable error.
func (c *Client) AuditCount(ctx context.Context) (*AuditCountResponse, error) {
	var resp AuditCountResponse
	if err := c.get(ctx, "/v1/audit/count", &resp); err != nil {
		return nil, err
	}
	if !resp.ChainValid {
		return &resp, ErrChainCorrupted
	}
	return &resp, nil
}

// Stats calls GET /v1/system/stats and returns engine-wide counts for health
// dashboards (records, states, snapshot_rows, log_leaves, tokens).
func (c *Client) Stats(ctx context.Context) (*Stats, error) {
	var resp Stats
	if err := c.get(ctx, "/v1/system/stats", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Version calls GET /version and returns runtime build-info. Useful for
// migration checks and capability negotiation.
func (c *Client) Version(ctx context.Context) (*VersionInfo, error) {
	var resp VersionInfo
	if err := c.get(ctx, "/version", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Ready calls GET /health/ready and returns the 9-condition readiness report.
// On HTTP 503 the server is shedding load; the returned error wraps
// ErrServerError and carries the shed reason in the Message field.
func (c *Client) Ready(ctx context.Context) (*ReadyReport, error) {
	var resp ReadyReport
	if err := c.get(ctx, "/health/ready", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// IngestDocument queues prepared governed rows through POST /v1/ingest/bulk.
// Document extraction and mapping belong in application adapters; each row
// should include _type and a stable _pk. The server admits all types under one
// local task receipt. Queued payloads remain volatile; configured local authority
// records durable intent and confirmed progress, while volatile profiles keep RAM
// status. Queue acceptance does not confirm primary writes, indexing or replication.
func (c *Client) IngestDocument(ctx context.Context, objects []map[string]any, purpose string) (*IngestDocumentResponse, error) {
	if purpose == "" {
		purpose = c.defaultPurpose
	}
	payload := IngestDocumentRequest{
		Objects: objects,
		Queued:  true,
		Purpose: purpose,
	}
	var resp IngestDocumentResponse
	if err := c.postJSON(ctx, "/v1/ingest/bulk", payload, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// IngestDocumentStatus reads local receipt evidence for an ingest
// task from GET /v1/ingest/tasks/{taskID}. Unknown tasks or tenant/origin mismatch
// return not-found; unavailable complete receipt evidence returns an error.
func (c *Client) IngestDocumentStatus(ctx context.Context, taskID string) (*IngestDocumentTaskStatus, error) {
	var resp IngestDocumentTaskStatus
	if err := c.get(ctx, "/v1/ingest/tasks/"+pathSegment(taskID), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AppendEvent synchronously appends one event to an installed schema type
// marked append_only. Exact retries return the original receipt; key reuse
// with a different payload returns a conflict. Requires local persistent WAL.
func (c *Client) AppendEvent(ctx context.Context, req EventAppendRequest) (*EventAppendReceipt, error) {
	var resp EventAppendReceipt
	if err := c.postJSON(ctx, "/v1/ingest/events", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ---- internal helpers -------------------------------------------------------
//
// These accessors are unexported but shared with the typed client modules
// (governance.go, mcp.go, …) so every client reuses one transport, one retry
// loop, one X-Request-ID generator, and one RFC 7807 classifier.

// baseURL returns the configured server base URL. Typed clients use it to
// build absolute paths when they need to step outside the JSON helpers.
func (c *Client) baseURLValue() string { return c.baseURL }

// isAdminOnlyPath reports whether path is mounted only on the loopbound admin
// control-plane listener (RELATA_ADMIN_BIND, default 127.0.0.1:9091) — never
// the main data-plane listener baseURL usually targets. See ADR-0261 and
// crates/relata-cli/src/serve/admin_listener.rs (relatadb/RelataDB#2321).
func isAdminOnlyPath(path string) bool {
	return strings.HasPrefix(path, "/admin/")
}

// effectiveBaseURL resolves the base URL a request to path should target:
// adminBaseURL for /admin/* when configured (ClientOptions.
// AdminBaseURL, #2321), baseURL otherwise — unchanged behaviour when
// AdminBaseURL is unset.
func (c *Client) effectiveBaseURL(path string) string {
	if c.adminBaseURL != "" && isAdminOnlyPath(path) {
		return c.adminBaseURL
	}
	return c.baseURL
}

// httpClient returns the underlying *http.Client. Typed clients (e.g. the S3
// door wrapper) use it for non-JSON or raw streaming requests.
func (c *Client) httpClient() *http.Client { return c.http }

// bearer returns the configured bearer token. Used by clients that open their
// own requests against the shared http client.
func (c *Client) bearer() string { return c.bearerToken }

// tenantID returns the configured X-Relata-Tenant-Id, if any.
func (c *Client) tenantID() string { return c.tenant }

// sharedHeaders returns a copy of the static caller-supplied header bag, for
// clients that build their own requests.
func (c *Client) sharedHeaders() map[string]string {
	if len(c.headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.headers))
	for k, v := range c.headers {
		out[k] = v
	}
	return out
}

// cleartextBearerGuard returns ErrCleartextBearerDisallowed when a request
// targeting urlStr would carry the bearer token over a plaintext http://
// transport to a non-loopback host without an explicit opt-in (#3217).
// Loopback targets (localhost / 127.0.0.1 / ::1) and non-http schemes pass.
func (c *Client) cleartextBearerGuard(urlStr string) error {
	if c.bearerToken == "" || c.allowCleartextBearer {
		return nil
	}
	parsed, err := url.Parse(urlStr)
	if err != nil || parsed.Scheme != "http" {
		return nil
	}
	if isLoopbackHost(parsed.Hostname()) {
		return nil
	}
	return ErrCleartextBearerDisallowed
}

// isLoopbackHost reports whether host is a loopback name or address.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// pathSegment percent-encodes s for safe interpolation into a single URL path
// segment (#3212). url.PathEscape escapes '/', '?', '#', and every other
// reserved/unsafe byte; the extra '&' pass guarantees a caller-supplied '&' can
// never survive verbatim either, so "../", "?", "#", "&" payloads can neither
// traverse the path nor smuggle a query parameter.
func pathSegment(s string) string {
	return strings.ReplaceAll(url.PathEscape(s), "&", "%26")
}

// Close zeroizes the client's bearer token and marks the client destroyed —
// every subsequent request fails closed with ErrClientClosed (#3214). Call it
// when the client is no longer needed so the credential does not linger in
// memory (heap dumps, copies made before Close, …). Safe to call more than
// once; not safe to call concurrently with in-flight requests.
func (c *Client) Close() error {
	c.bearerToken = ""
	c.destroyed = true
	return nil
}

// redactedToken renders a credential for diagnostic output without revealing
// it (#3214).
func redactedToken(tok string) string {
	if tok == "" {
		return "<none>"
	}
	return "<redacted>"
}

// Format implements fmt.Formatter so no fmt verb (%v, %+v, %#v, %s, …) ever
// emits the bearer token (#3214). Go's default struct printing reflects into
// unexported fields, so the redaction must be explicit.
func (c *Client) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "&relata.Client{baseURL:%q tenant:%q actingAs:%q delegatedBy:%q bearer:%s}",
		c.baseURL, c.tenant, c.actingAs, c.delegatedBy, redactedToken(c.bearerToken))
}

// readCapped reads r up to the client's response cap. A body larger than the
// cap returns ErrResponseTooLarge instead of being buffered into memory
// (#3214), so a malicious or buggy server cannot OOM the client.
func (c *Client) readCapped(r io.Reader) ([]byte, error) {
	capLimit := c.maxResponseBytes
	if capLimit <= 0 {
		capLimit = defaultMaxResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, capLimit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > capLimit {
		return nil, ErrResponseTooLarge
	}
	return data, nil
}

// get performs a GET request to path and JSON-decodes the response into out.
func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.doRequest(ctx, http.MethodGet, path, nil, "", out)
}

// postJSON performs a POST request to path with body JSON-encoded from in, and
// JSON-decodes the response into out.
func (c *Client) postJSON(ctx context.Context, path string, in any, out any) error {
	return c.postJSONHeaders(ctx, path, in, out, nil)
}

// postJSONHeaders is postJSON with per-call extra headers (e.g.
// x-query-dialect for #3265). Extra headers are applied after the client's
// static header bag so a per-call value wins.
func (c *Client) postJSONHeaders(ctx context.Context, path string, in any, out any, extraHeaders map[string]string) error {
	data, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("relata: marshal request: %w", err)
	}
	return c.doRequestWithHeaders(ctx, http.MethodPost, path, data, defaultContentType, out, extraHeaders)
}

// delete performs a DELETE request to path and JSON-decodes the response.
func (c *Client) delete(ctx context.Context, path string, out any) error {
	return c.doRequest(ctx, http.MethodDelete, path, nil, "", out)
}

// patchJSON performs a PATCH request to path with a JSON body.
func (c *Client) patchJSON(ctx context.Context, path string, in any, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("relata: marshal request: %w", err)
	}
	return c.doRequest(ctx, http.MethodPatch, path, data, defaultContentType, out)
}

// putJSON performs a PUT request to path with a JSON body.
func (c *Client) putJSON(ctx context.Context, path string, in any, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("relata: marshal request: %w", err)
	}
	return c.doRequest(ctx, http.MethodPut, path, data, defaultContentType, out)
}

// doRequest is the single transport entry point. It builds the request, sets
// the common headers (including a per-request X-Request-ID), executes with
// retry on 502/503/504 + network errors, reads the body, classifies errors via
// RFC 7807 problem+json, and decodes successful responses into out.
func (c *Client) doRequest(ctx context.Context, method, path string, body []byte, contentType string, out any) error {
	return c.doRequestWithHeaders(ctx, method, path, body, contentType, out, nil)
}

// doRequestWithHeaders is doRequest with optional per-call extra headers
// (#3265). Extra headers are applied after the client's static header bag so
// a per-call value wins over the default for the same header name.
func (c *Client) doRequestWithHeaders(ctx context.Context, method, path string, body []byte, contentType string, out any, extraHeaders map[string]string) error {
	url := c.effectiveBaseURL(path) + path
	if c.destroyed {
		return ErrClientClosed
	}
	if err := c.cleartextBearerGuard(url); err != nil {
		return err
	}

	maxAttempts := c.maxRetries
	if maxAttempts > defaultRetryMaxAttempts {
		maxAttempts = defaultRetryMaxAttempts
	}
	// #5689 D06: a bulk ingest gets one Idempotency-Key reused by every
	// attempt, which makes re-sending it safe.
	keyedBulk := isBulkIngest(method, path)
	if keyedBulk {
		keyed, err := withBulkIngestIdempotencyKey(extraHeaders)
		if err != nil {
			return err
		}
		extraHeaders = keyed
	}
	retrySafe := isIdempotent(method) || keyedBulk

	var lastErr error
	var pauseWaited time.Duration
	for attempt := 0; attempt <= maxAttempts; attempt++ {
		// Rewindable body reader per attempt.
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}

		req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
		if err != nil {
			return fmt.Errorf("relata: build request: %w", err)
		}
		if contentType != "" {
			req.Header.Set(headerContentType, contentType)
		}
		c.setHeaders(req)
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			// Network error or timeout. Retry if attempts remain, the
			// context is still live, AND the method is idempotent.
			lastErr = c.classifyTransportError(ctx, err)
			if attempt < maxAttempts && isRetryableTransport(ctx, err) && retrySafe {
				c.sleepBackoff(ctx, attempt)
				continue
			}
			return lastErr
		}

		respBody, readErr := c.readCapped(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			if errors.Is(readErr, ErrResponseTooLarge) {
				return readErr
			}
			lastErr = fmt.Errorf("relata: read body: %w", readErr)
			if attempt < maxAttempts && retrySafe {
				c.sleepBackoff(ctx, attempt)
				continue
			}
			return lastErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if raw, ok := out.(*rawHTTPResponse); ok {
				raw.StatusCode, raw.Body, raw.Headers = resp.StatusCode, respBody, resp.Header.Clone()
				return nil
			}
			if out == nil || len(respBody) == 0 {
				return nil
			}
			if err := json.Unmarshal(respBody, out); err != nil {
				return fmt.Errorf("relata: decode response: %w", err)
			}
			return nil
		}

		// Error status. Retry 502/503/504 if attempts remain AND method is idempotent
		// (a keyed bulk ingest: 502/504 only, see retryableStatusFor).
		rid := resp.Header.Get(headerRequestID)
		retryAfter := parseRetryAfter(resp.Header.Get(headerRetryAfter))
		rerr := errorFromStatus(resp.StatusCode, respBody, rid, retryAfter, path, resp.Header.Get(headerContentType))
		rerr.RateLimitLimit, rerr.RateLimitRemaining, rerr.RateLimitReset = readRateLimitHeaders(resp.Header)
		// #6302: a maintenance-pause 503 is resent for every method after its
		// Retry-After, within the budget; it is not one of the MaxRetries attempts.
		if delay, ok := maintenancePauseDelay(resp.StatusCode, retryAfter, respBody); ok && pauseWaited < c.pauseRetryBudget {
			wait := delay
			if left := c.pauseRetryBudget - pauseWaited; wait > left {
				wait = left
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return rerr
			}
			pauseWaited += wait
			attempt--
			continue
		}
		if retryableStatusFor(method, resp.StatusCode, keyedBulk) && attempt < maxAttempts {
			lastErr = rerr
			c.sleepBackoffWithJitter(ctx, attempt, retryAfter)
			continue
		}
		return rerr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("relata: retries exhausted")
	}
	return lastErr
}

// setHeaders applies the common headers to every outbound request. A
// per-request X-Request-ID is generated unless the caller pinned one in the
// static headers bag, in which case the caller value wins.
func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set(headerAccept, defaultContentType)
	req.Header.Set("User-Agent", userAgent)
	if c.bearerToken != "" {
		req.Header.Set(headerAuthorization, "Bearer "+c.bearerToken)
	}
	if c.tenant != "" {
		req.Header.Set(headerTenant, c.tenant)
	}
	if c.actingAs != "" {
		req.Header.Set(headerActingAs, c.actingAs)
	}
	if c.delegatedBy != "" {
		req.Header.Set(headerDelegatedBy, c.delegatedBy)
	}
	// Caller-supplied headers win over the SDK defaults. This includes a
	// caller-pinned X-Request-ID, which we then do not override.
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	// Auto-generate a per-request X-Request-ID when the caller did not pin one.
	if req.Header.Get(headerRequestID) == "" {
		if id, err := newRequestID(); err == nil {
			req.Header.Set(headerRequestID, id)
		}
	}
}

// classifyTransportError maps a net/http / context error to a *RelataError
// wrapping ErrConnection (for unreachable / timed-out requests) — or
// ErrRedirectRefused when the transport error is our own CheckRedirect
// refusal (net/http wraps it in a *url.Error, so it is not itself equal to
// ErrRedirectRefused; errors.Is unwraps through url.Error to find it) (#3046).
func (c *Client) classifyTransportError(ctx context.Context, err error) *RelataError {
	if errors.Is(err, ErrRedirectRefused) {
		return &RelataError{
			StatusCode: 0,
			Message:    err.Error(),
			Err:        ErrRedirectRefused,
		}
	}
	if ctx.Err() != nil {
		// Context cancellation / deadline — surface as the context error.
		return &RelataError{
			StatusCode: 0,
			Message:    ctx.Err().Error(),
			Err:        ErrConnection,
		}
	}
	return &RelataError{
		StatusCode: 0,
		Message:    err.Error(),
		Err:        ErrConnection,
	}
}

// sleepBackoff sleeps for the exponential backoff (backoff * 2^attempt) unless
// the context is cancelled.
func (c *Client) sleepBackoff(ctx context.Context, attempt int) {
	delay := c.retryBackoff << min(attempt, 6)
	if delay <= 0 {
		delay = c.retryBackoff
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
	}
}

// sleepBackoffWithJitter sleeps for the exponential backoff, honouring a
// server-supplied Retry-After when it is larger than the computed backoff.
func (c *Client) sleepBackoffWithJitter(ctx context.Context, attempt int, retryAfter time.Duration) {
	delay := c.retryBackoff << min(attempt, 6)
	if delay <= 0 {
		delay = c.retryBackoff
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
	}
}

const (
	// defaultPauseRetryBudget is ClientOptions.PauseRetryBudget's default.
	defaultPauseRetryBudget = 30 * time.Second
	pauseRetryMaxDelay      = 5 * time.Second
	pauseRetryMinDelay      = 100 * time.Millisecond
	pauseRetryDefaultDelay  = time.Second
)

// maintenancePauseReasons are the pause_reason values of a node maintenance
// pause (#6302). poisoned and storage_recovering are not maintenance pauses
// and are never resent this way.
var maintenancePauseReasons = map[string]bool{
	"rollover_begin":  true,
	"rollover_commit": true,
	"backup":          true,
	"restore":         true,
}

// maintenancePauseDelay reports how long to wait before resending a request
// refused by a node maintenance pause (#6302): a 503 whose body names a
// maintenance pause_reason with "retryable": true. Such a request reached no
// handler (or wrote nothing), so it is safe to resend for every method. The
// delay is Retry-After, else the body's retry_after_secs, else 1 s, clamped
// to 100 ms..5 s.
func maintenancePauseDelay(status int, retryAfter time.Duration, body []byte) (time.Duration, bool) {
	if status != http.StatusServiceUnavailable {
		return 0, false
	}
	var problem struct {
		PauseReason    string   `json:"pause_reason"`
		Retryable      *bool    `json:"retryable"`
		RetryAfterSecs *float64 `json:"retry_after_secs"`
	}
	if json.Unmarshal(body, &problem) != nil || problem.Retryable == nil || !*problem.Retryable ||
		!maintenancePauseReasons[problem.PauseReason] {
		return 0, false
	}
	delay := retryAfter
	if delay <= 0 {
		delay = pauseRetryDefaultDelay
		if s := problem.RetryAfterSecs; s != nil && *s >= 0 {
			delay = time.Duration(math.Min(*s, pauseRetryMaxDelay.Seconds()) * float64(time.Second))
		}
	}
	// The package's min(int, int) shadows the builtin, so clamp by hand.
	if delay < pauseRetryMinDelay {
		delay = pauseRetryMinDelay
	}
	if delay > pauseRetryMaxDelay {
		delay = pauseRetryMaxDelay
	}
	return delay, true
}

// isRetryableStatus reports whether the HTTP status warrants a retry.
func isRetryableStatus(code int) bool {
	return code == 502 || code == 503 || code == 504
}

// isIdempotent reports whether the HTTP method is safe to retry without
// risk of double-execution (e.g. erase_subject, fuse_identities,
// session_commit). POST/DELETE/PATCH/PUT are NOT retried — parity with
// the Rust and Python SDKs which also skip non-idempotent methods.
func isIdempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// isRetryableTransport reports whether a transport-level error is worth
// retrying. Context cancellation is never retried, nor is a redirect refusal
// (#3046) — retrying would just hit the identical refused redirect again.
func isRetryableTransport(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, ErrRedirectRefused) {
		return false
	}
	return true
}

// readRateLimitHeaders extracts the X-RateLimit-{Limit,Remaining,Reset} quota
// headers (#1321). Returns zeros for any that are absent or unparseable.
func readRateLimitHeaders(h http.Header) (limit, remaining, reset int64) {
	limit, _ = strconv.ParseInt(h.Get(headerRateLimitLimit), 10, 64)
	remaining, _ = strconv.ParseInt(h.Get(headerRateLimitRemaining), 10, 64)
	reset, _ = strconv.ParseInt(h.Get(headerRateLimitReset), 10, 64)
	return
}

// parseRetryAfter parses the Retry-After header (HTTP-date or delta-seconds).
// Returns zero when the header is absent or unparseable.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	// Delta-seconds form.
	if d, err := time.ParseDuration(v + "s"); err == nil {
		return d
	}
	// HTTP-date form.
	if t, err := http.ParseTime(v); err == nil {
		if dur := time.Until(t); dur > 0 {
			return dur
		}
	}
	return 0
}

// newRequestID generates a random version-4 UUID string using crypto/rand,
// with no external dependencies.
func newRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	// RFC 4122 v4 / variant 10xx.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// GraphQL executes a GraphQL query against the governed query path (ADR-220).
//
// gqlQuery is the GraphQL query string; variables and operationName are optional.
// $var references in limit and where are bound server-side (#3260). A referenced
// variable that is missing, null, or wrong-typed is a hard server error (returned
// as an error) — never silently dropped. String values are bound as quoted
// literals, so variable content cannot inject SQL.
// Returns the "data" field on success (a []map[string]any of row objects for a
// query, or a map[string]any for an introspection __schema request). Returns an
// error if the server returns a non-empty "errors" array.
//
// The purpose (WithPurpose, else DefaultPurpose) is sent as the
// x-relata-purpose header, the only place the server reads a GraphQL purpose
// (#7184). With neither set no header is sent and the server applies its
// default purpose. Other QueryOptions are ignored.
func (c *Client) GraphQL(ctx context.Context, gqlQuery string, variables map[string]any, operationName string, opts ...QueryOption) (any, error) {
	cfg := &queryConfig{purpose: c.defaultPurpose}
	for _, opt := range opts {
		opt(cfg)
	}
	var headers map[string]string
	if cfg.purpose != "" {
		headers = map[string]string{"x-relata-purpose": cfg.purpose}
	}
	body := map[string]any{"query": gqlQuery}
	if variables != nil {
		body["variables"] = variables
	}
	if operationName != "" {
		body["operationName"] = operationName
	}
	var resp struct {
		Data   any              `json:"data"`
		Errors []map[string]any `json:"errors"`
	}
	if err := c.postJSONHeaders(ctx, "/v1/graphql", body, &resp, headers); err != nil {
		return nil, err
	}
	if len(resp.Errors) > 0 {
		msg := "graphql error"
		if m, ok := resp.Errors[0]["message"].(string); ok {
			msg = m
		}
		return nil, fmt.Errorf("relata: graphql: %s", msg)
	}
	return resp.Data, nil
}

// SubmitAlert submits an alert to a single persistent node. Exact retries return
// the same identity without republishing best-effort webhook/SSE notifications.
func (c *Client) SubmitAlert(ctx context.Context, req AlertSubmitRequest) (*AlertSubmitReceipt, error) {
	var resp AlertSubmitReceipt
	if err := c.postJSON(ctx, "/v1/alerts", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
