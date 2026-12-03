# Files

`FilesClient` stores opaque bytes under governed keys through `/v1/files/content` and the
resumable `/v1/files/uploads` session. Storing a file does not parse, extract or index it; document
and media extraction belong to OpenETL. The routes are listed in the
[route reference](https://relatadb.dev/docs/reference/v1-routes).

```go
files := relata.NewFilesClient(client) // reuses the client's transport and key

meta, err := files.Put(ctx, "reports/q3.pdf", pdfBytes, &relata.FilesOptions{ContentType: "application/pdf"})
if err != nil {
	log.Fatal(err)
}
fmt.Println(meta.Key, meta.Size, meta.ETag, meta.RowID)

head, err := files.Head(ctx, "reports/q3.pdf", nil) // nil, nil when the file does not exist
content, err := files.Get(ctx, "reports/q3.pdf", nil) // content.Bytes, ETag, ContentType, Size
page, err := files.List(ctx, &relata.ListFilesOptions{Prefix: "reports/", Limit: 100}) // paginate with Cursor
err = files.Delete(ctx, "reports/q3.pdf", nil)
```

- `Put` buffers the whole body; the server accepts uploads up to 128 MiB. Downloads are capped by
  the client's `MaxResponseBytes` (64 MiB by default); a larger body returns
  `relata.ErrResponseTooLarge`.
- An empty `Bucket` uses the default bucket. `CreateFolder(ctx, key, opts)` writes a folder marker.
- `Put` and `Delete` are not retried automatically. After a timeout, check with `Head` before
  writing again.
- The client does not expose immutable versions, conditional writes or range requests. `Delete`
  acknowledges the deletion; it does not promise physical destruction of every copy.

`FileMetadata` fields: `Bucket`, `Key`, `RowID`, `Size`, `ETag`, `ContentType`, `ModifiedNS`,
`IsFolder`, `DownloadURL`, `MediaWork`.

## Resumable uploads

`Upload` sends any `io.ReaderAt` in chunks (8 MiB by default) with one chunk in memory:

```go
f, err := os.Open("scan.tiff")
if err != nil {
	log.Fatal(err)
}
defer f.Close()
st, _ := f.Stat()

meta, err := files.Upload(ctx, "scans/scan.tiff", f, st.Size(), &relata.UploadOptions{
	ContentType: "image/tiff",
	SHA256:      wholeFileHexDigest, // optional: the server verifies it on completion
})
```

Each chunk carries an integrity digest. After a retryable failure (HTTP 409, 422, 429, 502, 503,
504) the loop re-reads the server's offset and resumes, up to `MaxAttempts` consecutive failures
(default 5); the session is then left in place, and passing its id back as
`UploadOptions.UploadID` continues it. The SDK does not compute the whole-file digest for you: set
`SHA256` to have the server reject corrupt content. The lower-level steps are `StartUpload`,
`UploadChunk`, `UploadStatus`, `CompleteUpload` and `AbortUpload`; `CompleteUpload` is never
retried automatically.

## Queueing media for processing

Set `Process: true` to queue an OpenETL media work item when the upload commits. `Access` carries
the access attributes that derived rows inherit (an empty non-nil map declares an open file) and
requires `Process`:

```go
meta, err := files.Upload(ctx, "scans/scan.png", f, size, &relata.UploadOptions{
	ContentType: "image/png",
	Process:     true,
	Access:      map[string]any{"classification": "internal"},
})
if workID, ok := meta.MediaWork["work_id"].(string); ok {
	item, err := relata.NewMediaWorkClient(client).Get(ctx, workID)
	_ = item
	_ = err
}
```

`MediaWork` is `{work_id, state, created, status_url}` when an item was queued, or
`{queued: false, reason, ...}` when it was not (for example a content type that is not image,
audio or video). `files.MediaContent(ctx, rowID)` reads the stored bytes of a media row
(`GET /v1/media/{row_id}/content`).

## Cancellation

Cancelling `ctx` or hitting the HTTP timeout ends the client request. It does not abort or roll
back server work that was already accepted.
