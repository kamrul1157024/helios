# File Media and Download: Play the Video, Save the File

## The claim

The Files panel shows text, pictures and pages. It does not play a video. It
does not play a sound. It cannot give you a copy of a file. An agent that
records a screen capture, renders a chart to a big PNG, or writes a 40 MB log
makes a file that Helios cannot show and cannot hand over.

This spec makes three changes:

1. The daemon streams a raw file, with HTTP Range, at any size.
2. The desktop app and the phone app play video and audio, and can seek.
3. Both apps can download a file to the device.

**Scope:** `internal/server/files.go`, `desktop/`, `mobile/`. No new Go
dependency. Two new Flutter dependencies: `video_player` and `share_plus`. No
new route. `GET /api/file/raw` gets three query parameters and some headers.
Old clients get the same answers as before.

## Where we are

| Area | Today | Result |
|---|---|---|
| Raw read | `handleReadRaw` reads the full file with `os.ReadFile` (`files.go:186`). | Each request holds the full file in memory. |
| Size | `statReadable` refuses a file over 10 MB with `413` (`files.go:243`). | A video of more than 10 MB cannot open. |
| Range | No `Accept-Ranges`. No `206`. | A media element cannot seek, and must download all bytes before it starts. |
| Content type | `mime.TypeByExtension` only. | The answer comes from the host's MIME table. `.mkv` is unknown on many hosts, and macOS has a short table. |
| Script in a raw URL | No `X-Content-Type-Options` and no CSP. | A raw HTML or SVG file that a browser opens directly runs its scripts in the daemon's origin. |
| Desktop images | The panel draws a raw-read image from a `blob:` URL (spec 65, 2.2). The window CSP has no `blob:` in `img-src`. | Every image from a current daemon draws as a broken image. This is the reported "images do not work". |
| Desktop kinds | `image`, `html`, `text` (`filetype.ts:28`). | A video opens as "Binary file — not shown". |
| Desktop auth | The renderer has no network. The main process holds the device key. | `<video src>` in the renderer cannot carry a bearer token. |
| Download | No action on either client. | To get a file, a person must use `scp` or a terminal. |

## Phase 1: The daemon

### 1.1 Stream, do not read

`handleReadRaw` opens the file and gives the `*os.File` to `http.ServeContent`.
`ServeContent` does these things for us:

- It answers `Range: bytes=…` with `206` and a correct `Content-Range`.
- It answers a range that is not satisfiable with `416`.
- It sets `Accept-Ranges: bytes` and `Content-Length`.
- It copies the bytes with `io.Copy`. Memory use stays constant at any size.

The handler keeps its own `If-None-Match` check before it opens the file. A
`304` still costs one `stat` and no `open`. The existing test that removes the
read permission proves this.

The handler gives `ServeContent` the mod time. Then `If-Modified-Since` and a
date in `If-Range` work too. Go compares `If-Range` strongly, and our ETag is
weak. So an `If-Range` with our ETag gets the full file with `200`. That answer
is correct, only slower. We keep the weak ETag, because `PUT /api/file`,
the JSON read and the clients all compare it.

### 1.2 The text verdict comes from the head

Today the handler runs `utf8.Valid` on the full body to set
`X-Helios-Encoding`. A stream does not have the full body. The handler reads the
first 32 KB, decides, and seeks back to the start. A multi-byte character that
the 32 KB cut breaks is not counted as invalid.

This changes one case only: a file whose first 32 KB is valid UTF-8 and whose
remainder is not. Such a file is now `utf8`, and the editor shows U+FFFD for the
bad bytes. We accept this. The editor already does the same for an old daemon.

### 1.3 Who may have more than 10 MB

The limit protects the clients, not the daemon. A client that predates this spec
calls `response.arrayBuffer()` on the full body. A 2 GB video would fill its
memory. So the limit stays for every request that does not ask to stream.

A request lifts the limit when it sends one of these:

| Parameter | Meaning |
|---|---|
| `stream=1` | "I read the body as a stream." The media path on both clients sends it. |
| `download=1` | "Save this." It also sets `Content-Disposition: attachment`. |

The JSON read `GET /api/file` keeps the 10 MB limit. The editor keeps its own
1 MB edit limit. There is no upper limit for a stream.

### 1.4 The content type

A table in `files.go` names the media and image types first. The host's MIME
table comes second, and sniffing comes last. The table covers:

| Kind | Extensions |
|---|---|
| Video | `mp4`, `m4v`, `webm`, `mov`, `mkv`, `ogv` |
| Audio | `mp3`, `wav`, `ogg`, `oga`, `opus`, `m4a`, `aac`, `flac` |
| Image | `png`, `jpg`, `jpeg`, `gif`, `webp`, `avif`, `bmp`, `ico`, `svg` |

The table applies only to binary content. A text file keeps today's rule. That
rule exists because the host tables call `.ts` a video stream.

### 1.5 A raw URL cannot run script

Every raw answer gets two headers:

```
X-Content-Type-Options: nosniff
Content-Security-Policy: sandbox; default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'
```

`sandbox` gives a document an opaque origin with no scripts. So an HTML or SVG
file opened directly at its raw URL draws, but cannot read the daemon's origin
or call its API. A browser applies a CSP header only to a document. An `<img>`
or a `<video>` that loads the same bytes ignores it, so media is not affected.
The desktop HTML preview reads the bytes over IPC and does not use this URL.
The phone preview loads a string into a webview. Neither one changes.

### 1.6 Download

`?download=1` adds this header:

```
Content-Disposition: attachment; filename="<ascii>"; filename*=UTF-8''<percent-encoded>
```

The name is the base name of the resolved path. The handler builds the header
itself, not with `mime.FormatMediaType`, so the escape rules are clear in one
place:

- `filename*` percent-encodes each byte that is not an RFC 5987 `attr-char`.
  A quote, a backslash, a semicolon, CR, LF and every non-ASCII byte are
  encoded. A header injection cannot get through.
- `filename` is the fallback for old clients. It keeps printable ASCII and
  changes `"`, `\` and every other byte to `_`.

### 1.7 What a directory gets

A directory still gets `400` with code `is_directory`. A zip stream of a
directory is not in this spec. A folder in a working tree can hold
`node_modules` or a build output. A download of that size is a decision that
needs a size estimate and a filter first, and that is a different feature.

## Phase 2: The desktop app

### 2.1 Media kinds

`filetype.ts` adds `video` and `audio` to `FileKind`, with a map from extension
to MIME type. `iconKindOf` gives them a `media` icon family. The mobile map
mirrors it.

### 2.2 A scheme that carries the key

The renderer cannot add a header to a request that a `<video>` makes. We do not
put the token in a URL, because the renderer must never hold the device key or a
token made from it.

The main process registers one privileged scheme, `helios-file:`:

```
helios-file://raw/?host=<hostId>&path=<abs path>
```

The handler in main does these steps:

1. It finds the host. It refuses an unknown host with `404`.
2. It calls `/api/file/raw?path=…&stream=1` with the bearer header.
3. It passes `Range` and `If-Range` through from the renderer.
4. It returns the daemon's status (`200`, `206`, `416`, …), its body as a
   stream, and the headers a media element needs: `Content-Type`,
   `Content-Length`, `Content-Range`, `Accept-Ranges`.

The scheme is registered with `stream: true`, so Chromium reads the body as it
arrives. The window CSP adds `helios-file:` to `img-src` and to a new
`media-src`. The preview CSP does not add it. So a page in the HTML preview
cannot load a file through this scheme.

The scheme gives the renderer nothing new. The renderer can already read any
path on the host through `readFileRaw` over IPC.

### 2.3 The viewer

A video tab draws `<video controls>`. An audio tab draws `<audio controls>`.
Both point at the scheme URL. Chromium sends `Range` requests itself when the
user seeks. A media tab does not call `fileContentQuery`, so the panel never
reads a 1 GB video into the cache. **Reload** adds a new nonce to the URL.

The window CSP adds `blob:` to `img-src`. The panel makes the blob itself from
bytes it read over IPC, so this opens no new source. This one change makes
every image draw again.

An image that the content read refuses with `too_large` falls back to an
`<img>` on the scheme URL. A small image keeps today's path. That path is cached,
and it follows `file_changed` events.

### 2.4 Download

Two places start a download:

- **Download…** in the context menu of a file in the tree.
- A **Download** button in the file header. The button also shows in the error
  state, so a file that is too large to open can still be saved.

The renderer calls `files:download(hostId, path)`. Main shows
`dialog.showSaveDialog` with the base name as the default. Main then fetches
`?download=1` and writes the body with `stream.pipeline` to a temporary file
beside the target. When the copy is complete, main renames the temporary file to
the target. A failed or cancelled download leaves no partial file with the
target name.

Main sends progress as `files:download-progress` events, at most every 100 ms.
The panel shows the percentage in a toast. Main does not buffer the body.

## Phase 3: The phone app

### 3.1 Video and audio

`file_types.dart` adds `isVideoPath`, `isAudioPath` and two `FileFamily` values.
`FileViewerScreen` does not call `readFile` for a media file. It draws
`MediaPlayerView`, which uses `video_player`:

```dart
VideoPlayerController.networkUrl(rawUri(path, stream: true),
    httpHeaders: {'Authorization': 'Bearer $token'})
```

ExoPlayer and AVPlayer send `Range` requests themselves. The view shows a play
button, a scrubber that can seek, and the time. Audio uses the same controller
with no picture.

The token lives one hour. A playback that runs longer gets `401` on its next
range request. The view then shows "Playback stopped. Tap to retry", and a retry
makes a new token.

### 3.2 Download and share

The viewer menu gets **Download**. The browser's long-press sheet gets it too.
The app writes the file to the temporary directory with a streamed request
(`ApiClient.download`), and shows progress. When the copy is complete, the app
opens the platform share sheet with `share_plus`. From there the person can
save the file to Files, Photos or Drive, or send it to another app.

The share sheet is the common way on Android and iOS. A direct write to a public
folder needs storage permissions on Android and does not exist on iOS.

## Tests

Go, in `internal/server/files_media_test.go`:

- `Range: bytes=2-5` gives `206`, `Content-Range: bytes 2-5/N`, and those bytes.
- A range past the end gives `416`.
- `If-None-Match` with the current ETag still gives `304` with no body.
- `download=1` for names with a quote, CR, LF, a semicolon and Unicode gives a
  `Content-Disposition` with no raw control byte and no unescaped quote. The
  name decodes back to the original.
- A file of 10 MB + 1 gives `413` without a parameter, and streams with
  `stream=1`. A range in it gives `206`.
- A directory gives `400 is_directory`. A missing path gives `404 not_found`.
- `.mp4`, `.webm`, `.mkv`, `.mp3`, `.m4a` and the others get their table type.
- Every raw answer has `nosniff` and the sandbox CSP.
- A range request never gets gzip, because `Content-Range` counts identity
  bytes.

Desktop, under `node --test`: the kind and MIME maps, the scheme URL builder,
and the header filter that picks what main passes through.

Desktop, Playwright (`desktop/e2e/files-media.spec.ts`), against the stub
daemon with Range support:

- Open a PNG, and see its pixel size. This test failed before the `blob:`
  change.
- Open a PNG that the stub refuses with `413`, and see it draw through the
  scheme.
- Open a small WebM (made with ffmpeg and committed), play it, seek, and see
  `currentTime` move. The stub records a `Range` request.
- Download a file. The save dialog is stubbed in main. The bytes on disk match.

Phone, widget tests with `FakeFilesDaemon`:

- A video file draws the player and never calls `/api/file/raw` for the full
  body. The fake video platform sees the bearer header and `stream=1`.
- **Download** streams the bytes to a file and hands that file to the share
  function.

## What we are not doing

- **A token in a URL.** It would leak to logs and history, and the renderer
  must not hold one.
- **Directory download.** See 1.7.
- **Transcoding.** A browser plays what it can. An `.mkv` with an unsupported
  codec shows the browser's own error. A download still works.
- **Live refresh of a playing video.** A `file_changed` event does not reload a
  media tab, because a reload would stop playback. **Reload** is one click.
