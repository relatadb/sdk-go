package functional

// Agent memory, change feed and files (SDK-17, 18, 19).

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

func recallHas(r relata.RecallResult, id string) bool {
	for _, row := range r.Rows {
		if str(row["id"]) == id {
			return true
		}
	}
	return false
}

// SDK-17 agent memory: remember, recall, forget.
func TestSDK17_AgentMemory(t *testing.T) {
	live(t)
	ctx := ctxT(t)
	m, err := relata.NewMemory(envURL, purpose, &relata.MemoryOptions{BearerToken: envKey, SessionID: "fn-" + runID})
	must(t, err, "NewMemory")

	id, err := m.Add(ctx, "the deploy key rotates on "+runID)
	must(t, err, "remember")
	if id == "" {
		t.Fatal("remember returned no id")
	}
	recall := func() relata.RecallResult {
		r, err := m.SearchDetailed(ctx, "deploy key "+runID, relata.WithTopK(5))
		must(t, err, "recall")
		return r
	}
	got := waitFor(15*time.Second, recall, func(r relata.RecallResult) bool { return recallHas(r, id) })
	if !recallHas(got, id) {
		t.Fatalf("recall within 15s did not return %s: %v", id, got.Rows)
	}
	must(t, checkEmbeddingFlag(got.Embedding, embedderOn), "recall embedding flag")

	_, err = m.Forget(ctx, id)
	must(t, err, "forget")
	after := waitFor(15*time.Second, recall, func(r relata.RecallResult) bool { return !recallHas(r, id) })
	if recallHas(after, id) {
		t.Fatalf("forgotten memory %s still recalled: %v", id, after.Rows)
	}
}

// SDK-18 change feed.
func TestSDK18_ChangeFeed(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)
	obj := relata.NewObjectClient(c)

	start, err := obj.Changes(ctx, relata.ChangesOptions{Type: ty, Start: "latest", Limit: 100})
	var re *relata.RelataError
	if errors.As(err, &re) && (re.StatusCode == 404 || re.StatusCode == 501 || re.StatusCode == 503) {
		t.Skipf("change feed not enabled on this server (RELATA_CHANGE_FEED_ENABLE=true): %v", err)
	}
	must(t, err, "changes start=latest")
	c0 := start.NextCursor
	if c0 == "" {
		t.Fatalf("start=latest returned no cursor: %+v", start)
	}

	var v1 int64
	for _, id := range []string{"c1", "c2", "c3"} {
		out, err := obj.Upsert(ctx, ty, id, map[string]any{"n": 1}, &relata.UpsertOptions{IfAbsent: true})
		must(t, err, "create "+id)
		if id == "c1" {
			v1 = versionOf(t, out)
		}
	}
	_, err = obj.Upsert(ctx, ty, "c1", map[string]any{"n": 2}, &relata.UpsertOptions{ExpectedVersion: &v1})
	must(t, err, "update c1")
	_, err = obj.Delete(ctx, ty, "c2", nil)
	must(t, err, "delete c2")

	// read everything after c0, following pages
	readFrom := func(cur string) ([]relata.ChangeEvent, string) {
		var evs []relata.ChangeEvent
		for i := 0; i < 20; i++ {
			p, err := obj.Changes(ctx, relata.ChangesOptions{Type: ty, Cursor: cur, Limit: 100})
			must(t, err, "changes")
			evs = append(evs, p.Events...)
			if p.NextCursor != "" {
				cur = p.NextCursor
			}
			if !p.HasMore {
				break
			}
		}
		return evs, cur
	}
	var events []relata.ChangeEvent
	var next string
	waitFor(30*time.Second, func() int {
		events, next = readFrom(c0)
		return len(events)
	}, func(n int) bool { return n >= 5 })
	if len(events) != 5 {
		t.Fatalf("want exactly 5 events after c0, got %d: %+v", len(events), events)
	}
	kinds := map[string]int{}
	ids := map[string]bool{}
	for i, e := range events {
		kinds[e.Kind]++
		if ids[e.EventID] {
			t.Fatalf("duplicate eventId %s", e.EventID)
		}
		ids[e.EventID] = true
		if e.Type != ty {
			t.Fatalf("event of another type leaked through the filter: %+v", e)
		}
		if e.Values != nil {
			t.Fatalf("event carries field values without IncludeValues: %+v", e)
		}
		if i > 0 && e.Seq <= events[i-1].Seq {
			t.Fatalf("seq not increasing: %d then %d", events[i-1].Seq, e.Seq)
		}
	}
	if kinds["create"] != 3 || kinds["update"] != 1 || kinds["delete"] != 1 {
		t.Fatalf("want create x3, update, delete; got %v", kinds)
	}
	seqs := make([]int64, len(events))
	for i, e := range events {
		seqs[i] = e.Seq
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	if seqs[len(seqs)-1]-seqs[0] != int64(len(seqs)-1) {
		t.Logf("seq not dense across the filtered page (other writers on this node?): %v", seqs)
	}

	again, _ := readFrom(next)
	if len(again) != 0 {
		t.Fatalf("resuming from nextCursor repeated %d events: %+v", len(again), again)
	}

	_, err = obj.Changes(ctx, relata.ChangesOptions{Type: ty, Cursor: "fn-forged-" + runID})
	if !errors.As(err, &re) || re.StatusCode != 410 {
		t.Fatalf("a forged cursor must be a typed 410, got %T %v", err, err)
	}
}

// SDK-19 files: put, head, get, chunked upload, list, delete.
func TestSDK19_Files(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	f := relata.NewFilesClient(c)
	dir := "functional/" + runID + "/"
	small, big := dir+"small.bin", dir+"big.bin"

	data := make([]byte, 1024)
	_, _ = rand.Read(data)
	meta, err := f.Put(ctx, small, data, nil)
	must(t, err, "put")
	if meta.Key != small || meta.Size != int64(len(data)) {
		t.Fatalf("put metadata: %+v", *meta)
	}
	head, err := f.Head(ctx, small, nil)
	must(t, err, "head")
	if head == nil || head.Size != int64(len(data)) {
		t.Fatalf("head: %+v", head)
	}
	got, err := f.Get(ctx, small, nil)
	must(t, err, "get")
	if sha256.Sum256(got.Bytes) != sha256.Sum256(data) {
		t.Fatal("get returned different bytes than put")
	}

	blob := make([]byte, 12<<20)
	_, _ = rand.Read(blob)
	sum := sha256.Sum256(blob)
	um, err := f.Upload(ctx, big, bytes.NewReader(blob), int64(len(blob)), &relata.UploadOptions{ChunkSize: 4 << 20, SHA256: hex.EncodeToString(sum[:])})
	must(t, err, "chunked upload")
	if um.Size != int64(len(blob)) {
		t.Fatalf("upload metadata: %+v", *um)
	}
	gotBig, err := f.Get(ctx, big, nil)
	must(t, err, "get uploaded")
	if sha256.Sum256(gotBig.Bytes) != sum {
		t.Fatal("uploaded file's sha256 differs")
	}

	lst, err := f.List(ctx, &relata.ListFilesOptions{Prefix: dir, Limit: 10})
	must(t, err, "list")
	if s := str(lst); !strings.Contains(s, "small.bin") || !strings.Contains(s, "big.bin") {
		t.Fatalf("list with prefix misses a file: %v", lst)
	}

	for _, k := range []string{small, big} {
		must(t, f.Delete(ctx, k, nil), "delete "+k)
		h, err := f.Head(ctx, k, nil)
		must(t, err, "head after delete")
		if h != nil {
			t.Fatalf("%s still present after delete: %+v", k, *h)
		}
	}
}
