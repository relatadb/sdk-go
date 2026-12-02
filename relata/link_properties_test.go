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
