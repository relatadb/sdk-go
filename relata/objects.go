package relata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ObjectClient is the synchronous typed upsert/load client for state objects.
// It wraps the universal upsert path POST /v1/ingest?object_type=<Type> so callers
// do not have to know the ingest envelope shape.
//
// # Read surface
//
// Get reads one object (with its monotonic "_version") through governed
// GET /v1/objects/{type}/{id}. The current server also supports GET /v1/objects/{type}
// (see the TypeScript ObjectClient); its absence here is an SDK surface
// difference. Use Client.Query for a governed scan until a Go list method is
// added.
//
// # Conditional writes and commit bundles (#5766, #5767)
//
// Upsert with UpsertOptions.ExpectedVersion / IfAbsent, Delete with
// DeleteOptions.ExpectedVersion, and Commit are atomic, durable-before-ack and
// fail with ErrPreconditionFailed (RelataError.CurrentVersion) on a lost race.
// BatchUpsert below uses queued POST /v1/ingest, unlike Python/TypeScript's
// POST /v1/ingest/bulk helper: inspect task completion before relying on visibility.
type ObjectClient struct {
	c       *Client
	purpose string
}

// NewObjectClient constructs an ObjectClient that inherits the parent client's
// auth, tenant, and default-purpose context. Mirrors the Python reference's
// ObjectClient.from_client.
func NewObjectClient(c *Client) *ObjectClient {
	return &ObjectClient{c: c, purpose: c.defaultPurpose}
}

// UpsertOptions configures per-call overrides for ObjectClient.Upsert /
// BatchUpsert.
type UpsertOptions struct {
	// Purpose overrides the parent client's default purpose.
	Purpose string
	// Source attaches a provenance _source to every row.
	Source string
	// ExpectedVersion (#5766) makes Upsert a conditional replace: it succeeds
	// only if the object is at this version (If-Match), otherwise it returns an
	// error wrapping ErrPreconditionFailed. Switches Upsert to the atomic
	// PUT /v1/objects/{type}/{id} door; the result carries the new "version".
	ExpectedVersion *int64
	// IfAbsent (#5766) makes Upsert create-only (If-None-Match: *). Mutually
	// exclusive with ExpectedVersion.
	IfAbsent bool
}

// DeleteOptions configures ObjectClient.Delete.
type DeleteOptions struct {
	// Purpose overrides the parent client's default purpose.
	Purpose string
	// ExpectedVersion makes the delete conditional (If-Match).
	ExpectedVersion *int64
}

// CommitOperation is one operation of an atomic Commit bundle (#5767).
type CommitOperation struct {
	// Op is "create", "update" or "delete".
	Op   string `json:"op"`
	Type string `json:"type"`
	ID   string `json:"id"`
	// ExpectedVersion (update/delete) is the "_version" the caller read.
	ExpectedVersion *int64 `json:"expectedVersion,omitempty"`
	// Data (create/update) is the full object.
	Data map[string]any `json:"data,omitempty"`
}

// CommitOptions configures Commit.
type CommitOptions struct {
	// IdempotencyKey makes a retry return the original result.
	IdempotencyKey string
	// Purpose overrides the parent client's default purpose.
	Purpose string
}

// CommitOperationResult is the per-operation result of a Commit.
type CommitOperationResult struct {
	Op      string `json:"op"`
	Type    string `json:"type"`
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

// CommitResult is the result of Commit, or of its idempotent replay.
type CommitResult struct {
	CommitID   string                  `json:"commitId"`
	Operations []CommitOperationResult `json:"operations"`
	// Replayed is true when this is the stored result of an earlier identical request.
	Replayed bool `json:"replayed"`
}

// Upsert upserts a single state object. The objectID becomes the row's primary
// key; re-upserting with the same id supersedes bi-temporally.
//
// A schema rejection is NOT returned as an error: POST /v1/ingest is an
// asynchronous queue-ack, so a rejected row yields a nil error and a payload
// like {"rows_queued":0,"rows_rejected":1,"errors":["Type.field: minCount 1
// not met"]}. Callers MUST check rows_rejected / errors on every call. Returns
// the ingest ack (rows_queued, rows_rejected, errors, task_id, ...), not a
// per-row receipt.
func (o *ObjectClient) Upsert(ctx context.Context, objectType, objectID string, fields map[string]any, opts *UpsertOptions) (map[string]any, error) {
	if opts != nil && (opts.ExpectedVersion != nil || opts.IfAbsent) {
		return o.putConditional(ctx, objectType, objectID, fields, opts)
	}
	row := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		row[k] = v
	}
	row["id"] = objectID
	if opts != nil && opts.Source != "" {
		row["_source"] = opts.Source
	}
	body, err := rowToNDJSON([]map[string]any{row})
	if err != nil {
		return nil, err
	}
	return o.postIngest(ctx, objectType, body, "application/x-ndjson", opts)
}

// putConditional is the atomic PUT /v1/objects/{type}/{id} door (#5766).
func (o *ObjectClient) putConditional(ctx context.Context, objectType, objectID string, fields map[string]any, opts *UpsertOptions) (map[string]any, error) {
	headers, err := preconditionHeaders(opts.ExpectedVersion, opts.IfAbsent)
	if err != nil {
		return nil, err
	}
	body := make(map[string]any, len(fields))
	for k, v := range fields {
		if k != "id" {
			body[k] = v
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("relata: marshal request: %w", err)
	}
	var out map[string]any
	path := objectPath(objectType, objectID, o.resolvePurpose(opts.Purpose))
	if err := o.c.doRequestWithHeaders(ctx, http.MethodPut, path, data, defaultContentType, &out, headers); err != nil {
		return nil, err
	}
	return out, nil
}

// Get fetches one object, including its monotonic "_version" (the value
// ExpectedVersion names), via GET /v1/objects/{type}/{id}. It returns (nil, nil)
// when the object does not exist.
func (o *ObjectClient) Get(ctx context.Context, objectType, objectID string) (map[string]any, error) {
	var out map[string]any
	if err := o.c.get(ctx, objectPath(objectType, objectID, ""), &out); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

// Delete tombstones an object via DELETE /v1/objects/{type}/{id}. With
// DeleteOptions.ExpectedVersion it is conditional (If-Match, #5766): a
// different live version returns an error wrapping ErrPreconditionFailed and
// deletes nothing.
func (o *ObjectClient) Delete(ctx context.Context, objectType, objectID string, opts *DeleteOptions) (map[string]any, error) {
	var headers map[string]string
	purpose := ""
	if opts != nil {
		purpose = opts.Purpose
		if opts.ExpectedVersion != nil {
			var err error
			if headers, err = preconditionHeaders(opts.ExpectedVersion, false); err != nil {
				return nil, err
			}
		}
	}
	var out map[string]any
	if err := o.c.doRequestWithHeaders(ctx, http.MethodDelete, objectPath(objectType, objectID, o.resolvePurpose(purpose)), nil, "", &out, headers); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteWhere tombstones every live row of objectType matching where, via
// DELETE /v1/objects/{type} with {"where": ...}. where is a SQL WHERE
// expression such as "status = 'stale'", not a statement. A blank where is
// refused before any request is sent, so this cannot delete every row of a
// type by accident. The receipt looks like {"deleted": 3, "type": "Doc"}.
func (o *ObjectClient) DeleteWhere(ctx context.Context, objectType, where string) (map[string]any, error) {
	if strings.TrimSpace(where) == "" {
		return nil, errors.New("relata: where must be a non-empty SQL WHERE expression")
	}
	body, err := json.Marshal(map[string]string{"where": where})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := o.c.doRequestWithHeaders(ctx, http.MethodDelete, "/v1/objects/"+url.PathEscape(objectType), body, defaultContentType, &out, nil); err != nil {
		return nil, err
	}
	return out, nil
}

// ChangesOptions selects a page of the object change feed.
type ChangesOptions struct {
	// Cursor is the NextCursor of the previous page (an event id).
	Cursor string
	// Limit is events per page, 1 to 1000 (server default 100). Zero: default.
	Limit int
	// Type restricts the page to one object type.
	Type string
	// Types restricts the page to any of these object types (#6603); combined
	// with Type when both are set.
	Types []string
	// Start "latest" with no Cursor skips history.
	Start string
	// Wait long-polls (#6603): with nothing past the cursor the server waits up
	// to this long (at most 25s) for an event. Zero: answer at once.
	Wait time.Duration
	// IncludeValues adds each object's current row, read now and masked like
	// GET /v1/objects (#6603).
	IncludeValues bool
	// Fields limits IncludeValues to these fields.
	Fields []string
}

// ChangeEvent is one committed object change. It carries identity, version
// and kind, never field values.
type ChangeEvent struct {
	EventID string `json:"eventId"`
	Seq     int64  `json:"seq"`
	Kind    string `json:"kind"`
	// Entity is "object" for object changes and "link" for graph edges (Type is
	// then the link name and SourceID/TargetID name the endpoints).
	Entity        string `json:"entity"`
	Type          string `json:"type"`
	ID            string `json:"id"`
	SourceID      string `json:"sourceId,omitempty"`
	TargetID      string `json:"targetId,omitempty"`
	Version       int64  `json:"version"`
	CommitID      string `json:"commitId"`
	OpIndex       int    `json:"opIndex"`
	CommittedAtNs int64  `json:"committedAtNs"`
	// Values is the object's current row with IncludeValues (#6603).
	Values map[string]any `json:"values,omitempty"`
	// ValuesVersion is the version of Values (may be newer than Version).
	ValuesVersion int64 `json:"valuesVersion,omitempty"`
	// ValuesOmitted says why there are no Values: deleted, erased, link,
	// not_found or too_large.
	ValuesOmitted string `json:"valuesOmitted,omitempty"`
	// Erased is set when the object was erased; ID is then an opaque marker.
	Erased bool `json:"erased,omitempty"`
}

// ChangesPage is one page of the object change feed.
type ChangesPage struct {
	FeedID     string        `json:"feedId"`
	Events     []ChangeEvent `json:"events"`
	NextCursor string        `json:"nextCursor"`
	HasMore    bool          `json:"hasMore"`
	Head       int64         `json:"head"`
	Oldest     int64         `json:"oldest"`
	Withheld   int           `json:"withheld"`
	// JournalFailures counts events whose durable journal row failed.
	JournalFailures int `json:"journalFailures"`
	// FeedStartedAtNs is when this feed history began capturing (#6603).
	FeedStartedAtNs int64 `json:"feedStartedAtNs"`
}

// Changes reads one page of the object change feed (GET /v1/changes,
// #5716). Persist NextCursor only after every event in the page is processed;
// delivery is at-least-once, so dedupe on EventID. A cursor the server can no
// longer serve returns an error for 410 (change-feed-resync-required): re-read
// state, then call again with Start "latest".
func (o *ObjectClient) Changes(ctx context.Context, opts ChangesOptions) (*ChangesPage, error) {
	q := url.Values{}
	if opts.Cursor != "" {
		q.Set("cursor", opts.Cursor)
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	types := opts.Types
	if opts.Type != "" {
		types = append([]string{opts.Type}, types...)
	}
	if len(types) > 0 {
		q.Set("type", strings.Join(types, ","))
	}
	if opts.Start != "" {
		q.Set("start", opts.Start)
	}
	if opts.Wait > 0 {
		q.Set("wait_ms", strconv.FormatInt(opts.Wait.Milliseconds(), 10))
	}
	if opts.IncludeValues {
		q.Set("include", "values")
	}
	if len(opts.Fields) > 0 {
		q.Set("fields", strings.Join(opts.Fields, ","))
	}
	path := "/v1/changes"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out ChangesPage
	if err := o.c.get(ctx, path, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ChangePages reads successive change-feed pages from opts until the consumer
// is caught up (the first page with HasMore false), calling handle once per
// page. Persist page.NextCursor only after handle returned nil for the page.
// It returns the cursor to resume from. The feed captures every write path
// (objects, ingest, SQL, links, deletes) and is off unless the server sets
// RELATA_CHANGE_FEED_ENABLE; a disabled feed returns the API error for
// 404 change-feed-disabled.
func (o *ObjectClient) ChangePages(ctx context.Context, opts ChangesOptions, handle func(*ChangesPage) error) (string, error) {
	cursor := opts.Cursor
	for {
		page, err := o.Changes(ctx, opts)
		if err != nil {
			return cursor, err
		}
		if err := handle(page); err != nil {
			return cursor, err
		}
		cursor = page.NextCursor
		if !page.HasMore {
			return cursor, nil
		}
		opts.Cursor, opts.Start = cursor, ""
	}
}

// FollowOptions tunes ObjectClient.FollowChanges. Zero values take the defaults.
type FollowOptions struct {
	// PollInterval is the wait once caught up (default 1s). Ignored when Wait
	// is set.
	PollInterval time.Duration
	// Wait long-polls the server once caught up instead of sleeping (#6603):
	// at most 25s, and below the client's request timeout.
	Wait time.Duration
	// MaxReconnects is the number of consecutive transient failures tolerated
	// before the error is returned (default 8; negative means none).
	MaxReconnects int
	// ReconnectBackoff is the first reconnect delay, doubling per failure
	// (default 500ms). A server Retry-After longer than this is honoured.
	ReconnectBackoff time.Duration
	// MaxBackoff caps one reconnect delay (default 30s).
	MaxBackoff time.Duration
}

func transientFeedError(err error) bool {
	var re *RelataError
	if !errors.As(err, &re) {
		return false
	}
	switch re.StatusCode {
	case 0, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// FollowChanges follows the change feed until ctx is cancelled or handle
// returns an error, reconnecting and resuming by cursor. handle is called once
// per non-empty page; persist page.NextCursor only after handle returned nil
// for it (the returned cursor is the last one handled, to resume from after a
// restart: at-least-once, no gap). When caught up it waits PollInterval. A
// transient failure (network loss, 429, 5xx) is retried from the last handled
// cursor with exponential backoff; after MaxReconnects consecutive failures
// the error is returned. Any other error, including 410
// change-feed-resync-required and 404 change-feed-disabled, is returned at once.
func (o *ObjectClient) FollowChanges(ctx context.Context, opts ChangesOptions, fo FollowOptions, handle func(*ChangesPage) error) (string, error) {
	if fo.PollInterval == 0 {
		fo.PollInterval = time.Second
	}
	if fo.MaxReconnects == 0 {
		fo.MaxReconnects = 8
	}
	if fo.ReconnectBackoff == 0 {
		fo.ReconnectBackoff = 500 * time.Millisecond
	}
	if fo.MaxBackoff == 0 {
		fo.MaxBackoff = 30 * time.Second
	}
	// A wait set on the request is the follower's long-poll, not an extra
	// server wait in front of a client-side sleep.
	if fo.Wait == 0 && opts.Wait > 0 {
		fo.Wait, opts.Wait = opts.Wait, 0
	}
	cursor := opts.Cursor
	failures := 0
	caughtUp := false
	for {
		if err := ctx.Err(); err != nil {
			return cursor, err
		}
		req := opts
		waited := caughtUp && fo.Wait > 0
		if waited {
			req.Wait = fo.Wait
		}
		began := time.Now()
		page, err := o.Changes(ctx, req)
		if err != nil {
			if !transientFeedError(err) || failures >= fo.MaxReconnects {
				return cursor, err
			}
			delay := fo.ReconnectBackoff << uint(min(failures, 20))
			var re *RelataError
			if errors.As(err, &re) && re.RetryAfter > delay {
				delay = re.RetryAfter
			}
			if delay > fo.MaxBackoff {
				delay = fo.MaxBackoff
			}
			if err := sleepCtx(ctx, delay); err != nil {
				return cursor, err
			}
			failures++
			continue
		}
		failures = 0
		if len(page.Events) > 0 {
			if err := handle(page); err != nil {
				return cursor, err
			}
		}
		cursor = page.NextCursor
		opts.Cursor, opts.Start = cursor, ""
		caughtUp = !page.HasMore
		pause := time.Duration(0)
		if caughtUp && fo.Wait <= 0 {
			pause = fo.PollInterval
		} else if caughtUp && waited && len(page.Events) == 0 {
			// An empty long-poll that returned early (a server that does not
			// wait) must not spin: pace it like a plain poll.
			pause = fo.PollInterval - time.Since(began)
		}
		if pause > 0 {
			if err := sleepCtx(ctx, pause); err != nil {
				return cursor, err
			}
		}
	}
}

// Commit atomically applies 1..64 create/update/delete operations
// (POST /v1/commit, #5767): all of them become durable and visible, or none do,
// and every ExpectedVersion is checked before anything is written. A failed
// precondition returns an error wrapping ErrPreconditionFailed
// (RelataError.CurrentVersion, RelataError.FailedOperation). A retry with the
// same IdempotencyKey returns the original result with Replayed set.
func (o *ObjectClient) Commit(ctx context.Context, operations []CommitOperation, opts *CommitOptions) (*CommitResult, error) {
	return o.c.Commit(ctx, operations, opts)
}

// Commit is ObjectClient.Commit on the main client.
func (c *Client) Commit(ctx context.Context, operations []CommitOperation, opts *CommitOptions) (*CommitResult, error) {
	payload := map[string]any{"operations": operations}
	purpose := c.defaultPurpose
	if opts != nil {
		if opts.IdempotencyKey != "" {
			payload["idempotencyKey"] = opts.IdempotencyKey
		}
		if opts.Purpose != "" {
			purpose = opts.Purpose
		}
	}
	if purpose != "" {
		payload["purpose"] = purpose
	}
	var out CommitResult
	if err := c.postJSON(ctx, "/v1/commit", payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (o *ObjectClient) resolvePurpose(override string) string {
	if override != "" {
		return override
	}
	return o.purpose
}

func objectPath(objectType, objectID, purpose string) string {
	path := "/v1/objects/" + url.PathEscape(objectType) + "/" + url.PathEscape(objectID)
	if purpose != "" {
		path += "?purpose=" + url.QueryEscape(purpose)
	}
	return path
}

func preconditionHeaders(expected *int64, ifAbsent bool) (map[string]string, error) {
	if expected != nil && ifAbsent {
		return nil, errors.New("relata: ExpectedVersion and IfAbsent are mutually exclusive")
	}
	switch {
	case ifAbsent:
		return map[string]string{"If-None-Match": "*"}, nil
	case expected != nil:
		return map[string]string{"If-Match": fmt.Sprintf("%q", strconv.FormatInt(*expected, 10))}, nil
	}
	return nil, nil
}

// BatchUpsert bulk-upserts. Local encoding errors reject the entire request
// before HTTP. Each row must carry its own "id" key. Per-row
// rejections are reported in the receipt, not as an error — inspect it. Returns
// the bulk receipt (accepted, rejected, write_seq, queue_depth).
func (o *ObjectClient) BatchUpsert(ctx context.Context, objectType string, rows []map[string]any, opts *UpsertOptions) (map[string]any, error) {
	if opts != nil && opts.Source != "" {
		annotated := make([]map[string]any, len(rows))
		for i, r := range rows {
			cp := make(map[string]any, len(r)+1)
			for k, v := range r {
				cp[k] = v
			}
			cp["_source"] = opts.Source
			annotated[i] = cp
		}
		rows = annotated
	}
	body, err := rowToNDJSON(rows)
	if err != nil {
		return nil, err
	}
	return o.postIngest(ctx, objectType, body, "application/x-ndjson", opts)
}

// postIngest sends a raw body to /v1/ingest?object_type=… with the resolved
// purpose, and decodes the JSON receipt.
func (o *ObjectClient) postIngest(ctx context.Context, objectType, body, contentType string, opts *UpsertOptions) (map[string]any, error) {
	purpose := o.purpose
	if opts != nil && opts.Purpose != "" {
		purpose = opts.Purpose
	}
	params := map[string]string{"object_type": objectType}
	if purpose != "" {
		params["purpose"] = purpose
	}
	status, data, _, err := o.c.rawHTTPRequest(ctx, "POST", encodeGetURL("/v1/ingest", params), []byte(body), contentType)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, errorFromStatus(status, data, "", 0, "", "")
	}
	var resp map[string]any
	if len(data) == 0 {
		return resp, nil
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("relata: decode response: %w", err)
	}
	return resp, nil
}

// rowToNDJSON serialises rows as newline-delimited JSON — one row per line.
// json.Encoder.Encode already appends a newline after each row, so the joined
// output matches Python's "\n".join(json.dumps(r) for r in rows).
// Encoding errors reject the entire local request before any HTTP mutation.
func rowToNDJSON(rows []map[string]any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for index, r := range rows {
		if err := enc.Encode(r); err != nil {
			// Return no prefix: callers must refuse before any HTTP effect.
			return "", fmt.Errorf("relata: encode NDJSON row %d: %w", index+1, err)
		}
	}
	out := buf.String()
	if n := len(out); n > 0 && out[n-1] == '\n' {
		out = out[:n-1]
	}
	return out, nil
}
