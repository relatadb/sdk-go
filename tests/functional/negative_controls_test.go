package functional

// Negative controls (plan section 3.4): the suite's value checks reject
// deliberately wrong server responses. These run offline, with no server: a
// canned http.RoundTripper feeds a wrong wire body through the real SDK decode
// path and the shared check must return an error, so the live tests built on
// those checks cannot pass vacuously. Covers the fixed subset SDK-01, 04, 08
// (row values), 12/17 (embedding flag) and SDK-07 (replay).

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

type canned string

func (c canned) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(string(c))), ContentLength: int64(len(c)), Request: req,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}, nil
}

func offlineClient(t *testing.T, body string) *relata.Client {
	t.Helper()
	c := relata.New("http://relata.invalid", &relata.ClientOptions{
		DefaultPurpose: purpose, HTTPClient: &http.Client{Transport: canned(body)},
	})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func wantCheckFails(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: the check accepted a deliberately wrong response", what)
	}
}

func TestNegativeControl_Health(t *testing.T) {
	ctx := context.Background()
	h, err := offlineClient(t, `{"status":"degraded","profile":"free","node_id":"n1"}`).Health(ctx)
	must(t, err, "decode")
	wantCheckFails(t, "degraded node", checkHealth(h))
	h, err = offlineClient(t, `{"status":"ok","profile":"free","node_id":"n1"}`).Health(ctx)
	must(t, err, "decode")
	must(t, checkHealth(h), "a healthy node must pass")
}

func TestNegativeControl_TaskRowsWritten(t *testing.T) {
	ctx := context.Background()
	st, err := offlineClient(t, `{"task_id":"t1","status":"complete","rows_total":21,"rows_written":20,"rows_dropped":0}`).IngestDocumentStatus(ctx, "t1")
	must(t, err, "decode")
	wantCheckFails(t, "rows_written off by one", checkTaskComplete(st, "t1", 21))
	st, err = offlineClient(t, `{"task_id":"t1","status":"complete","rows_total":21,"rows_written":21,"rows_dropped":0}`).IngestDocumentStatus(ctx, "t1")
	must(t, err, "decode")
	must(t, checkTaskComplete(st, "t1", 21), "a complete task must pass")
}

func TestNegativeControl_RowValueVsOracle(t *testing.T) {
	ctx := context.Background()
	res, err := offlineClient(t, `{"rows":[{"_pk":"o1","name":"second","n":2}],"row_count":1}`).Query(ctx, "SELECT 1")
	must(t, err, "decode")
	oracle, err := decodeRows([]byte(`{"rows":[{"_pk":"o1","name":"first","n":2}]}`))
	must(t, err, "oracle decode")
	wantCheckFails(t, "corrupted row value", checkRowsEqual(res.Rows, oracle))
	same, err := decodeRows([]byte(`{"rows":[{"n":2,"_pk":"o1","name":"second"}]}`))
	must(t, err, "oracle decode")
	must(t, checkRowsEqual(res.Rows, same), "equal rows must pass")
}

func TestNegativeControl_EmbeddingFlag(t *testing.T) {
	ctx := context.Background()
	sql := "HYBRID_SEARCH FROM T QUERY 'x' LIMIT 1"
	noFlag, err := offlineClient(t, `{"rows":[{"a":1}]}`).Query(ctx, sql)
	must(t, err, "decode")
	wantCheckFails(t, "missing flag", checkEmbeddingFlag(noFlag.Embedding, false))
	sem, err := offlineClient(t, `{"rows":[{"a":1}],"embedding":{"mode":"semantic","semantic":true,"model":"m:1","reason":null}}`).Query(ctx, sql)
	must(t, err, "decode")
	wantCheckFails(t, "claims semantic with no embedder", checkEmbeddingFlag(sem.Embedding, false))
	fb, err := offlineClient(t, `{"rows":[{"a":1}],"embedding":{"mode":"lexical-fallback","semantic":false,"model":null,"reason":"no endpoint"}}`).Query(ctx, sql)
	must(t, err, "decode")
	must(t, checkEmbeddingFlag(fb.Embedding, false), "a lexical fallback must pass")
}

func TestNegativeControl_Replay(t *testing.T) {
	first := map[string]any{"inserted": 2.0, "updated": 0.0}
	wantCheckFails(t, "second write, no replay flag", checkReplay(first, map[string]any{"inserted": 2.0, "updated": 0.0}, ""))
	wantCheckFails(t, "flagged but different receipt", checkReplay(first, map[string]any{"inserted": 1.0, "updated": 1.0, "idempotent_replay": true}, ""))
	must(t, checkReplay(first, map[string]any{"inserted": 2.0, "updated": 0.0, "idempotent_replay": true}, ""), "a true replay must pass")
	must(t, checkReplay(first, map[string]any{"inserted": 2.0, "updated": 0.0}, "true"), "a header-flagged replay must pass")
}
