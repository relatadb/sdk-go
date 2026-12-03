package functional

// Connect, auth, typed error mapping and retry behaviour (SDK-01, 02, 03, 20).

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	relata "github.com/relatadb/sdk-go/v3/relata"
)

// SDK-01 connect, health, version.
func TestSDK01_ConnectHealthVersion(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)

	h, err := c.Health(ctx)
	must(t, err, "health")
	must(t, checkHealth(h), "health")

	rdy, err := c.Ready(ctx)
	must(t, err, "ready")
	if !rdy.IsReady || rdy.Status == "" {
		t.Fatalf("ready report: %+v", *rdy)
	}

	v, err := c.Version(ctx)
	must(t, err, "version")
	status, body, _, err := rawHTTP(http.MethodGet, envURL+"/version", envKey, nil)
	must(t, err, "raw GET /version")
	if status != http.StatusOK {
		t.Fatalf("raw GET /version: HTTP %d %s", status, truncate(body, 200))
	}
	var raw struct {
		Version string `json:"version"`
	}
	must(t, json.Unmarshal(body, &raw), "decode raw /version")
	if v.Version == "" || v.Version != raw.Version {
		t.Fatalf("SDK version %q != raw /version %q", v.Version, raw.Version)
	}
}

// SDK-02 authentication failure: 401 / 403 as RFC 9457 problems, typed errors,
// key never echoed. Two bad attempts only (auth lockout threshold is 5 per IP).
func TestSDK02_AuthFailure(t *testing.T) {
	live(t)
	ctx := ctxT(t)
	badKey := "fn-not-a-real-key-" + runID

	for _, tc := range []struct{ name, key string }{{"wrong_key", badKey}, {"no_key", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecorder()
			c := newClient(t, envURL, tc.key, rec)
			_, err := c.Query(ctx, "SELECT 1")
			if !errors.Is(err, relata.ErrUnauthorized) {
				t.Fatalf("want ErrUnauthorized, got %T %v", err, err)
			}
			var re *relata.RelataError
			if !errors.As(err, &re) || re.StatusCode != 401 {
				t.Fatalf("want *RelataError 401, got %+v", err)
			}
			if re.TypeURL == "" {
				t.Errorf("401 problem carries no `type`: %+v", re)
			}
			q := rec.to("/v1/query")
			if len(q) != 1 || q[0].Status != 401 {
				t.Fatalf("want one 401 on the wire, got %+v", q)
			}
			if ct := q[0].RespHeader.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
				t.Errorf("401 Content-Type %q, want application/problem+json", ct)
			}
			if tc.key != "" && strings.Contains(err.Error(), tc.key) {
				t.Errorf("error message echoes the key: %v", err)
			}
		})
	}

	t.Run("data_key_on_schema_route_is_403", func(t *testing.T) {
		c := dataClient(t, nil)
		_, err := c.CreateSchemaBranch(ctx, "fnb403"+runID, "main")
		if !errors.Is(err, relata.ErrForbidden) {
			t.Fatalf("want ErrForbidden (403) for the data key on a schema-changing route, got %T %v", err, err)
		}
		if strings.Contains(err.Error(), envKey) {
			t.Errorf("error message echoes the key: %v", err)
		}
	})
}

// SDK-03 error mapping: one typed error per status, with status, problem
// fields and X-Request-ID preserved.
func TestSDK03_ErrorMapping(t *testing.T) {
	c := dataClient(t, nil)
	ctx := ctxT(t)
	ty := typeName(t)

	problem := func(t *testing.T, err error, sentinel error, statuses ...int) *relata.RelataError {
		t.Helper()
		var re *relata.RelataError
		if !errors.As(err, &re) {
			t.Fatalf("want *RelataError, got %T %v", err, err)
		}
		okStatus := false
		for _, s := range statuses {
			okStatus = okStatus || re.StatusCode == s
		}
		if !okStatus {
			t.Fatalf("want HTTP %v, got %d (%s / %s)", statuses, re.StatusCode, re.Code, re.Message)
		}
		if sentinel != nil && !errors.Is(err, sentinel) {
			t.Fatalf("HTTP %d does not wrap %v: %+v", re.StatusCode, sentinel, re)
		}
		if re.RequestID == "" {
			t.Errorf("HTTP %d lost the X-Request-ID", re.StatusCode)
		}
		if re.TypeURL == "" && re.Code == "" {
			t.Errorf("HTTP %d carries no problem type/code: %+v", re.StatusCode, re)
		}
		return re
	}

	t.Run("400_malformed_sql", func(t *testing.T) {
		_, err := c.Query(ctx, "SELEC broken FROM WHERE")
		re := problem(t, err, nil, 400, 422)
		if re.StatusCode == 422 && !errors.Is(err, relata.ErrValidation) {
			t.Fatalf("422 must wrap ErrValidation: %+v", re)
		}
		t.Logf("malformed SQL answered HTTP %d code=%q (pin on first run)", re.StatusCode, re.Code)
	})

	t.Run("404_not_found", func(t *testing.T) {
		_, err := c.TypeDetail(ctx, "FnNoSuchType"+runID)
		problem(t, err, relata.ErrNotFound, 404)
		// ObjectClient.Get maps a missing object to (nil, nil) by design.
		got, err := relata.NewObjectClient(c).Get(ctx, ty, "missing")
		if err != nil || got != nil {
			t.Fatalf("ObjectClient.Get on a missing id: want (nil, nil), got %v %v", got, err)
		}
	})

	t.Run("409_idempotency_conflict", func(t *testing.T) {
		ing := relata.NewIngestClient(c)
		key := "fn-409-" + runID
		_, err := ing.Bulk(ctx, ty, []map[string]any{{"_pk": "a", "qty": 1}}, &relata.BulkOptions{IdempotencyKey: key, Durability: "sync"})
		must(t, err, "first keyed bulk")
		_, err = ing.Bulk(ctx, ty, []map[string]any{{"_pk": "a", "qty": 99}}, &relata.BulkOptions{IdempotencyKey: key, Durability: "sync"})
		problem(t, err, relata.ErrConflict, 409)
	})

	t.Run("412_stale_version", func(t *testing.T) {
		obj := relata.NewObjectClient(c)
		created, err := obj.Upsert(ctx, ty, "v1", map[string]any{"n": 1}, &relata.UpsertOptions{IfAbsent: true})
		must(t, err, "create-only upsert")
		v := versionOf(t, created)
		_, err = obj.Upsert(ctx, ty, "v1", map[string]any{"n": 2}, &relata.UpsertOptions{ExpectedVersion: &v})
		must(t, err, "conditional upsert at the current version")
		_, err = obj.Upsert(ctx, ty, "v1", map[string]any{"n": 3}, &relata.UpsertOptions{ExpectedVersion: &v})
		re := problem(t, err, relata.ErrPreconditionFailed, 412)
		if re.CurrentVersion == nil || *re.CurrentVersion <= v {
			t.Fatalf("412 must carry a newer current_version than %d: %+v", v, re)
		}
	})

	t.Run("429_rate_limited", func(t *testing.T) {
		re := burstUntil429(t)
		problem(t, re, relata.ErrRateLimited, 429)
		if !errors.Is(re, relata.ErrQuotaExhausted) {
			t.Fatal("ErrQuotaExhausted must alias ErrRateLimited")
		}
	})

	t.Run("5xx_injected", func(t *testing.T) {
		rec := newRecorder()
		rc := newClient(t, envURL, envKey, rec)
		rec.inject("/v1/query", 500, 1, "", `{"type":"about:blank","title":"Internal Server Error","status":500,"code":"internal"}`)
		_, err := rc.Query(ctx, "SELECT 1")
		var re *relata.RelataError
		if !errors.Is(err, relata.ErrServerError) || !errors.As(err, &re) || re.StatusCode != 500 {
			t.Fatalf("want ErrServerError 500, got %T %v", err, err)
		}
		if re.Code != "internal" {
			t.Errorf("problem code not preserved: %+v", re)
		}
	})
}

// versionOf reads the object "version" the conditional object doors return.
func versionOf(t *testing.T, m map[string]any) int64 {
	t.Helper()
	f, ok := m["version"].(float64)
	if !ok || f <= 0 {
		t.Fatalf("no version in %v", m)
	}
	return int64(f)
}

// burstUntil429 bursts the (preferably throttled) node until it answers 429,
// counting calls and wire attempts; skips if it never does. The client has
// MaxRetries 3 so an automatic retry of a 429 would show on the wire.
func burstUntil429(t *testing.T) error {
	t.Helper()
	live(t)
	base, key, budget := envURL, envKey, 400
	if envLimitedURL != "" {
		base, budget = envLimitedURL, 50
		if envLimitedKey != "" {
			key = envLimitedKey
		}
	}
	rec := newRecorder()
	c := newClient(t, base, key, rec, withRetries(3))
	ctx := ctxT(t)
	for i := 0; i < budget; i++ {
		_, err := c.TypeDetail(ctx, "FnRateLimitProbe")
		if err == nil || errors.Is(err, relata.ErrNotFound) {
			continue
		}
		var re *relata.RelataError
		if errors.As(err, &re) && re.StatusCode == 429 {
			if calls, wire := i+1, len(rec.to("/")); wire != calls {
				t.Errorf("a 429 was retried automatically: %d calls, %d wire attempts", calls, wire)
			}
			// leave the node usable for whatever runs next
			t.Cleanup(func() { time.Sleep(min(re.RetryAfter, 10*time.Second) + 200*time.Millisecond) })
			return err
		}
		t.Fatalf("burst probe: %v", err)
	}
	t.Skipf("server never answered 429 in %d requests; point RELATA_FUNCTIONAL_RATE_LIMITED_URL at a node with RELATA_RATE_LIMIT_RPS=1", budget)
	return nil
}

// pauseBody is a maintenance-pause 503 body the SDKs resend after Retry-After.
const pauseBody = `{"type":"about:blank","title":"Service Unavailable","status":503,"pause_reason":"rollover_begin","retryable":true}`

// SDK-20 rate-limit and 503 retry behaviour.
func TestSDK20_RateLimitAndRetry(t *testing.T) {
	live(t)
	ctx := ctxT(t)
	ty := typeName(t)

	t.Run("a_429_typed_not_retried", func(t *testing.T) {
		err := burstUntil429(t)
		var re *relata.RelataError
		if !errors.Is(err, relata.ErrRateLimited) || !errors.As(err, &re) {
			t.Fatalf("want ErrRateLimited, got %T %v", err, err)
		}
		if re.RetryAfter <= 0 {
			t.Fatalf("429 without RetryAfter: %+v", re)
		}
	})

	// pauseLeg injects 2 maintenance-pause 503s on prefix and runs call with
	// the default retry settings; it returns the call error and the attempts.
	pauseLeg := func(t *testing.T, prefix string, call func(*relata.Client) error) (error, []sent) {
		rec := newRecorder()
		c := newClient(t, envURL, envKey, rec, withRetries(0))
		rec.inject(prefix, 503, 2, "1", pauseBody)
		err := call(c)
		return err, rec.to(prefix)
	}
	checkPauseAttempts := func(att []sent) error {
		if len(att) != 3 {
			return errors.New("want 3 attempts (2 paused + 1 served), got " + str(len(att)))
		}
		for i := 1; i < len(att); i++ {
			if gap := att[i].At.Sub(att[i-1].At); gap < 900*time.Millisecond {
				return errors.New("pause retry did not honour Retry-After: gap " + gap.String())
			}
		}
		return nil
	}

	t.Run("b_maintenance_pause_503_query", func(t *testing.T) {
		err, att := pauseLeg(t, "/v1/query", func(c *relata.Client) error {
			_, err := c.Query(ctx, "SELECT 1")
			return err
		})
		must(t, err, "query through two maintenance-pause 503s")
		must(t, checkPauseAttempts(att), "pause retry")
	})

	t.Run("b_maintenance_pause_503_plain_bulk", func(t *testing.T) {
		expectGap(t, "#7184 item 3", func(t *testing.T) error {
			err, att := pauseLeg(t, "/v1/ingest", func(c *relata.Client) error {
				_, err := relata.NewIngestClient(c).Bulk(ctx, ty, []map[string]any{{"_pk": "p1", "v": 1}}, nil)
				return err
			})
			if err != nil {
				return errors.New("queued Bulk surfaced the pause instead of retrying it: " + err.Error())
			}
			return checkPauseAttempts(att)
		})
	})

	t.Run("c_keyed_bulk_503_not_resent", func(t *testing.T) {
		rec := newRecorder()
		c := newClient(t, envURL, envKey, rec, withRetries(2))
		rec.inject("/v1/ingest/bulk", 503, 1, "", `{"type":"about:blank","title":"Service Unavailable","status":503}`)
		_, err := relata.NewIngestClient(c).Bulk(ctx, ty, []map[string]any{{"_pk": "k1", "v": 1}},
			&relata.BulkOptions{IdempotencyKey: "fn-503-" + runID, Durability: "sync"})
		if !errors.Is(err, relata.ErrServerError) {
			t.Fatalf("keyed bulk 503 must surface as ErrServerError, got %T %v", err, err)
		}
		if n := len(rec.to("/v1/ingest/bulk")); n != 1 {
			t.Fatalf("keyed bulk 503 must not be re-sent: %d attempts", n)
		}
	})

	// d (502 retried with the same Idempotency-Key) is shared with SDK-07d.
}
