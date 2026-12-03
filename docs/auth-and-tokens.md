# Auth and tokens

Relata DB 3.0 has one kind of request credential: an **API key** from the server's token registry.
The SDK sends it as `Authorization: Bearer <key>` on every request.

## Create a key

Keys are created on the admin listener with the admin token, using the `relata` CLI (#7148):

```bash
RELATA_ADMIN_TOKEN_FILE=$PWD/admin.token relata token create --description my-app
# prints the secret once; it is never listed again
```

`relata token create --role schema-admin` creates a schema-admin key, needed for schema-changing
routes such as schema branches, `OntologyMigrate` and `EnrichmentRules`. `relata token list`,
`relata token rotate <id>` and `relata token revoke <id>` manage keys. The server credentials
`RELATA_BEARER_TOKEN` and `RELATA_ADMIN_TOKEN` are never accepted on a data request.

See the [security guide](https://relatadb.dev/docs/guides/security) for the full credential table.

## Pass the key to the SDK

The SDK reads **no** environment variable. Read the key yourself and pass it as
`ClientOptions.BearerToken`. `RELATA_API_KEY` is the name the `relata` CLI client commands read, so
it is a sensible name for your application too:

```go
client := relata.New("http://localhost:9090", &relata.ClientOptions{
	BearerToken:    os.Getenv("RELATA_API_KEY"),
	DefaultPurpose: "analytics",
})
defer client.Close()
```

Typed clients built with `relata.NewXxxClient(client)` (for example `relata.NewIngestClient`)
reuse the parent's URL, key and headers. Two clients are built differently:

- `relata.NewMemory(baseURL, purpose, &relata.MemoryOptions{BearerToken: key})` owns its own
  transport (see [Agent memory](agent-memory.md)).
- `relata.NewFeedBrokerClient(brokerURL, &relata.ClientOptions{...})` talks to a separately
  deployed feed broker at its own URL.

**Open mode.** A server started with `RELATA_AUTH_MODE=none RELATA_OPEN_DEV_ALLOWED=true` on a
loopback bind accepts requests without a key; leave `BearerToken` empty. Never use open mode
outside local development.

**Single tenant.** Relata DB 3.0 serves only the `default` tenant. Leave `ClientOptions.Tenant`
(and the `TenantID` fields on `BulkOptions`, `AuditLogOptions` and `GraphChangesOptions`) empty;
any value other than `"default"` is refused with 403. Multi-tenancy is a Relata Enterprise DB
capability.

## The cleartext guard

The client refuses to send a key over plain `http://` to a host that is not loopback: the call
returns `relata.ErrCleartextBearerDisallowed` and nothing is sent. `https://` URLs and
`http://localhost` / `127.0.0.1` / `::1` are always allowed. Set
`ClientOptions.AllowCleartextBearer: true` only on a network you trust.

Other transport hardening that is always on:

- HTTP redirects are never followed (`relata.ErrRedirectRefused`), so the key cannot leak to a
  redirect target.
- `fmt` printing of a `*relata.Client` (`%v`, `%+v`, `%#v`) redacts the key.
- `client.Close()` zeroes the key; later calls fail with `relata.ErrClientClosed`. Do not call it
  while requests are in flight.

To use mutual TLS, a proxy or tracing, pass your own `*http.Client` as `ClientOptions.HTTPClient`.
The SDK then uses it as given, so set `CheckRedirect` on it yourself if you want the same
no-redirect rule.

## Purpose

Purpose is not a credential, but every query carries one. `ClientOptions.DefaultPurpose` sets a
default and `relata.WithPurpose(...)` overrides it per call. `Client.Query` returns
`relata.ErrPurposeRequired` locally when neither is set (the server does not require one; see
#7179). On the server, purpose mode is `open` by default: a declared purpose is recorded in the
audit log. See [Querying](querying.md#purpose).

## Rotate and revoke your own key

`TokenClient` wraps the caller's self-service routes under `/v1/auth/tokens/self`:

```go
tokens := relata.NewTokenClient(client)
mine, err := tokens.ListSelf(ctx)       // GET    /v1/auth/tokens/self
audit, err := tokens.SelfAudit(ctx)     // GET    /v1/auth/tokens/self/audit
fresh, err := tokens.RotateSelf(ctx)    // POST   /v1/auth/tokens/self/rotate: carries the new secret
_, err = tokens.RevokeSelf(ctx, id)     // DELETE /v1/auth/tokens/self/{id}
```

Each returns the decoded JSON as `map[string]any`. After `RotateSelf` the old key stops working:
build a new client with the new secret. Creating keys for others and listing every key stay on the
admin listener and are not part of `TokenClient`.

## Admin listener

`/admin/*` routes are served only on the loopback admin listener (`RELATA_ADMIN_BIND`, default
`127.0.0.1:9091`). The SDK client that calls them is `BackupClient`; set
`ClientOptions.AdminBaseURL: "http://127.0.0.1:9091"` when the admin listener is split from the
data plane, and only `/admin/*` paths go there. A bare 404 from an admin-only route is rewritten
into a message naming this option.

## Delegation and extra headers

- `ActingAs` / `DelegatedBy` send `X-Acting-As` / `X-Delegated-By` for delegated calls.
- `Headers` overlays arbitrary headers on every request; your values win over SDK defaults. An
  application that authenticates its own users can pass `X-Relata-Principal` here with a service
  key allowed to assert principals (see the security guide).

## Example

[`examples/tokens`](../examples/tokens/main.go)
