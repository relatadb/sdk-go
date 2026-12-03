package relata

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// #6922: CreateLink and CreateLinks send relationship properties unchanged.
func TestLinkProperties_SentOnSingleAndBatch(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	c := newTestClient(srv, nil)
	ctx := context.Background()
	props := map[string]any{"since": "2024-01-10", "score": 0.9, "verified": true}
	edge := map[string]any{"link_name": "KNOWS", "source_id": "p1", "source_type": "Person",
		"target_id": "p2", "target_type": "Person", "properties": props}
	if _, err := c.CreateLink(ctx, edge); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateLinks(ctx, []map[string]any{edge}, "", ""); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bodies[0]["properties"], props) {
		t.Fatalf("single: %v", bodies[0])
	}
	sent := bodies[1]["edges"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(sent["properties"], props) {
		t.Fatalf("batch: %v", sent)
	}
}

// #6922: ListLinks sends only the given filters, encoded.
func TestListLinks_SendsOnlyGivenFilters(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/links" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"links":[]}`))
	}))
	defer srv.Close()
	c := newTestClient(srv, nil)
	ctx := context.Background()
	if _, err := c.ListLinks(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListLinks(ctx, &ListLinksOptions{LinkName: "KNOWS", SourceID: "p 1", AsOfSystem: "5", Cursor: "c&1", Limit: 10}); err != nil {
		t.Fatal(err)
	}
	want := []string{"", "as_of_system=5&cursor=c%261&limit=10&link_name=KNOWS&source_id=p+1"}
	if !reflect.DeepEqual(queries, want) {
		t.Fatalf("queries = %q", queries)
	}
}

// #6601: DeleteLink sends valid_to only when given.
func TestDeleteLink_SendsValidToOnlyWhenGiven(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deleted":1}`))
	}))
	defer srv.Close()
	c := newTestClient(srv, nil)
	ctx := context.Background()
	if _, err := c.DeleteLink(ctx, "KNOWS", "p1", "p2"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteLink(ctx, "KNOWS", "p1", "p2", "2025-03-01"); err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[0]["valid_to"]; ok {
		t.Fatalf("plain delete sent valid_to: %v", bodies[0])
	}
	if bodies[1]["valid_to"] != "2025-03-01" {
		t.Fatalf("delete with validTo: %v", bodies[1])
	}
}

// ADR-0321: CreateLinks sends on_conflict only when given.
func TestCreateLinks_SendsOnConflictOnlyWhenGiven(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":1}`))
	}))
	defer srv.Close()
	c := newTestClient(srv, nil)
	ctx := context.Background()
	edge := map[string]any{"link_name": "KNOWS", "source_id": "p1", "source_type": "Person",
		"target_id": "p2", "target_type": "Person"}
	if _, err := c.CreateLinks(ctx, []map[string]any{edge}, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateLinks(ctx, []map[string]any{edge}, "", "", "update"); err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[0]["on_conflict"]; ok {
		t.Fatalf("default sent on_conflict: %v", bodies[0])
	}
	if bodies[1]["on_conflict"] != "update" {
		t.Fatalf("update not sent: %v", bodies[1])
	}
}
