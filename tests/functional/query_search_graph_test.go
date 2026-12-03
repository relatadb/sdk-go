package functional

// SQL with purpose / AS OF / cursors, search, hybrid search flag, caller
// vector, graph links and purpose propagation (SDK-09 .. SDK-16).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

// SDK-09 query with purpose.
func TestSDK09_QueryWithPurpose(t *testing.T) {
	rec := newRecorder()
	c := dataClient(t, rec)
	ctx := ctxT(t)
	ty := typeName(t)
	syncIngest(t, c, ty, []map[string]any{
		{"_pk": "q1", "name": "Amy", "big": "9007199254740993", "note": nil, "n": 7},
		{"_pk": "q2", "name": "Zed", "big": "18446744073709551615", "note": "x", "n": 8},
	})
	sql := "SELECT _pk, name, big, note, n FROM " + ty + " ORDER BY _pk"
	per := "sdk-func-" + runID

	// (a) rows equal the oracle exactly, types included
	res, err := c.Query(ctx, sql, relata.WithPurpose(per))
	must(t, err, "query with purpose")
	if len(res.Rows) != 2 {
		t.Fatalf("want 2 rows, got %v", res.Rows)
	}
	must(t, checkRowsEqual(res.Rows, oracleQuery(t, sql)), "rows")

	// (b) the per-call purpose overrides the client default on the wire
	q := rec.to("/v1/query")
	var body struct {
		Purpose string `json:"purpose"`
	}
	must(t, json.Unmarshal(q[len(q)-1].Body, &body), "decode sent body")
	if body.Purpose != per {
		t.Fatalf("wire purpose %q, want the per-call %q over the default %q", body.Purpose, per, purpose)
	}

	// (c) informational: no purpose at all
	np := newClient(t, envURL, envKey, nil, withPurpose(""))
	_, err = np.Query(ctx, "SELECT 1")
	t.Logf("SDK-09c (informational, #7179 item 3): query without purpose -> %v (ErrPurposeRequired=%v)", err, errors.Is(err, relata.ErrPurposeRequired))
}

// SDK-10 AS OF SYSTEM TIME reads the earlier version.
func TestSDK10_AsOf(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	syncIngest(t, c, ty, []map[string]any{{"_pk": "x", "v": 1}})
	waitOracle(t, "SELECT v FROM "+ty+" WHERE _pk = 'x'", 1)
	time.Sleep(1200 * time.Millisecond) // whole seconds: step past the row's system_from
	ts := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	time.Sleep(1100 * time.Millisecond)
	syncIngest(t, c, ty, []map[string]any{{"_pk": "x", "v": 2}})

	cur := "SELECT v FROM " + ty + " WHERE _pk = 'x'"
	waitFor(30*time.Second, func() []map[string]any { return oracleQuery(t, cur) },
		func(r []map[string]any) bool { return len(r) == 1 && str(r[0]["v"]) == "2" })
	past := "SELECT v FROM " + ty + " AS OF SYSTEM TIME '" + ts + "' WHERE _pk = 'x'"
	for _, tc := range []struct{ sql, want string }{{past, "1"}, {cur, "2"}} {
		res, err := c.Query(ctx, tc.sql)
		must(t, err, tc.sql)
		oracle := oracleQuery(t, tc.sql)
		must(t, checkRowsEqual(res.Rows, oracle), tc.sql)
		if len(res.Rows) != 1 || str(res.Rows[0]["v"]) != tc.want {
			t.Errorf("%s: want v=%s, got %v (SDK and oracle agree: a server finding, classify against the bitemporal tickets)", tc.sql, tc.want, res.Rows)
		}
	}
}

// SDK-11 pagination and cursors (SQL keyset and links).
func TestSDK11_PaginationCursors(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	syncIngest(t, c, ty, nRows("p", 25))
	waitOracle(t, countSQL(ty), 25)

	seen := map[string]bool{}
	pages := 0
	sql := "SELECT _pk FROM " + ty + " ORDER BY _pk LIMIT 10"
	for {
		res, err := c.Query(ctx, sql)
		must(t, err, sql)
		pages++
		for _, r := range res.Rows {
			pk := str(r["_pk"])
			if seen[pk] {
				t.Fatalf("page %d repeated %s", pages, pk)
			}
			seen[pk] = true
		}
		if res.NextCursor == nil || *res.NextCursor == "" {
			if res.Truncated {
				t.Fatalf("last page is truncated: %+v", res)
			}
			break
		}
		if pages > 5 {
			t.Fatalf("cursor never ends: %d pages", pages)
		}
		sql = "SELECT _pk FROM " + ty + " ORDER BY _pk LIMIT 10 AFTER '" + strings.ReplaceAll(*res.NextCursor, "'", "''") + "'"
	}
	if pages != 3 || len(seen) != 25 {
		t.Fatalf("want 3 pages / 25 distinct rows, got %d pages / %d rows", pages, len(seen))
	}

	// links: one per page through ListLinks cursors
	hub := "hub-" + ty
	link := "follows" + runID
	targets := map[string]bool{}
	for i := 0; i < 3; i++ {
		tgt := fmt.Sprintf("t%d-%s", i, ty)
		targets[tgt] = true
		_, err := c.CreateLink(ctx, map[string]any{"link_name": link, "source_id": hub, "source_type": ty, "target_id": tgt, "target_type": ty})
		must(t, err, "create link")
	}
	got := map[string]bool{}
	cursor := ""
	for i := 0; i < 10; i++ {
		page, err := c.ListLinks(ctx, &relata.ListLinksOptions{LinkName: link, SourceID: hub, Limit: 1, Cursor: cursor})
		must(t, err, "list links")
		links, _ := page["links"].([]any)
		if len(links) > 1 {
			t.Fatalf("limit 1 returned %d links", len(links))
		}
		for _, l := range links {
			tgt := str(l.(map[string]any)["target_id"])
			if got[tgt] {
				t.Fatalf("a link page repeated %s", tgt)
			}
			got[tgt] = true
		}
		next, _ := page["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if !reflect.DeepEqual(got, targets) {
		t.Fatalf("link pages: got %v, want %v", got, targets)
	}
}

// seedDocs writes three documents, one holding the unique token; returns it.
func seedDocs(t *testing.T, c *relata.Client, ty string) string {
	t.Helper()
	tok := "tok" + runID
	syncIngest(t, c, ty, []map[string]any{
		{"_pk": "d1", "content": "graviton pulsar accretion disk spin rate"},
		{"_pk": "d2", "content": "the " + tok + " marker sits in this document"},
		{"_pk": "d3", "content": "the chef simmered a rich tomato sauce"},
	})
	waitOracle(t, countSQL(ty), 3)
	return tok
}

// SDK-12 full-text search.
func TestSDK12_FullTextSearch(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	tok := seedDocs(t, c, ty)
	res := waitFor(30*time.Second, func() *relata.SearchResponse {
		r, err := c.Search(ctx, tok, ty, relata.WithSearchLimit(5))
		must(t, err, "search")
		return r
	}, func(r *relata.SearchResponse) bool { return len(r.Hits) > 0 })
	if len(res.Hits) == 0 || res.Hits[0].ID != "d2" {
		t.Fatalf("want d2 first within 30s, got %+v", res.Hits)
	}
}

// slogCapture records slog warnings while installed as the default logger.
type slogCapture struct {
	mu   sync.Mutex
	msgs []string
}

func (h *slogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *slogCapture) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Level >= slog.LevelWarn {
		h.msgs = append(h.msgs, r.Message)
	}
	return nil
}
func (h *slogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *slogCapture) WithGroup(string) slog.Handler      { return h }
func (h *slogCapture) has(sub string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

// SDK-13 hybrid search with no embedder: the embedding.mode flag.
func TestSDK13_HybridSearchEmbeddingFlag(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	tok := seedDocs(t, c, ty)

	capture := &slogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(prev) })

	sql := "HYBRID_SEARCH FROM " + ty + " QUERY '" + tok + "' LIMIT 5"
	res := waitFor(30*time.Second, func() *relata.QueryResult {
		r, err := c.Query(ctx, sql)
		must(t, err, sql)
		return r
	}, func(r *relata.QueryResult) bool { return len(r.Rows) > 0 })
	if !strings.Contains(str(res.Rows), "d2") {
		t.Fatalf("HYBRID_SEARCH did not return the seeded row d2: %v", res.Rows)
	}
	must(t, checkEmbeddingFlag(res.Embedding, embedderOn), "embedding flag")
	if !embedderOn && !capture.has("lexical fallback") {
		t.Errorf("no slog warning for a lexical-fallback result")
	}

	t.Run("typed_HybridSearch", func(t *testing.T) {
		expectGap(t, "#7184 item 4", func(t *testing.T) error {
			rows, err := relata.NewVectorClient(c).HybridSearch(ctx, ty, tok, &relata.HybridSearchOptions{K: 5, Purpose: purpose})
			must(t, err, "VectorClient.HybridSearch")
			if len(rows) == 0 {
				t.Fatal("VectorClient.HybridSearch returned no rows")
			}
			if out := reflect.TypeOf(relata.NewVectorClient(c).HybridSearch).Out(0); out == reflect.TypeOf([]map[string]any(nil)) {
				return fmt.Errorf("VectorClient.HybridSearch returns %s: the embedding flag is dropped", out)
			}
			return nil
		})
	})
}

// SDK-14 search with a caller-supplied query vector.
func TestSDK14_CallerQueryVector(t *testing.T) {
	rec := newRecorder()
	c := dataClient(t, rec)
	ctx := ctxT(t)
	ty := typeName(t)
	tok := seedDocs(t, c, ty)
	vec := []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8}
	res, err := c.Query(ctx, "HYBRID_SEARCH FROM "+ty+" QUERY '"+tok+"' LIMIT 5", relata.WithQueryVector(vec, "sdk-func-model"))
	must(t, err, "hybrid search with a caller vector")
	if res.Embedding == nil || res.Embedding.Mode != "caller-vector" {
		t.Fatalf("want embedding.mode caller-vector, got %+v", res.Embedding)
	}
	q := rec.to("/v1/query")
	var body map[string]any
	must(t, json.Unmarshal(q[len(q)-1].Body, &body), "decode sent body")
	if v, ok := body["query_vector"].([]any); !ok || len(v) != len(vec) {
		t.Fatalf("query_vector not on the wire: %v", body)
	}
}

// pathMentions reports whether any PATHS_BETWEEN row names id.
func pathMentions(rows []map[string]any, id string) bool {
	for _, r := range rows {
		for _, v := range r {
			if strings.Contains(str(v), id) {
				return true
			}
		}
	}
	return false
}

// SDK-15 graph links and PATHS_BETWEEN.
func TestSDK15_GraphLinksPathsBetween(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	link := "knows" + runID
	a, b, cc := "pa-"+ty, "pb-"+ty, "pc-"+ty
	syncIngest(t, c, ty, []map[string]any{{"_pk": a}, {"_pk": b}, {"_pk": cc}})

	if envSchemaKey != "" {
		_, err := schemaAdminClient(t).RegisterEdgeType(ctx, ty, ty, link)
		must(t, err, "register edge type (schema-admin)")
	} else {
		t.Log("RELATA_SCHEMA_ADMIN_KEY unset: edge-type registration leg not run")
	}
	mk := func(s, d string) map[string]any {
		return map[string]any{"link_name": link, "source_id": s, "source_type": ty, "target_id": d, "target_type": ty}
	}
	for _, e := range [][2]string{{a, b}, {b, cc}} {
		out, err := c.CreateLink(ctx, mk(e[0], e[1]))
		must(t, err, "create link")
		if out["status"] != "created" {
			t.Fatalf("create link %v: %v", e, out)
		}
	}
	listed, err := c.ListLinks(ctx, &relata.ListLinksOptions{LinkName: link})
	must(t, err, "list links")
	if ls, _ := listed["links"].([]any); len(ls) != 2 {
		t.Fatalf("want 2 links, got %v", listed)
	}

	pb := relata.PathsBetween(a, cc, 4).Purpose(purpose)
	paths := waitFor(20*time.Second, func() []map[string]any {
		r, err := pb.Execute(ctx, c)
		must(t, err, pb.SQL())
		return r.Rows
	}, func(r []map[string]any) bool { return pathMentions(r, b) })
	if !pathMentions(paths, b) {
		t.Fatalf("no path a->c through b: %v", paths)
	}
	must(t, checkRowsEqual(paths, oracleQuery(t, pb.SQL())), "paths")

	del, err := c.DeleteLink(ctx, link, b, cc)
	must(t, err, "delete link")
	if str(del["deleted"]) != "1" {
		t.Fatalf("delete link: %v", del)
	}
	after := waitFor(20*time.Second, func() []map[string]any {
		r, err := pb.Execute(ctx, c)
		must(t, err, pb.SQL())
		return r.Rows
	}, func(r []map[string]any) bool { return !pathMentions(r, cc) })
	if pathMentions(after, cc) {
		t.Fatalf("path to c survives deleting b->c: %v", after)
	}
	must(t, checkRowsEqual(after, oracleQuery(t, pb.SQL())), "paths after delete")
}

// SDK-16 purpose propagation on GraphQL and graph helpers.
func TestSDK16_PurposePropagation(t *testing.T) {
	live(t)
	ctx := ctxT(t)
	def := "sdk-gql-" + runID

	t.Run("a_graphql_sends_purpose", func(t *testing.T) {
		// Unticketed for Go: plan section 4 "to file" (same defect as #7183 item 1).
		expectGap(t, "unticketed: Go graphql() sends no x-relata-purpose (cf. #7183 item 1)", func(t *testing.T) error {
			rec := newRecorder()
			c := newClient(t, envURL, envKey, rec, withPurpose(def))
			if _, err := c.GraphQL(ctx, "{ __typename }", nil, ""); err != nil {
				t.Logf("graphql call: %v", err)
			}
			g := rec.to("/v1/graphql")
			if len(g) == 0 {
				t.Fatal("graphql sent no request")
			}
			if got := g[0].Header.Get("X-Relata-Purpose"); got != def {
				return fmt.Errorf("x-relata-purpose %q, want the client default %q", got, def)
			}
			return nil
		})
	})

	t.Run("b_graph_helper_default_purpose", func(t *testing.T) {
		expectGap(t, "#7184 item 1", func(t *testing.T) error {
			rec := newRecorder()
			c := newClient(t, envURL, envKey, rec, withPurpose(def))
			if _, err := c.GraphShortestPath(ctx, "fn-a-"+runID, "fn-b-"+runID, nil); err != nil {
				t.Logf("shortest path call: %v", err)
			}
			g := rec.to("/v1/graph/shortest-path")
			if len(g) == 0 {
				t.Fatal("GraphShortestPath sent no request")
			}
			q, _ := url.ParseQuery(g[0].RawQuery)
			if q.Get("purpose") != def && g[0].Header.Get("X-Relata-Purpose") != def {
				return fmt.Errorf("purpose query=%q header=%q, want the client default %q", q.Get("purpose"), g[0].Header.Get("X-Relata-Purpose"), def)
			}
			return nil
		})
	})
}
