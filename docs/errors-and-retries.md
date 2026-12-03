# Errors and retries

Server errors come back as `*relata.RelataError`, which unwraps to a sentinel error. Test the
condition with `errors.Is` and read the details with `errors.As`:

```go
result, err := client.Query(ctx, "SELECT * FROM Person LIMIT 5")
var re *relata.RelataError
switch {
case err == nil:
	// use result
case errors.Is(err, relata.ErrPurposeRequired):
	// set DefaultPurpose or pass relata.WithPurpose
case errors.Is(err, relata.ErrUnauthorized):
	// check the API key (relata token create)
case errors.Is(err, relata.ErrRateLimited) && errors.As(err, &re):
	time.Sleep(max(re.RetryAfter, time.Second))
case errors.As(err, &re):
	log.Println(re.StatusCode, re.Code, re.RequestID, re.Message)
default:
	log.Println(err) // a local error: bad argument, encoding, context cancelled
}
```

## Sentinel errors

| Sentinel | Returned for |
|---|---|
| `ErrPurposeRequired` | No purpose set, returned locally before sending (the server does not require one; see #7179) |
| `ErrUnauthorized` | HTTP 401: missing, unknown or revoked API key |
| `ErrForbidden` | HTTP 403: authenticated but not allowed (ACL, or a tenant other than `default`) |
| `ErrNotFound` | HTTP 404 (an admin-only route on the data port gets a message naming `AdminBaseURL`) |
| `ErrConflict` | HTTP 409, for example `idempotency-conflict` |
| `ErrPreconditionFailed` | HTTP 412: a conditional write or `Commit` lost; `CurrentVersion` and `FailedOperation` are set. Nothing was written |
| `ErrValidation` | HTTP 422 |
| `ErrRateLimited` | HTTP 429 (`ErrQuotaExhausted` is the same value, kept for compatibility) |
| `ErrServerError` | HTTP 5xx |
| `ErrConnection` | The server could not be reached, or the request timed out (`StatusCode` 0) |
| `ErrRedirectRefused` | The server answered with a redirect; the SDK never follows one |
| `ErrCleartextBearerDisallowed` | A key would go over `http://` to a non-loopback host ([Auth](auth-and-tokens.md#the-cleartext-guard)) |
| `ErrClientClosed` | A call after `Close()` |
| `ErrResponseTooLarge` | A response body exceeded `MaxResponseBytes` |
| `ErrChainCorrupted` | `Client.AuditCount` found the audit hash chain broken; the response is returned with it. Treat it as a security event |

Other statuses (for example `410 change-feed-resync-required`) are a `*RelataError` with a nil
`Err`: compare `StatusCode` or `Code`. A broken `QueryRows` stream is a
`*relata.IncompleteQueryStreamError` (see [Querying](querying.md#streaming-large-results)).

## Fields on `*RelataError`

Relata answers errors as RFC 7807 problem+json. The SDK copies the fields onto the error:

| Field | Meaning |
|---|---|
| `StatusCode` | HTTP status, or 0 for client-side errors |
| `Message` | The problem's `detail` (or the legacy `error` / `message` text) |
| `Code` | Machine-readable code. HTTP routes use kebab-case (`access-denied`, `parse-error`); query planner errors use `REL_*` (`REL_PARSE`, `REL_ACL`). Match the literal string |
| `Retryable` | `true` when the server says the request can be retried |
| `RetryAfter` | Server retry guidance, from `Retry-After` or the body. It is not permission to replay a non-idempotent request |
| `RequestID` | The `X-Request-ID` of the call; quote it when reporting a problem |
| `TypeURL` | Link to the error's documentation |
| `TaskID`, `Accepted`, `ReceiptStatus` | On an accepted-then-uncertain write: poll the task instead of replaying |
| `RateLimitLimit`, `RateLimitRemaining`, `RateLimitReset` | The `X-RateLimit-*` headers, 0 when absent |
| `CurrentVersion`, `FailedOperation` | On a 412 |
| `ConfirmationID`, `ConfirmationExpiresAtNs` | On a two-person-rule refusal |

The catalogue of codes is in the [error code reference](https://relatadb.dev/docs/reference/error-codes).

## What the SDK retries

Retries are **off by default**. `ClientOptions{MaxRetries: 3, RetryBackoff: 500 * time.Millisecond}`
turns them on with exponential backoff (at most 5 retries per call, whatever `MaxRetries` says).
Even then the SDK only resends requests that are safe to resend:

- **GET, HEAD and OPTIONS** are retried on connection errors, timeouts and HTTP 502, 503, 504.
- **POST, PUT, PATCH and DELETE are not retried**, so a query, ingest, commit, link, file or
  memory write that fails is returned to you. Decide yourself whether to resend; use an
  idempotency key where the route has one.
- **`POST /v1/ingest/bulk` is the exception.** It always carries an `Idempotency-Key` (generated
  when you pass none) that is reused on every attempt, so it is retried on connection errors and
  502/504, but not on a 503 from Relata, which carries its own verdict.
- **Maintenance pauses.** A 503 whose body names `pause_reason` `rollover_begin`,
  `rollover_commit`, `backup` or `restore` with `retryable: true` was refused before any handler
  ran, so it is resent for every method after its `Retry-After` (at most 5 s per wait),
  independently of `MaxRetries`, until `PauseRetryBudget` (default 30 s per call) is spent. Set
  it to a negative value to get the 503 at once.
- **Not on the retry path.** The queued ingest calls (`IngestClient.Bulk` without bulk-only
  options, `BulkCSV`, `IngestIter`, `IngestCDR`, `IngestAuto`, `ObjectClient.Upsert` and
  `BatchUpsert`, `Client.UpsertTyped`) and `Client.ExportData` send a single request: neither `MaxRetries` nor the maintenance-pause resend applies, so a pause 503 comes
  back to you.

Every request carries an `X-Request-ID` (generated per attempt unless you set one in `Headers`),
and the server's id is stamped on the error.

`FilesClient.Upload` and `ObjectClient.FollowChanges` have their own resume loops; see
[Files](files.md) and [Change feed](change-feed.md).

## Timeouts and response size

`ClientOptions.Timeout` (default 30 s) applies per request; `relata.WithTimeout(d)` and `ctx`
deadlines shorten it for one call. `MaxResponseBytes` caps how much of any single response the
client will buffer (64 MiB by default); for larger results use
[streaming](querying.md#streaming-large-results).
