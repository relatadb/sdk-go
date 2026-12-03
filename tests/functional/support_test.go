// Package functional is the Go SDK functional suite against a live Relata
// server (#6900, epic #6885). It implements the shared cross-SDK scenario list
// SDK-01..SDK-22 (#6886); every test is named TestSDKNN_<What> after the
// scenario it covers so the planned coverage check can grep for it.
//
// Configuration (environment):
//
//	RELATA_FUNCTIONAL_URL        data-plane base URL, e.g. http://127.0.0.1:9090
//	                             (falls back to RELATA_URL, then RELATA_HOST)
//	RELATA_FUNCTIONAL_API_KEY    a plain data-plane registry key, no admin role
//	                             (falls back to RELATA_API_KEY, then RELATA_TOKEN)
//	RELATA_SCHEMA_ADMIN_KEY      optional schema-admin key (SDK-15 edge-type
//	                             registration, SDK-22 branches); also read as
//	                             RELATA_FUNCTIONAL_SCHEMA_ADMIN_KEY or
//	                             RELATA_SCHEMA_ADMIN_TOKEN
//	RELATA_FUNCTIONAL_RATE_LIMITED_URL / _API_KEY
//	                             optional throttled node for the 429 checks
//	                             (also RELATA_RATELIMITED_URL); defaults to the
//	                             main server, and the 429 checks skip when no
//	                             request is ever rate-limited
//	RELATA_FUNCTIONAL_EMBEDDER   "1" when the server has an embedding endpoint;
//	                             unset, the embedding flag must be
//	                             lexical-fallback / "no endpoint"
//
// Without the URL and key every live test skips with one reason, so
// `go test ./...` stays server-free. The negative controls
// (TestNegativeControl_*) run offline and always.
//
// Expected failures tied to tickets run through expectGap: the sub-test skips
// with the ticket id while the gap reproduces and fails once it no longer does,
// so the fix PR has to remove the marker.
//
// The plan's recording/fault proxy is an in-process http.RoundTripper here
// (recorder): it sees every attempt the SDK sends, with real headers and
// bodies, and can inject 5xx replies before the request reaches the server.
package functional

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

// purpose is the default purpose every functional client declares.
const purpose = "investigation"

const skipReason = "functional suite needs a live Relata server: set RELATA_FUNCTIONAL_URL and " +
	"RELATA_FUNCTIONAL_API_KEY (#6900; CI server wiring is #6886)"

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

var (
	envURL         = strings.TrimRight(firstEnv("RELATA_FUNCTIONAL_URL", "RELATA_URL", "RELATA_HOST"), "/")
	envKey         = firstEnv("RELATA_FUNCTIONAL_API_KEY", "RELATA_API_KEY", "RELATA_TOKEN")
	envSchemaKey   = firstEnv("RELATA_FUNCTIONAL_SCHEMA_ADMIN_KEY", "RELATA_SCHEMA_ADMIN_KEY", "RELATA_SCHEMA_ADMIN_TOKEN")
	envLimitedURL  = strings.TrimRight(firstEnv("RELATA_FUNCTIONAL_RATE_LIMITED_URL", "RELATA_RATELIMITED_URL"), "/")
	envLimitedKey  = firstEnv("RELATA_FUNCTIONAL_RATE_LIMITED_API_KEY")
	embedderOn     = os.Getenv("RELATA_FUNCTIONAL_EMBEDDER") == "1"
	runID          = newRunID()
	typeNameCleanR = regexp.MustCompile(`[^A-Za-z0-9]`)
)

func newRunID() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%010d", time.Now().UnixNano()%1e10)
	}
	return hex.EncodeToString(b)
}

// live skips the test unless a server is configured.
func live(t *testing.T) {
	t.Helper()
	if envURL == "" || envKey == "" {
		t.Skip(skipReason)
	}
}

// needSchemaAdmin skips the test when no schema-admin key is configured.
func needSchemaAdmin(t *testing.T) {
	t.Helper()
	live(t)
	if envSchemaKey == "" {
		t.Skip("needs a schema-admin key: set RELATA_SCHEMA_ADMIN_KEY (minted with role schema-admin)")
	}
}

// typeName is a per-test, per-run object type, e.g. FnSDK04abcdef0123.
func typeName(t *testing.T) string {
	stem := strings.TrimPrefix(t.Name(), "Test")
	if i := strings.Index(stem, "_"); i > 0 {
		stem = stem[:i]
	}
	return "Fn" + typeNameCleanR.ReplaceAllString(stem, "") + runID
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func must(t *testing.T, err error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func str(v any) string { return fmt.Sprint(v) }

// --------------------------------------------------------------- recorder

// sent is one request attempt as it left the SDK, plus the reply it got.
type sent struct {
	Method, Path, RawQuery string
	Header                 http.Header
	Body                   []byte
	At                     time.Time
	Status                 int
	RespHeader             http.Header
	Injected               bool
}

// fault is an injected reply for the next `times` requests matching path.
type fault struct {
	pathPrefix string
	status     int
	retryAfter string
	body       string
	times      int
}

// recorder is the in-process stand-in for the plan's recording/fault proxy.
type recorder struct {
	mu     sync.Mutex
	base   http.RoundTripper
	reqs   []sent
	faults []*fault
}

func newRecorder() *recorder { return &recorder{base: http.DefaultTransport} }

func (r *recorder) inject(pathPrefix string, status, times int, retryAfter, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.faults = append(r.faults, &fault{pathPrefix: pathPrefix, status: status, times: times, retryAfter: retryAfter, body: body})
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	rec := sent{Method: req.Method, Path: req.URL.Path, RawQuery: req.URL.RawQuery, Header: req.Header.Clone(), Body: body, At: time.Now()}

	r.mu.Lock()
	var hit *fault
	for _, f := range r.faults {
		if f.times > 0 && strings.HasPrefix(req.URL.Path, f.pathPrefix) {
			f.times--
			hit = f
			break
		}
	}
	r.mu.Unlock()

	var resp *http.Response
	if hit != nil {
		h := http.Header{"Content-Type": {"application/problem+json"}}
		if hit.retryAfter != "" {
			h.Set("Retry-After", hit.retryAfter)
		}
		resp = &http.Response{
			StatusCode: hit.status, Status: fmt.Sprintf("%d injected", hit.status), Header: h,
			Body: io.NopCloser(strings.NewReader(hit.body)), ContentLength: int64(len(hit.body)),
			Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		}
		rec.Injected = true
	} else {
		var err error
		resp, err = r.base.RoundTrip(req)
		if err != nil {
			r.record(rec)
			return nil, err
		}
	}
	rec.Status, rec.RespHeader = resp.StatusCode, resp.Header.Clone()
	r.record(rec)
	return resp, nil
}

func (r *recorder) record(s sent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, s)
}

// to returns the recorded attempts whose path starts with prefix.
func (r *recorder) to(prefix string) []sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []sent
	for _, s := range r.reqs {
		if strings.HasPrefix(s.Path, prefix) {
			out = append(out, s)
		}
	}
	return out
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = nil
	r.faults = nil
}

// ---------------------------------------------------------------- clients

type opt func(*relata.ClientOptions)

func withRetries(n int) opt    { return func(o *relata.ClientOptions) { o.MaxRetries = n } }
func withPurpose(p string) opt { return func(o *relata.ClientOptions) { o.DefaultPurpose = p } }

// newClient builds a client for baseURL with key (empty = no credential),
// routed through rec when non-nil. MaxRetries defaults to 0 so a test sees
// exactly what the server said unless it opts in.
func newClient(t *testing.T, baseURL, key string, rec *recorder, opts ...opt) *relata.Client {
	t.Helper()
	o := &relata.ClientOptions{BearerToken: key, DefaultPurpose: purpose, Timeout: 60 * time.Second, AllowCleartextBearer: true}
	if rec != nil {
		o.HTTPClient = &http.Client{Transport: rec, Timeout: 90 * time.Second}
	}
	for _, f := range opts {
		f(o)
	}
	c := relata.New(baseURL, o)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dataClient is the main client: data key, default purpose, optional recorder.
func dataClient(t *testing.T, rec *recorder, opts ...opt) *relata.Client {
	t.Helper()
	live(t)
	return newClient(t, envURL, envKey, rec, opts...)
}

func schemaAdminClient(t *testing.T) *relata.Client {
	t.Helper()
	return newClient(t, envURL, envSchemaKey, nil)
}

// ----------------------------------------------------------------- oracle

// oracleQuery runs sql over raw HTTP (POST /v1/query with the data key), not
// through the SDK, so a defect symmetric in the SDK cannot hide.
func oracleQuery(t *testing.T, sql string) []map[string]any {
	t.Helper()
	rows, err := oracleQueryErr(sql)
	if err != nil {
		t.Fatalf("oracle %q: %v", sql, err)
	}
	return rows
}

func oracleQueryErr(sql string) ([]map[string]any, error) {
	payload, _ := json.Marshal(map[string]any{"sql": sql, "purpose": purpose})
	status, body, _, err := rawHTTP(http.MethodPost, envURL+"/v1/query", envKey, payload)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", status, truncate(body, 300))
	}
	return decodeRows(body)
}

// decodeRows reads the row array of a /v1/query reply ("data" when "rows" is
// a count, otherwise "rows").
func decodeRows(body []byte) ([]map[string]any, error) {
	var wire map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode: %w (%s)", err, truncate(body, 200))
	}
	for _, k := range []string{"data", "rows"} {
		raw, ok := wire[k]
		if !ok {
			continue
		}
		var out []map[string]any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&out) == nil {
			return out, nil
		}
	}
	return nil, fmt.Errorf("no row array in reply: %s", truncate(body, 200))
}

func rawHTTP(method, url, key string, body []byte) (int, []byte, http.Header, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header, err
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}

// waitFor polls fn until ok(result) or timeout and returns the last result.
func waitFor[T any](timeout time.Duration, fn func() T, ok func(T) bool) T {
	deadline := time.Now().Add(timeout)
	for {
		last := fn()
		if ok(last) || time.Now().After(deadline) {
			return last
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// waitOracle polls the oracle until sql returns at least want rows.
func waitOracle(t *testing.T, sql string, want int) []map[string]any {
	t.Helper()
	rows := waitFor(30*time.Second, func() []map[string]any {
		r, err := oracleQueryErr(sql)
		if err != nil {
			return nil
		}
		return r
	}, func(r []map[string]any) bool { return len(r) >= want })
	if len(rows) < want {
		t.Fatalf("oracle %q: want >= %d rows, got %d after 30s", sql, want, len(rows))
	}
	return rows
}

// syncIngest writes rows synchronously (POST /v1/ingest/bulk, upsert,
// durability sync) and fails the test on error.
func syncIngest(t *testing.T, c *relata.Client, ty string, rows []map[string]any) map[string]any {
	t.Helper()
	out, err := relata.NewIngestClient(c).Bulk(ctxT(t), ty, rows, &relata.BulkOptions{OnConflict: "upsert", Durability: "sync"})
	must(t, err, "sync ingest into "+ty)
	return out
}

// ------------------------------------------------------- expected failures

// expectGap runs check in a sub-test. check returns the gap's symptom (nil
// when the behaviour is correct) and uses t.Fatal only for unrelated setup
// failures. While the gap reproduces the sub-test skips naming the ticket; once
// it does not, it fails so the fix PR removes the marker (plan section 3.5).
func expectGap(t *testing.T, ticket string, check func(t *testing.T) error) {
	t.Helper()
	t.Run("expected_failure", func(t *testing.T) {
		if err := check(t); err != nil {
			t.Skipf("known failure %s: %v", ticket, err)
		}
		t.Fatalf("%s no longer reproduces: the gap looks fixed, remove expectGap(%q)", ticket, ticket)
	})
}

// ---------------------------------------------------------------- checks
//
// Value checks return an error instead of failing the test, so the offline
// negative controls can feed them deliberately wrong server responses.

func checkHealth(h *relata.HealthResponse) error {
	if h == nil {
		return errors.New("no health response")
	}
	if h.Status != "ok" || !h.IsHealthy() {
		return fmt.Errorf("node not healthy: %+v", *h)
	}
	if h.NodeID == "" || h.Profile == "" {
		return fmt.Errorf("health must name the node and profile: %+v", *h)
	}
	return nil
}

func checkTaskComplete(st *relata.IngestDocumentTaskStatus, taskID string, want int) error {
	if st == nil {
		return errors.New("no task status")
	}
	if st.TaskID != taskID {
		return fmt.Errorf("task id %q, want %q", st.TaskID, taskID)
	}
	if st.Status != "complete" || st.RowsWritten != want || st.RowsDropped != 0 {
		return fmt.Errorf("want complete with rows_written=%d, rows_dropped=0: %+v", want, *st)
	}
	return nil
}

// replayVolatile are receipt members that legitimately differ on a replay.
var replayVolatile = map[string]bool{
	"idempotent_replay": true, "elapsed_ms": true, "processing_time_ms": true,
	"request_id": true, "replayed": true,
}

// checkReplay: an idempotent retry returns the original receipt, flagged as a
// replay by body member or by the Idempotent-Replay header (replayHeader).
func checkReplay(first, replay map[string]any, replayHeader string) error {
	if replay["idempotent_replay"] != true && !strings.EqualFold(replayHeader, "true") {
		return fmt.Errorf("retry was not a replay: %v (Idempotent-Replay=%q)", replay, replayHeader)
	}
	core := func(m map[string]any) string {
		c := map[string]any{}
		for k, v := range m {
			if !replayVolatile[k] {
				c[k] = v
			}
		}
		b, _ := json.Marshal(c)
		return string(b)
	}
	if len(first) == 0 {
		return fmt.Errorf("original receipt is empty")
	}
	if core(first) != core(replay) {
		return fmt.Errorf("replay receipt differs: %s != %s", core(first), core(replay))
	}
	return nil
}

func checkEmbeddingFlag(f *relata.EmbeddingFlag, embedder bool) error {
	if f == nil {
		return errors.New("result carries no `embedding` flag")
	}
	reason := ""
	if f.Reason != nil {
		reason = *f.Reason
	}
	if embedder {
		if f.Mode != "semantic" || !f.Semantic {
			return fmt.Errorf("embedder configured, want semantic: %+v", *f)
		}
		return nil
	}
	if f.Mode != "lexical-fallback" || f.Semantic || reason != "no endpoint" {
		return fmt.Errorf("no embedder, want lexical-fallback/semantic=false/reason=no endpoint: mode=%q semantic=%v reason=%q", f.Mode, f.Semantic, reason)
	}
	return nil
}

// canonRows renders rows as canonical JSON (numbers as their decimal text,
// keys sorted) so SDK rows and oracle rows compare value for value.
func canonRows(rows []map[string]any) string {
	b, _ := json.Marshal(rows)
	var generic any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	_ = d.Decode(&generic)
	out, _ := json.Marshal(generic)
	return string(out)
}

// checkRowsEqual: the SDK's rows equal the oracle's, types included.
func checkRowsEqual(sdk, oracle []map[string]any) error {
	if a, b := canonRows(sdk), canonRows(oracle); a != b {
		return fmt.Errorf("SDK rows differ from the raw-HTTP oracle:\n  sdk    %s\n  oracle %s", a, b)
	}
	return nil
}
