package relata

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Matcher selects the subgraph matcher used for multi-hop Cypher patterns
// (#1189). The server executes such patterns with the VF3
// subgraph-isomorphism engine, falling back to chained BFS when a pattern is
// outside VF3's supported subset (e.g. unbounded * variable-length paths).
type Matcher string

// Matcher selection values (#1189).
const (
	// MatcherAuto lets the server choose the matcher (no hint injected).
	MatcherAuto Matcher = "auto"
	// MatcherVf3 forces the VF3 subgraph-isomorphism matcher.
	MatcherVf3 Matcher = "vf3"
	// MatcherBfs forces the chained-BFS matcher.
	MatcherBfs Matcher = "bfs"
)

// QueryOption is a functional option applied to a single Query call.
// Options override the defaults set on ClientOptions.
type QueryOption func(*queryConfig)

// queryConfig holds the per-call settings resolved from QueryOptions.
type queryConfig struct {
	purpose string
	timeout time.Duration
	dialect string
	matcher Matcher

	queryVector      []float64
	queryVectorModel string
}

// WithQueryVector supplies a ready query embedding for HYBRID_SEARCH /
// RAG_RETRIEVE (ADR-0309); the server then makes no embedding call. model is
// the tag the vector was produced with ("" omits it).
//
//	client.Query(ctx, sql, relata.WithQueryVector(vec, "text-embedding-3-small"))
func WithQueryVector(vector []float64, model string) QueryOption {
	return func(cfg *queryConfig) {
		cfg.queryVector = vector
		cfg.queryVectorModel = model
	}
}

// WithMatcher sets the subgraph-matcher hint for a single query call (#1189).
// MatcherVf3 / MatcherBfs prefix the outgoing query text with a
// /*+ matcher=… hint comment the Cypher translator understands;
// MatcherAuto (the default) sends the query unchanged.
//
//	client.Query(ctx, cypher, relata.WithMatcher(relata.MatcherVf3))
func WithMatcher(m Matcher) QueryOption {
	return func(cfg *queryConfig) {
		cfg.matcher = m
	}
}

// injectMatcherHint prefixes sql with the matcher hint comment (#1189).
// An empty matcher or MatcherAuto returns sql unchanged.
func injectMatcherHint(sql string, m Matcher) (string, error) {
	switch m {
	case "", MatcherAuto:
		return sql, nil
	case MatcherVf3:
		return "/*+ matcher=vf3 */ " + sql, nil
	case MatcherBfs:
		return "/*+ matcher=bfs */ " + sql, nil
	default:
		return "", fmt.Errorf("relata: invalid matcher %q: must be auto, vf3, or bfs", string(m))
	}
}

// WithPurpose sets the purpose token for a single query call. This overrides
// the DefaultPurpose configured on the Client. It is recorded for audit and
// checked by policy; a strict-mode server refuses an unregistered purpose.
//
//	client.Query(ctx, sql, relata.WithPurpose("audit"))
func WithPurpose(purpose string) QueryOption {
	return func(cfg *queryConfig) {
		cfg.purpose = purpose
	}
}

// WithDialect sets the query-language override sent as the x-query-dialect
// header (#3265). Accepted values: "sql", "cypher", "gql". An empty string
// (the default) omits the header and lets the server auto-detect (a
// MATCH-prefixed body is treated as Cypher).
//
// GQL (ISO/IEC 39075) is header-selected only — never auto-detected. GQL
// errors surface as *RelataError carrying the GQL-status code in the message
// (42G04 syntax → HTTP 400, 0A501 unsupported feature → HTTP 501).
//
//	client.Query(ctx,
//	    "MATCH (n:Person) WHERE n.age > 35 RETURN n.name ORDER BY n.age DESC LIMIT 5",
//	    relata.WithPurpose("analytics"), relata.WithDialect("gql"))
func WithDialect(dialect string) QueryOption {
	return func(cfg *queryConfig) {
		cfg.dialect = dialect
	}
}

// WithTimeout sets a per-query HTTP timeout that overrides the client-level
// timeout. Useful for long-running graph traversal or full-corpus BM25 queries.
//
//	client.Query(ctx, sql, relata.WithTimeout(2*time.Minute))
func WithTimeout(d time.Duration) QueryOption {
	return func(cfg *queryConfig) {
		cfg.timeout = d
	}
}

// QueryBuilder assembles a Relata SQL query using a fluent API and executes it
// against a Client. Use NewQuery to start a builder chain.
//
// Example:
//
//	result, err := relata.NewQuery("SELECT * FROM Person").
//	    Purpose("investigation").
//	    Where("name LIKE 'Ahmed%'").
//	    AsOf("2025-01-01").
//	    WithProvenance().
//	    Limit(20).
//	    Execute(ctx, client)
type QueryBuilder struct {
	baseSQL      string
	purpose      string
	whereClauses []string
	asOf         string
	withProv     bool
	limitVal     int
	timeout      time.Duration
}

// NewQuery creates a QueryBuilder with the given base SQL statement.
// The base SQL may be a complete statement or a fragment that the builder
// will augment with WHERE, AS OF, WITH PROVENANCE, and LIMIT clauses.
//
// Important: if the base SQL already contains a LIMIT clause, calling Limit()
// on the builder appends a second LIMIT which may produce a server error.
// Supply either a fragment or a complete statement — not both.
func NewQuery(sql string) *QueryBuilder {
	return &QueryBuilder{
		baseSQL: sql,
	}
}

// Purpose sets the mandatory purpose token for this query.
// This is equivalent to passing WithPurpose as a QueryOption to client.Query.
func (b *QueryBuilder) Purpose(purpose string) *QueryBuilder {
	b.purpose = purpose
	return b
}

// Where appends a WHERE predicate. Multiple calls are ANDed together.
// If the base SQL already contains a WHERE clause the builder prepends AND
// so the predicates compose correctly.
//
//	relata.NewQuery("SELECT * FROM PhoneCall").
//	    Where("duration_s > 300").
//	    Where("direction = 'outgoing'")
//	// → SELECT * FROM PhoneCall WHERE duration_s > 300 AND direction = 'outgoing'
func (b *QueryBuilder) Where(predicate string) *QueryBuilder {
	b.whereClauses = append(b.whereClauses, predicate)
	return b
}

// AsOf sets the bi-temporal point-in-time clause. timestamp may be an RFC 3339
// string or any format accepted by the Relata SQL parser.
//
//	.AsOf("2025-06-01T00:00:00Z")
//	.AsOf("2025-06-01")   // date-only; interpreted as midnight UTC
func (b *QueryBuilder) AsOf(timestamp string) *QueryBuilder {
	b.asOf = timestamp
	return b
}

// WithProvenance requests PROV-O lineage columns on every result row.
// The returned rows will include additional columns:
//
//	_source, _collector, _method, _confidence, _observed_at, _recorded_at
//
// This maps to the WITH PROVENANCE SQL clause (SPECS §5.9).
func (b *QueryBuilder) WithProvenance() *QueryBuilder {
	b.withProv = true
	return b
}

// Limit sets the maximum number of rows returned. n must be positive.
// This appends "LIMIT n" to the generated SQL.
func (b *QueryBuilder) Limit(n int) *QueryBuilder {
	b.limitVal = n
	return b
}

// Timeout sets a per-execution HTTP timeout, overriding the client default.
func (b *QueryBuilder) Timeout(d time.Duration) *QueryBuilder {
	b.timeout = d
	return b
}

// SQL returns the fully assembled SQL string that will be sent to the server.
// Call this to inspect the generated query before executing it.
func (b *QueryBuilder) SQL() string {
	base := strings.TrimRight(b.baseSQL, " \t\n\r;")
	var sb strings.Builder

	// AS OF belongs directly after FROM <Type> (before WHERE) per the Relata
	// grammar `FROM <Type> [AS OF '<ts>'] … WHERE …`; the server rejects it
	// after WHERE. The timestamp is escaped into a contained literal (#3211).
	asOf := ""
	if b.asOf != "" {
		asOf = fmt.Sprintf(" AS OF '%s'", escapeSQLString(b.asOf))
	}
	if loc := fromTypeRE.FindStringIndex(base); asOf != "" && loc != nil &&
		(loc[1] == len(base) || (base[loc[1]] != '(' && base[loc[1]] != '.')) {
		sb.WriteString(base[:loc[1]])
		sb.WriteString(asOf)
		sb.WriteString(base[loc[1]:])
		asOf = ""
	} else {
		sb.WriteString(base)
	}

	// WHERE clauses
	if len(b.whereClauses) > 0 {
		upper := strings.ToUpper(b.baseSQL)
		if strings.Contains(upper, " WHERE ") {
			sb.WriteString(" AND ")
		} else {
			sb.WriteString(" WHERE ")
		}
		sb.WriteString(strings.Join(b.whereClauses, " AND "))
	}

	// Base SQL with no plain `FROM <Type>` (a table function, say): keep the
	// previous trailing placement.
	sb.WriteString(asOf)

	// LIMIT
	if b.limitVal > 0 {
		sb.WriteString(fmt.Sprintf(" LIMIT %d", b.limitVal))
	}

	// WITH PROVENANCE is a trailing modifier: the server rejects it before
	// WHERE/LIMIT.
	if b.withProv {
		sb.WriteString(" WITH PROVENANCE")
	}

	return sb.String()
}

// fromTypeRE finds `FROM <Type>` (a plain identifier, not a table function).
var fromTypeRE = regexp.MustCompile(`(?i)\bFROM\s+[A-Za-z_][A-Za-z0-9_]*`)

// Execute assembles the SQL and executes it against client, returning the
// result set. The purpose set via Purpose() overrides the client's
// DefaultPurpose; with neither set, no purpose is sent.
func (b *QueryBuilder) Execute(ctx context.Context, client *Client) (*QueryResult, error) {
	opts := []QueryOption{}
	if b.purpose != "" {
		opts = append(opts, WithPurpose(b.purpose))
	}
	if b.timeout > 0 {
		opts = append(opts, WithTimeout(b.timeout))
	}
	return client.Query(ctx, b.SQL(), opts...)
}

// ---- convenience constructors for common Relata operator patterns -----------

// PathsBetween builds a PATHS_BETWEEN query between two entity IDs.
// maxHops controls the traversal depth; recommended values are 2–6.
//
//	result, err := relata.PathsBetween("entity-123", "entity-456", 4).
//	    Purpose("investigation").
//	    Execute(ctx, client)
func PathsBetween(fromID, toID string, maxHops int) *QueryBuilder {
	sql := fmt.Sprintf(
		"SELECT * FROM PATHS_BETWEEN('%s', '%s', max_hops => %d)",
		escapeSQLString(fromID), escapeSQLString(toID), maxHops,
	)
	return NewQuery(sql)
}

// MatchFace builds a MATCH_FACE operator query for biometric face search.
// imageRef is a reference understood by the Relata face-search backend
// (e.g. a stored object key or a base64-encoded JPEG fragment).
// topK limits the number of candidate matches returned.
//
//	result, err := relata.MatchFace("s3://faces/suspect-front.jpg", 10).
//	    Purpose("investigation").
//	    AsOf("2025-01-01").
//	    Execute(ctx, client)
func MatchFace(imageRef string, topK int) *QueryBuilder {
	sql := fmt.Sprintf(
		"SELECT * FROM MATCH_FACE('%s', top_k => %d)",
		escapeSQLString(imageRef), topK,
	)
	return NewQuery(sql)
}

// LookupIdentity builds a LOOKUP_IDENTITY query to resolve any canonical
// identifier (phone number, Aadhaar, IMEI, IP address, …) through the
// IdentityIndex.
//
//	result, err := relata.LookupIdentity("+919876543210").
//	    Purpose("investigation").
//	    Execute(ctx, client)
func LookupIdentity(identifier string) *QueryBuilder {
	sql := fmt.Sprintf("SELECT * FROM LOOKUP_IDENTITY('%s')", escapeSQLString(identifier))
	return NewQuery(sql)
}

// HybridSearch builds a HYBRID_SEARCH full-text + vector retrieval query against
// the given object type. query is the natural-language search string;
// topK limits results.
//
// #3211: objectType is validated against the identifier allowlist (it lands in
// a FROM clause, so escaping cannot protect it) and query is escaped into a
// contained literal. The error return is a deliberate breaking change — the
// previous signature pasted both raw.
//
//	result, err := relata.HybridSearch("Person", "Ahmed Khalil Karachi", 25).
//	    Purpose("analysis").
//	    Execute(ctx, client)
func HybridSearch(objectType, query string, topK int) (*QueryBuilder, error) {
	if err := validateIdentifier(objectType, "object_type"); err != nil {
		return nil, err
	}
	// The server parses hybrid retrieval as its own statement; the earlier
	// "SELECT *, HYBRID_SCORE(...) AS score" form was rejected as a parse error.
	sql := fmt.Sprintf("HYBRID_SEARCH FROM %s QUERY '%s' LIMIT %d", objectType, escapeSQLString(query), topK)
	return NewQuery(sql), nil
}
