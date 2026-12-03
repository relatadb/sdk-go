# Change feed

`GET /v1/changes` is a pull-based, resumable change-data-capture feed of every committed write:
objects, ingest, SQL, links and deletes. The server keeps no per-consumer state; your consumer
stores its own cursor. `ObjectClient` wraps it with three methods.

The feed is **off by default**. Start the server with `RELATA_CHANGE_FEED_ENABLE=true`; while it is
off, reads return the API error for `404 change-feed-disabled`. Writes made while the feed was off
are not captured. See the [route reference](https://relatadb.dev/docs/reference/v1-routes).

## Follow the feed

`FollowChanges` calls your handler once per non-empty page until `ctx` is cancelled or the handler
returns an error, reconnecting on transient failures:

```go
objects := relata.NewObjectClient(client)
cursor := loadCursor() // "" on first run
opts := relata.ChangesOptions{Cursor: cursor, Types: []string{"Person", "Account"}}
if cursor == "" {
	opts.Start = "latest" // first run: skip history
}

last, err := objects.FollowChanges(ctx, opts, relata.FollowOptions{Wait: 20 * time.Second},
	func(page *relata.ChangesPage) error {
		for _, ev := range page.Events {
			apply(ev) // dedupe on ev.EventID
		}
		return saveCursor(page.NextCursor) // only after the page is processed
	})
```

`FollowChanges` returns the last cursor it handled, so you can resume from it after a restart.

- **At-least-once.** Persist `NextCursor` only after every event in the page is processed, and
  dedupe on `EventID`. After a crash, pass the saved cursor back as `ChangesOptions.Cursor`.
- **Events carry identity, not values.** A `relata.ChangeEvent` has `EventID`, `Seq`, `Kind`,
  `Entity`, `Type`, `ID`, `Version` and the commit fields (`CommitID`, `OpIndex`,
  `CommittedAtNs`). Set `IncludeValues: true` (optionally `Fields`) to attach each object's
  current row in `Values`, read now and masked like an object read.
- **Reconnects.** Network loss, 429 and 5xx are retried from the last handled cursor with
  exponential backoff (`FollowOptions.ReconnectBackoff`, default 500 ms, doubling up to
  `MaxBackoff`, default 30 s; a longer server `Retry-After` is honoured). After `MaxReconnects`
  consecutive failures (default 8) the error is returned.
- **Polling.** When caught up, the follower sleeps `PollInterval` (default 1 s), or with
  `FollowOptions.Wait` (at most 25 s, and below the client timeout) long-polls the server instead.
- Stop by cancelling `ctx` or returning an error from the handler.

## Resync

A cursor the server can no longer serve returns the API error for `410
change-feed-resync-required` at once, with no retry. This happens when the feed started a new
history (a boot with the feed off, a restore, an uncertain write) or the cursor fell out of
retention. Re-read the current state, then restart with `Start: "latest"`:

```go
var re *relata.RelataError
if errors.As(err, &re) && re.StatusCode == 410 {
	resnapshot()
	opts = relata.ChangesOptions{Start: "latest"}
	// follow again
}
```

## One page at a time

- `Changes(ctx, opts)` reads one page as a `*relata.ChangesPage`: `FeedID`, `Events`,
  `NextCursor`, `HasMore`, `Head`.
- `ChangePages(ctx, opts, handle)` calls `handle` for each page until a page has `HasMore` false,
  then returns the cursor to resume from; call it again to poll.

`ChangesOptions` also takes `Limit` (1 to 1000, server default 100), `Type` (one type) and
`Wait` (long-poll for one page).

## Related streams

`StreamingClient` consumes server-sent event streams that are not resumable by cursor:
`Watch(ctx, sql, opts)`, `Alerts(ctx, opts)`, `GraphChanges(ctx, opts)` and
`A2ATaskStream(ctx, taskID, reconnect)`, each an `*relata.SSEIterator`. Use the change feed when you
cannot miss a write.
