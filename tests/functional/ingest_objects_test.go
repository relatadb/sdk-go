package functional

// Ingest (queued + task polling, durability, idempotency) and object CRUD
// (SDK-04, 05, 06, 07, 08).

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

func countSQL(ty string) string { return "SELECT _pk FROM " + ty }

func nRows(prefix string, n int) []map[string]any {
	rows := make([]map[string]any, n)
	for i := range rows {
		rows[i] = map[string]any{"_pk": fmt.Sprintf("%s%02d", prefix, i), "qty": i}
	}
	return rows
}

// SDK-04 queued ingest + task polling.
func TestSDK04_QueuedIngestTaskPolling(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	objs := nRows("r", 21)
	for _, o := range objs {
		o["_type"] = ty
	}
	ack, err := c.IngestDocument(ctx, objs, purpose)
	must(t, err, "ingest document")
	if ack.TaskID == "" || ack.RowsQueued != 21 {
		t.Fatalf("want task_id and rows_queued=21: %+v", *ack)
	}
	st := waitFor(30*time.Second, func() *relata.IngestDocumentTaskStatus {
		s, err := c.IngestDocumentStatus(ctx, ack.TaskID)
		must(t, err, "task status")
		return s
	}, func(s *relata.IngestDocumentTaskStatus) bool {
		return s.Status != "pending" && s.Status != "queued" && s.Status != "running"
	})
	must(t, checkTaskComplete(st, ack.TaskID, 21), "task")
	if got := waitOracle(t, countSQL(ty), 21); len(got) != 21 {
		t.Fatalf("oracle reads %d rows, want 21", len(got))
	}
}

// SDK-05 synchronous bulk with durability "sync" on the envelope route.
func TestSDK05_SyncBulkEnvelope(t *testing.T) {
	rec := newRecorder()
	c := dataClient(t, rec)
	ty := typeName(t)
	out, err := relata.NewIngestClient(c).Bulk(ctxT(t), ty, nRows("s", 5),
		&relata.BulkOptions{IdempotencyKey: "fn-sdk05-" + runID, Durability: "sync"})
	must(t, err, "sync bulk")
	if str(out["inserted"]) != "5" {
		t.Fatalf("want inserted=5: %v", out)
	}
	if _, queued := out["task_id"]; queued {
		t.Fatalf("a sync receipt carries no task_id: %v", out)
	}
	if d := str(out["durability"]); d != "local_wal_sync" {
		t.Fatalf("durability %q, want local_wal_sync on the persistent node: %v", d, out)
	}
	sent := rec.to("/v1/ingest")
	if len(sent) != 1 || sent[0].Path != "/v1/ingest/bulk" || sent[0].Header.Get("X-Relata-Durability") != "sync" {
		t.Fatalf("want one POST /v1/ingest/bulk with X-Relata-Durability: sync, got %+v", sent)
	}
	// no polling: a synchronous write is readable at once
	if got := oracleQuery(t, countSQL(ty)); len(got) != 5 {
		t.Fatalf("oracle reads %d rows right after the sync receipt, want 5", len(got))
	}
}

// SDK-06 durability "sync" on plain bulk (no envelope option). Go sends the
// header but routes plain Bulk to the queued POST /v1/ingest (#7184).
func TestSDK06_SyncDurabilityPlainBulk(t *testing.T) {
	rec := newRecorder()
	c := dataClient(t, rec)
	ty := typeName(t)
	expectGap(t, "#7184", func(t *testing.T) error {
		out, err := relata.NewIngestClient(c).Bulk(ctxT(t), ty, nRows("p", 3), &relata.BulkOptions{Durability: "sync"})
		sent := rec.to("/v1/ingest")
		if err != nil {
			if len(sent) == 0 {
				return nil // (b) refused before sending: acceptable
			}
			t.Fatalf("plain sync bulk: %v", err)
		}
		path := ""
		if len(sent) > 0 {
			path = sent[len(sent)-1].Path
		}
		if _, queued := out["task_id"]; queued || path == "/v1/ingest" {
			return fmt.Errorf("durability=sync got a queued receipt on %s: %v", path, out)
		}
		if got := oracleQuery(t, countSQL(ty)); len(got) != 3 {
			return fmt.Errorf("sync receipt but oracle reads %d rows, want 3", len(got))
		}
		return nil
	})
}

// SDK-07 idempotency-key retry.
func TestSDK07_IdempotencyRetry(t *testing.T) {
	live(t)
	ctx := ctxT(t)
	ty := typeName(t)
	batch := nRows("i", 4)

	t.Run("a_same_key_same_body_replays", func(t *testing.T) {
		rec := newRecorder()
		ing := relata.NewIngestClient(dataClient(t, rec))
		key := "fn-sdk07a-" + runID
		first, err := ing.Bulk(ctx, ty, batch, &relata.BulkOptions{IdempotencyKey: key, Durability: "sync"})
		must(t, err, "first")
		if str(first["inserted"]) != "4" {
			t.Fatalf("first receipt: %v", first)
		}
		replay, err := ing.Bulk(ctx, ty, batch, &relata.BulkOptions{IdempotencyKey: key, Durability: "sync"})
		must(t, err, "replay")
		sent := rec.to("/v1/ingest/bulk")
		if len(sent) != 2 {
			t.Fatalf("want 2 requests on the wire, got %d", len(sent))
		}
		must(t, checkReplay(first, replay, sent[1].RespHeader.Get("Idempotent-Replay")), "replay")
		if got := oracleQuery(t, countSQL(ty)); len(got) != 4 {
			t.Fatalf("oracle reads %d rows after the replay, want 4", len(got))
		}
	})

	t.Run("b_same_key_other_body_conflicts", func(t *testing.T) {
		ty := ty + "B"
		ing := relata.NewIngestClient(dataClient(t, nil))
		key := "fn-sdk07b-" + runID
		_, err := ing.Bulk(ctx, ty, batch[:1], &relata.BulkOptions{IdempotencyKey: key, Durability: "sync"})
		must(t, err, "first")
		_, err = ing.Bulk(ctx, ty, []map[string]any{{"_pk": "i00", "qty": 99}}, &relata.BulkOptions{IdempotencyKey: key, Durability: "sync"})
		var re *relata.RelataError
		if !errors.Is(err, relata.ErrConflict) || !errors.As(err, &re) || re.StatusCode != 409 {
			t.Fatalf("want ErrConflict 409, got %T %v", err, err)
		}
		if !strings.Contains(re.Code+re.TypeURL, "idempotency") {
			t.Errorf("409 problem does not name idempotency-conflict: code=%q type=%q", re.Code, re.TypeURL)
		}
	})

	t.Run("c_no_key_resend_upserts", func(t *testing.T) {
		ty := ty + "C"
		c := dataClient(t, nil)
		syncIngest(t, c, ty, batch)
		again := nRows("i", 4)
		for _, r := range again {
			r["qty"] = 100
		}
		_, err := relata.NewIngestClient(c).Bulk(ctx, ty, again, nil)
		must(t, err, "re-send without a key")
		sql := "SELECT _pk, qty FROM " + ty
		rows := waitFor(30*time.Second, func() []map[string]any { return oracleQuery(t, sql) }, func(r []map[string]any) bool {
			for _, x := range r {
				if str(x["qty"]) != "100" {
					return false
				}
			}
			return len(r) > 0
		})
		if len(rows) != 4 {
			t.Fatalf("re-sending the same _pk rows must upsert: oracle reads %d rows, want 4: %v", len(rows), rows)
		}
	})

	t.Run("d_auto_key_reused_on_transport_retry", func(t *testing.T) {
		ty := ty + "D"
		rec := newRecorder()
		c := dataClient(t, rec, withRetries(1))
		rec.inject("/v1/ingest/bulk", 502, 1, "", `{"type":"about:blank","title":"Bad Gateway","status":502}`)
		_, err := relata.NewIngestClient(c).Bulk(ctx, ty, nRows("d", 2), &relata.BulkOptions{OnConflict: "upsert", Durability: "sync"})
		must(t, err, "bulk through one injected 502")
		sent := rec.to("/v1/ingest/bulk")
		if len(sent) != 2 {
			t.Fatalf("want 2 attempts (502 then served), got %d", len(sent))
		}
		k1, k2 := sent[0].Header.Get("Idempotency-Key"), sent[1].Header.Get("Idempotency-Key")
		if k1 == "" || k1 != k2 {
			t.Fatalf("retry must reuse the automatic Idempotency-Key: %q then %q", k1, k2)
		}
	})
}

// SDK-08 object CRUD + conditional write.
func TestSDK08_ObjectCRUDConditional(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	obj := relata.NewObjectClient(c)

	created, err := obj.Upsert(ctx, ty, "o1", map[string]any{"name": "first", "n": 1}, &relata.UpsertOptions{IfAbsent: true})
	must(t, err, "create")
	v1 := versionOf(t, created)
	got, err := obj.Get(ctx, ty, "o1")
	must(t, err, "get")
	if got == nil || got["name"] != "first" || str(got["_version"]) != str(v1) {
		t.Fatalf("get after create: %v (version %d)", got, v1)
	}
	if o := oracleQuery(t, "SELECT name FROM "+ty+" WHERE _pk = 'o1'"); len(o) != 1 || o[0]["name"] != "first" {
		t.Fatalf("oracle after create: %v", o)
	}

	up, err := obj.Upsert(ctx, ty, "o1", map[string]any{"name": "second", "n": 2}, &relata.UpsertOptions{ExpectedVersion: &v1})
	must(t, err, "conditional upsert at the current version")
	v2 := versionOf(t, up)
	if v2 <= v1 {
		t.Fatalf("version must advance: %d -> %d", v1, v2)
	}
	if o := oracleQuery(t, "SELECT name FROM "+ty+" WHERE _pk = 'o1'"); len(o) != 1 || o[0]["name"] != "second" {
		t.Fatalf("oracle after update: %v", o)
	}

	_, err = obj.Upsert(ctx, ty, "o1", map[string]any{"name": "stale"}, &relata.UpsertOptions{ExpectedVersion: &v1})
	var re *relata.RelataError
	if !errors.Is(err, relata.ErrPreconditionFailed) || !errors.As(err, &re) || re.StatusCode != 412 {
		t.Fatalf("stale write: want ErrPreconditionFailed 412, got %T %v", err, err)
	}
	if re.CurrentVersion == nil || *re.CurrentVersion != v2 {
		t.Fatalf("412 must carry current_version=%d: %+v", v2, re)
	}
	if o := oracleQuery(t, "SELECT name FROM "+ty+" WHERE _pk = 'o1'"); len(o) != 1 || o[0]["name"] != "second" {
		t.Fatalf("a refused stale write changed the row: %v", o)
	}

	_, err = obj.Delete(ctx, ty, "o1", nil)
	must(t, err, "delete")
	gone := waitFor(15*time.Second, func() map[string]any {
		g, err := obj.Get(ctx, ty, "o1")
		must(t, err, "get after delete")
		return g
	}, func(g map[string]any) bool { return g == nil })
	if gone != nil {
		t.Fatalf("object still readable after delete: %v", gone)
	}
	if o := oracleQuery(t, "SELECT name FROM "+ty+" WHERE _pk = 'o1'"); len(o) != 0 {
		t.Fatalf("oracle still reads the deleted object: %v", o)
	}
}
