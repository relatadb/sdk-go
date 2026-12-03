package relata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// #7184: client-correctness fixes, asserted on the request actually sent.

type recordedRequest struct {
	path   string
	header http.Header
	body   map[string]any
}

func recordingServer7184(t *testing.T, reply string) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		seen = append(seen, recordedRequest{path: r.URL.Path, header: r.Header.Clone(), body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), seen...)
	}
}

func TestGraphHelpers_FallBackToDefaultPurpose(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"data":[]}`)
	c := newTestClient(srv, &ClientOptions{DefaultPurpose: "fraud"})
	ctx := context.Background()
	if _, err := c.GraphSCC(ctx, "", "Person"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GraphDijkstra(ctx, "", "Person", "a", "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GraphPageRank(ctx, "", "Person", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SameIdentity(ctx, "", "a", "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GraphSCC(ctx, "audit", "Person"); err != nil {
		t.Fatal(err)
	}
	want := []string{"fraud", "fraud", "fraud", "fraud", "audit"}
	got := seen()
	if len(got) != len(want) {
		t.Fatalf("requests = %d, want %d", len(got), len(want))
	}
	for i, r := range got {
		if r.body["purpose"] != want[i] {
			t.Fatalf("request %d purpose = %v, want %q", i, r.body["purpose"], want[i])
		}
	}
}

func TestGraphHelpers_NoPurposeAnywhereSendsNone(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"data":[]}`)
	c := newTestClient(srv, nil)
	if _, err := c.GraphSCC(context.Background(), "", "Person"); err != nil {
		t.Fatal(err)
	}
	if _, ok := seen()[0].body["purpose"]; ok {
		t.Fatalf("purpose sent although none is configured: %v", seen()[0].body)
	}
}

func TestQuery_NoPurposeIsSentWithoutOne(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"rows":[]}`)
	c := newTestClient(srv, nil)
	if _, err := c.Query(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("Query without purpose: %v", err)
	}
	if _, err := c.QueryWithParams(context.Background(), "SELECT * FROM T WHERE id = $1", []any{1}); err != nil {
		t.Fatalf("QueryWithParams without purpose: %v", err)
	}
	for i, r := range seen() {
		if _, ok := r.body["purpose"]; ok {
			t.Fatalf("request %d carries a purpose: %v", i, r.body)
		}
	}
}

func TestQueryWithParams_HonoursDialectAndQueryVector(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"rows":[]}`)
	c := newTestClient(srv, &ClientOptions{DefaultPurpose: "p"})
	_, err := c.QueryWithParams(context.Background(), "SELECT * FROM T WHERE id = $1", []any{1},
		WithDialect("sql"), WithQueryVector([]float64{0.5, 1}, "m1"))
	if err != nil {
		t.Fatal(err)
	}
	r := seen()[0]
	if r.header.Get("x-query-dialect") != "sql" {
		t.Fatalf("x-query-dialect = %q", r.header.Get("x-query-dialect"))
	}
	if r.body["query_vector_model"] != "m1" || r.body["purpose"] != "p" {
		t.Fatalf("body = %v", r.body)
	}
	if vec, _ := r.body["query_vector"].([]any); len(vec) != 2 {
		t.Fatalf("query_vector = %v", r.body["query_vector"])
	}
}

func TestGraphQL_SendsPurposeHeader(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"data":[]}`)
	c := newTestClient(srv, &ClientOptions{DefaultPurpose: "audit"})
	ctx := context.Background()
	if _, err := c.GraphQL(ctx, "{ Person { id } }", nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GraphQL(ctx, "{ Person { id } }", nil, "", WithPurpose("fraud")); err != nil {
		t.Fatal(err)
	}
	got := seen()
	if got[0].path != "/v1/graphql" || got[0].header.Get("x-relata-purpose") != "audit" {
		t.Fatalf("first call: path %q header %q", got[0].path, got[0].header.Get("x-relata-purpose"))
	}
	if got[1].header.Get("x-relata-purpose") != "fraud" {
		t.Fatalf("per-call purpose header = %q", got[1].header.Get("x-relata-purpose"))
	}
	if _, ok := got[0].body["purpose"]; ok {
		t.Fatalf("purpose must travel in the header, not the body: %v", got[0].body)
	}
}

func TestGraphQL_NoPurposeNoHeader(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"data":[]}`)
	c := newTestClient(srv, nil)
	if _, err := c.GraphQL(context.Background(), "{ Person { id } }", nil, ""); err != nil {
		t.Fatal(err)
	}
	if h := seen()[0].header.Get("x-relata-purpose"); h != "" {
		t.Fatalf("x-relata-purpose = %q, want absent", h)
	}
}

func TestBulk_PlainRouteSendsSyncDurability(t *testing.T) {
	srv, seen := recordingServer7184(t, `{"rows_queued":1}`)
	ing := NewIngestClient(newTestClient(srv, &ClientOptions{DefaultPurpose: "etl"}))
	_, err := ing.Bulk(context.Background(), "Order", []map[string]any{{"_pk": "o1"}},
		&BulkOptions{Durability: "sync"})
	if err != nil {
		t.Fatal(err)
	}
	r := seen()[0]
	if r.path != "/v1/ingest" {
		t.Fatalf("path = %q, want the plain /v1/ingest door", r.path)
	}
	if r.header.Get("X-Relata-Durability") != "sync" {
		t.Fatalf("X-Relata-Durability = %q", r.header.Get("X-Relata-Durability"))
	}
}

func TestQuota429_IsErrQuotaExceeded(t *testing.T) {
	for _, tc := range []struct {
		body      string
		wantQuota bool
	}{
		{`{"type":"about:blank","status":429,"code":"quota-exceeded","detail":"q"}`, true},
		{`{"type":"about:blank","status":429,"code":"upload-quota-exceeded","detail":"q"}`, true},
		{`{"type":"about:blank","status":429,"code":"REL_QUOTA","detail":"q"}`, true},
		{`{"type":"https://docs.relata.dev/errors/quota-exceeded","status":429,"detail":"q"}`, true},
		{`{"type":"about:blank","status":429,"code":"rate-limited","detail":"slow"}`, false},
	} {
		body := tc.body
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, body)
		}))
		c := newTestClient(srv, &ClientOptions{DefaultPurpose: "p"})
		_, err := c.Query(context.Background(), "SELECT 1")
		srv.Close()
		if !errors.Is(err, ErrRateLimited) {
			t.Fatalf("%s: err %v should match ErrRateLimited", tc.body, err)
		}
		if got := errors.Is(err, ErrQuotaExceeded); got != tc.wantQuota {
			t.Fatalf("%s: errors.Is(err, ErrQuotaExceeded) = %v, want %v", tc.body, got, tc.wantQuota)
		}
	}
}
