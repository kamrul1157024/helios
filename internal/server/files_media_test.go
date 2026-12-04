package server

import (
	"bytes"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// See docs/specs/67-file-media-and-download.md.

func rawQuery(path string, extra url.Values) string {
	q := url.Values{"path": {path}}
	for k, v := range extra {
		q[k] = v
	}
	return "/api/file/raw?" + q.Encode()
}

func mediaFile(t *testing.T, name string, size int) (string, []byte) {
	t.Helper()
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	path := filepath.Join(t.TempDir(), name)
	writeBytes(t, path, content)
	return path, content
}

func TestReadRawAnswersARangeWith206(t *testing.T) {
	path, content := mediaFile(t, "clip.mp4", 64)
	rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path),
		http.Header{"Range": {"bytes=2-5"}, "Accept-Encoding": {"gzip"}}, nil)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status %d, want 206: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 2-5/64" {
		t.Errorf("Content-Range %q", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), content[2:6]) {
		t.Errorf("body %v, want %v", rec.Body.Bytes(), content[2:6])
	}
	if rec.Header().Get("Content-Encoding") != "" {
		t.Error("a range was compressed")
	}
	if rec.Header().Get("Content-Type") != "video/mp4" {
		t.Errorf("type %q", rec.Header().Get("Content-Type"))
	}
}

func TestReadRawOpenEndedRange(t *testing.T) {
	path, content := mediaFile(t, "clip.webm", 100)
	rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path),
		http.Header{"Range": {"bytes=90-"}}, nil)
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Range") != "bytes 90-99/100" {
		t.Fatalf("status %d range %q", rec.Code, rec.Header().Get("Content-Range"))
	}
	if !bytes.Equal(rec.Body.Bytes(), content[90:]) {
		t.Error("wrong bytes")
	}
}

func TestReadRawRefusesARangePastTheEnd(t *testing.T) {
	path, _ := mediaFile(t, "clip.mp4", 10)
	rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path),
		http.Header{"Range": {"bytes=50-60"}}, nil)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("status %d, want 416", rec.Code)
	}
}

func TestReadRawAdvertisesRanges(t *testing.T) {
	path, content := mediaFile(t, "clip.mp4", 32)
	rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path), nil, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("status %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("Accept-Ranges") != "bytes" {
		t.Errorf("Accept-Ranges %q", rec.Header().Get("Accept-Ranges"))
	}
}

func TestReadRawStill304sOnAMatchingETag(t *testing.T) {
	path, _ := mediaFile(t, "clip.mp4", 32)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"If-None-Match": {fileETag(info)}, "Range": {"bytes=0-3"}}
	rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path), header, nil)
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("status %d body %d bytes, want an empty 304", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("ETag") != fileETag(info) {
		t.Errorf("ETag %q", rec.Header().Get("ETag"))
	}
}

func TestReadRawMarksEveryAnswerInert(t *testing.T) {
	dir := t.TempDir()
	page := filepath.Join(dir, "x.html")
	write(t, page, "<script>alert(1)</script>")
	picture := filepath.Join(dir, "x.svg")
	write(t, picture, `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	for _, path := range []string{page, picture} {
		rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path), nil, nil)
		h := rec.Header()
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: nosniff %q", path, h.Get("X-Content-Type-Options"))
		}
		if csp := h.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox;") || !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("%s: CSP %q", path, csp)
		}
	}
}

func TestReadRawNamesMediaTypes(t *testing.T) {
	want := map[string]string{
		"a.mp4": "video/mp4", "a.webm": "video/webm", "a.mov": "video/quicktime",
		"a.mkv": "video/x-matroska", "a.mp3": "audio/mpeg", "a.wav": "audio/wav",
		"a.ogg": "audio/ogg", "a.m4a": "audio/mp4", "a.PNG": "image/png",
		"a.jpg": "image/jpeg", "a.webp": "image/webp",
	}
	dir := t.TempDir()
	for name, ctype := range want {
		path := filepath.Join(dir, name)
		writeBytes(t, path, []byte{0, 1, 2, 3, 0xff})
		rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path), nil, nil)
		if got := rec.Header().Get("Content-Type"); got != ctype {
			t.Errorf("%s: %q, want %q", name, got, ctype)
		}
	}
}

func TestReadRawStreamsPastTheLimitOnlyWhenAsked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.mp4")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxFileSize + 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("tail"), maxFileSize-3); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawURL(path), nil, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an old client got %d, want the 413 it always got", rec.Code)
	}

	for _, extra := range []url.Values{{"stream": {"1"}}, {"download": {"1"}}} {
		rec = serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawQuery(path, extra), nil, nil)
		if rec.Code != http.StatusOK || rec.Body.Len() != maxFileSize+1 {
			t.Errorf("%v: status %d, %d bytes", extra, rec.Code, rec.Body.Len())
		}
	}

	rec = serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawQuery(path, url.Values{"stream": {"1"}}),
		http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", maxFileSize-3, maxFileSize)}}, nil)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "tail" {
		t.Fatalf("range in a big file: status %d body %q", rec.Code, rec.Body.String())
	}

	json := serve(t, (&PublicServer{}).handleReadFile, http.MethodGet, rawQuery(path, url.Values{"stream": {"1"}}), nil, nil)
	if json.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("the JSON read lifted its limit: %d", json.Code)
	}
}

func TestReadRawStreamRefusesDirectoriesAndMissingPaths(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		path   string
		status int
		code   string
	}{
		{dir, http.StatusBadRequest, "is_directory"},
		{filepath.Join(dir, "gone.mp4"), http.StatusNotFound, "not_found"},
	} {
		for _, extra := range []url.Values{{"stream": {"1"}}, {"download": {"1"}}} {
			rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawQuery(c.path, extra), nil, nil)
			if rec.Code != c.status || decodeBody(t, rec)["code"] != c.code {
				t.Errorf("%s %v: status %d body %s", c.path, extra, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Content-Disposition") != "" {
				t.Errorf("%s %v: an error was named as a download", c.path, extra)
			}
		}
	}
}

func TestReadRawDownloadNamesTheFileSafely(t *testing.T) {
	names := []string{
		"report.pdf",
		`say "hi".txt`,
		"semi;colon.txt",
		"back\\slash.txt",
		"new\nline.txt",
		"carriage\rreturn.txt",
		"naïve résumé 日本.mp4",
		"pct%41.txt",
	}
	dir := t.TempDir()
	for _, name := range names {
		path := filepath.Join(dir, name)
		write(t, path, "x")
		rec := serve(t, (&PublicServer{}).handleReadRaw, http.MethodGet, rawQuery(path, url.Values{"download": {"1"}}), nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: status %d", name, rec.Code)
		}
		header := rec.Header().Get("Content-Disposition")
		if strings.ContainsAny(header, "\r\n") {
			t.Fatalf("%q: control byte in %q", name, header)
		}
		media, params, err := mime.ParseMediaType(header)
		if err != nil {
			t.Fatalf("%q: %q does not parse: %v", name, header, err)
		}
		if media != "attachment" || params["filename"] != name {
			t.Errorf("%q: parsed as %q %q", name, media, params["filename"])
		}
		fallback := strings.SplitN(header, `filename="`, 2)[1]
		fallback = fallback[:strings.Index(fallback, `"`)]
		for _, c := range []byte(fallback) {
			if c < 0x20 || c >= 0x7f || c == '\\' {
				t.Errorf("%q: fallback %q holds %q", name, fallback, c)
			}
		}
	}
}

func TestAttachmentDispositionEncodesEveryUnsafeByte(t *testing.T) {
	got := attachmentDisposition("a b\"\n.txt")
	want := `attachment; filename="a b__.txt"; filename*=UTF-8''a%20b%22%0A.txt`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestLooksLikeTextForgivesACutCharacter(t *testing.T) {
	text := []byte(strings.Repeat("a", 10) + "日本")
	cut := text[:len(text)-1]
	if !looksLikeText(cut, false) {
		t.Error("a head cut inside a character was called binary")
	}
	if looksLikeText(cut, true) {
		t.Error("a complete file ending in half a character was called text")
	}
	if looksLikeText([]byte("a\x00b"), false) {
		t.Error("NUL called text")
	}
}
