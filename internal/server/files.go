package server

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxFileSize = 10 * 1024 * 1024 // 10 MB hard limit
)

type fileEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
	// Ignored is set only when a warm index under a git root can say; absent
	// means "unknown", which a client must not dim. See spec 65, B2.
	Ignored *bool `json:"ignored,omitempty"`
}

// hiddenEntries are never listed. They are version-control internals, which a
// person browsing source never means to open, and which change on every git
// command — so listing them would also announce a folder change for each one.
var hiddenEntries = map[string]bool{".git": true, ".hg": true, ".svn": true}

// handleListFiles lists entries in the directory at the given path query param.
func (s *PublicServer) handleListFiles(w http.ResponseWriter, r *http.Request) {
	timing := timingFrom(r.Context())
	clean, ok := requirePath(w, r)
	if !ok {
		return
	}

	started := time.Now()
	info, err := os.Stat(clean)
	timing.since("stat", started)
	if err != nil {
		statFailed(w, err)
		return
	}
	if !info.IsDir() {
		jsonErrorCode(w, "path is not a directory", http.StatusBadRequest, "bad_path")
		return
	}

	started = time.Now()
	result, err := listDir(clean)
	timing.since("read", started)
	if err != nil {
		statFailed(w, err)
		return
	}

	started = time.Now()
	if ignored := fileIndexes.ignoredIn(clean); ignored != nil {
		for i := range result {
			v := ignored(result[i].Name, result[i].IsDir)
			result[i].Ignored = &v
		}
	}
	timing.since("index", started)

	// Reading a directory is what subscribes to it. See filewatch.go.
	s.files().Watch(clean, WatchDir)

	jsonResponse(w, http.StatusOK, map[string]interface{}{
		"path":    clean,
		"entries": result,
	})
}

// listDir reads one directory into the shape the API returns.
//
// Shared with the file watcher's digest (filewatch.go) on purpose: a digest
// built from the same entries as the answer cannot disagree with what the
// client has on screen.
func listDir(clean string) ([]fileEntry, error) {
	entries, err := os.ReadDir(clean)
	if err != nil {
		return nil, err
	}

	result := make([]fileEntry, 0, len(entries))
	for _, e := range entries {
		if hiddenEntries[e.Name()] {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		result = append(result, fileEntry{
			Name:    e.Name(),
			Path:    filepath.Join(clean, e.Name()),
			IsDir:   e.IsDir(),
			Size:    fi.Size(),
			ModTime: fi.ModTime().UTC().Format(time.RFC3339),
		})
	}

	// Dirs first, then files, each group alphabetical.
	sort.Slice(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		return strings.ToLower(result[i].Name) < strings.ToLower(result[j].Name)
	})
	return result, nil
}

// handleReadFile returns the content of the file at the given path query param.
// Returns 413 if the file exceeds maxFileSize.
func (s *PublicServer) handleReadFile(w http.ResponseWriter, r *http.Request) {
	timing := timingFrom(r.Context())
	clean, info, ok := statReadable(w, r, true)
	if !ok {
		return
	}

	tag := fileETag(info)
	w.Header().Set("ETag", tag)
	if etagMatches(r.Header.Get("If-None-Match"), tag) {
		s.files().Watch(clean, WatchFile)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	started := time.Now()
	content, err := os.ReadFile(clean)
	timing.since("read", started)
	if err != nil {
		statFailed(w, err)
		return
	}

	// Reading a file is what subscribes to it. See filewatch.go.
	s.files().Watch(clean, WatchFile)

	body := map[string]interface{}{
		"path":     clean,
		"size":     info.Size(),
		"mod_time": info.ModTime().UTC().Format(time.RFC3339),
		"etag":     tag,
	}
	text, encoding := encodeFileContent(content, r.URL.Query().Get("encoding"))
	body["content"] = text
	if encoding != "" {
		body["encoding"] = encoding
	}
	jsonResponse(w, http.StatusOK, body)
}

// handleReadRaw serves a file's bytes as they are: no JSON, no base64, and a
// 304 after one stat when the caller already holds them. See spec 65, 1.1.
//
// The body is streamed through http.ServeContent, so Range requests get a 206
// and a media element can seek. The 10 MB limit stays for callers that read
// the whole body into memory; `stream=1` and `download=1` lift it. See spec 67.
func (s *PublicServer) handleReadRaw(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	download := query.Get("download") == "1"
	limited := !download && query.Get("stream") != "1"
	clean, info, ok := statReadable(w, r, limited)
	if !ok {
		return
	}

	h := w.Header()
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", rawContentPolicy)
	if download {
		h.Set("Content-Disposition", attachmentDisposition(filepath.Base(clean)))
	}
	setRawValidators(h, info)
	if etagMatches(r.Header.Get("If-None-Match"), fileETag(info)) {
		s.files().Watch(clean, WatchFile)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	f, info, head, err := openRaw(r, clean)
	if err != nil {
		statFailed(w, err)
		return
	}
	defer func() {
		if err := f.Close(); err != nil {
			log.Printf("files: close %s: %v", clean, err)
		}
	}()
	s.files().Watch(clean, WatchFile)

	// Stamped again from the open file: the stat above can be a moment older
	// than the bytes about to go out.
	setRawValidators(h, info)
	text := looksLikeText(head, info.Size() <= int64(len(head)))
	encoding := "binary"
	if text {
		encoding = "utf8"
	}
	h.Set("X-Helios-Encoding", encoding)
	h.Set("Content-Type", rawContentType(clean, head, text))
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// rawContentPolicy applies only when a raw URL is opened as a document. An
// HTML or SVG file then draws in an opaque origin with no scripts, so it
// cannot reach the daemon's API. An <img> or <video> ignores the header.
const rawContentPolicy = "sandbox; default-src 'none'; img-src 'self' data:; " +
	"media-src 'self'; style-src 'unsafe-inline'"

// rawSniffBytes is how much of a file decides utf8 or binary.
const rawSniffBytes = 32 * 1024

func setRawValidators(h http.Header, info os.FileInfo) {
	h.Set("ETag", fileETag(info))
	h.Set("X-Helios-Mod-Time", info.ModTime().UTC().Format(time.RFC3339))
	h.Set("X-Helios-Size", strconv.FormatInt(info.Size(), 10))
}

// openRaw opens the file, stats the open handle, and reads the head that
// decides the content type. The file is left at offset zero for ServeContent.
func openRaw(r *http.Request, clean string) (*os.File, os.FileInfo, []byte, error) {
	timing := timingFrom(r.Context())
	started := time.Now()
	defer timing.since("read", started)
	f, err := os.Open(clean)
	if err != nil {
		return nil, nil, nil, err
	}
	info, err := f.Stat()
	if err == nil {
		var head []byte
		head, err = readHead(f, rawSniffBytes)
		if err == nil {
			return f, info, head, nil
		}
	}
	if cerr := f.Close(); cerr != nil {
		log.Printf("files: close %s: %v", clean, cerr)
	}
	return nil, nil, nil, err
}

// readHead reads up to n bytes from the start of f and seeks back to it.
func readHead(f *os.File, n int) ([]byte, error) {
	head := make([]byte, n)
	got, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read head: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind: %w", err)
	}
	return head[:got], nil
}

// attachmentDisposition names a download safely.
//
// filename* carries the real name, percent-encoded byte by byte: anything
// that is not an RFC 5987 attr-char is escaped, so a quote, a semicolon, CR,
// LF or a non-ASCII byte can never end the header or start another. filename
// is the fallback for clients that predate filename*: printable ASCII only,
// with every byte that could break the quoting turned into "_".
func attachmentDisposition(name string) string {
	var fallback, encoded strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 0x20 && c < 0x7f && c != '"' && c != '\\' {
			fallback.WriteByte(c)
		} else {
			fallback.WriteByte('_')
		}
		if isAttrChar(c) {
			encoded.WriteByte(c)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", c)
		}
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback.String(), encoded.String())
}

// isAttrChar is RFC 5987's attr-char: the bytes that may appear unescaped in
// an ext-value.
func isAttrChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$&+-.^_`|~", c) >= 0
}

// requirePath reads and resolves the path query param.
func requirePath(w http.ResponseWriter, r *http.Request) (string, bool) {
	path := r.URL.Query().Get("path")
	if path == "" {
		jsonErrorCode(w, "missing path", http.StatusBadRequest, "bad_path")
		return "", false
	}
	clean, err := resolveSafePath(path)
	if err != nil {
		jsonErrorCode(w, err.Error(), http.StatusBadRequest, "bad_path")
		return "", false
	}
	return clean, true
}

// statReadable is the shared front half of both read routes: resolve, stat,
// refuse directories and, when limited, oversize files. It answers the
// request itself on any failure.
func statReadable(w http.ResponseWriter, r *http.Request, limited bool) (string, os.FileInfo, bool) {
	clean, ok := requirePath(w, r)
	if !ok {
		return "", nil, false
	}
	started := time.Now()
	info, err := os.Stat(clean)
	timingFrom(r.Context()).since("stat", started)
	if err != nil {
		statFailed(w, err)
		return "", nil, false
	}
	if info.IsDir() {
		jsonErrorCode(w, "path is a directory", http.StatusBadRequest, "is_directory")
		return "", nil, false
	}
	if limited && info.Size() > maxFileSize {
		jsonResponse(w, http.StatusRequestEntityTooLarge, map[string]interface{}{
			"error":    "file_too_large",
			"message":  "file exceeds 10 MB server limit",
			"code":     "too_large",
			"size":     info.Size(),
			"max_size": maxFileSize,
			"limit":    maxFileSize,
		})
		return "", nil, false
	}
	return clean, info, true
}

// statFailed answers a failed stat or read with the status and code that say
// what actually went wrong. Anything that is not a permission problem keeps
// the 404 these routes always gave.
func statFailed(w http.ResponseWriter, err error) {
	if errors.Is(err, fs.ErrPermission) {
		jsonErrorCode(w, "permission denied", http.StatusForbidden, "permission_denied")
		return
	}
	jsonErrorCode(w, "path not found", http.StatusNotFound, "not_found")
}

// fileETag is a weak validator built from one stat. A content hash would cost
// about 20 ms on 10 MB on every request, which defeats the 304 it exists for;
// size and nanosecond mtime together do not collide in practice.
func fileETag(info os.FileInfo) string {
	return fmt.Sprintf(`W/"%d-%d"`, info.Size(), info.ModTime().UnixNano())
}

// etagMatches applies If-None-Match / If-Match's weak comparison: a list of
// tags, any of which may match, and "*" for any.
func etagMatches(header, tag string) bool {
	if header == "" {
		return false
	}
	want := strings.TrimPrefix(tag, "W/")
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == want {
			return true
		}
	}
	return false
}

// looksLikeText is the raw route's utf8/binary verdict: valid UTF-8 with no
// NUL near the start, the same test the grep fallback uses for binaries.
//
// head may be only the start of the file. When it is not complete, a
// multi-byte character cut by the end of head is not counted against it.
func looksLikeText(head []byte, complete bool) bool {
	start := head
	if len(start) > 8000 {
		start = start[:8000]
	}
	if bytes.IndexByte(start, 0) >= 0 {
		return false
	}
	if !complete {
		head = trimPartialRune(head)
	}
	return utf8.Valid(head)
}

// trimPartialRune drops an incomplete UTF-8 sequence from the end of b.
func trimPartialRune(b []byte) []byte {
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if !utf8.RuneStart(b[len(b)-i]) {
			continue
		}
		if utf8.FullRune(b[len(b)-i:]) {
			return b
		}
		return b[:len(b)-i]
	}
	return b
}

// rawContentType names the bytes for the client.
//
// The extension comes first, but only where it can be trusted. System MIME
// tables call .ts an MPEG transport stream, and a TypeScript file served as
// video/mp2t is a file no browser will show as text. So for text the
// extension's answer is kept only when it is itself a text type; otherwise the
// file is plain text. Binary content takes the built-in media table, then the
// system table, then sniffing.
func rawContentType(path string, content []byte, text bool) string {
	ext := strings.ToLower(filepath.Ext(path))
	byExt := mime.TypeByExtension(ext)
	if text {
		if byExt != "" && compressibleType(byExt) {
			return withCharset(byExt)
		}
		return "text/plain; charset=utf-8"
	}
	if known, ok := mediaTypes[ext]; ok {
		return known
	}
	if byExt != "" {
		return byExt
	}
	return http.DetectContentType(content)
}

// mediaTypes names what a media element or an <img> must be told, whatever
// the host's MIME table says. Many hosts do not know .mkv, and macOS knows
// few of these at all. See spec 67, 1.4.
var mediaTypes = map[string]string{
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".webm": "video/webm",
	".mov":  "video/quicktime",
	".mkv":  "video/x-matroska",
	".ogv":  "video/ogg",
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/ogg",
	".m4a":  "audio/mp4",
	".aac":  "audio/aac",
	".flac": "audio/flac",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".ico":  "image/x-icon",
	".svg":  "image/svg+xml",
}

func withCharset(ctype string) string {
	media, params, err := mime.ParseMediaType(ctype)
	if err != nil {
		return ctype
	}
	params["charset"] = "utf-8"
	return mime.FormatMediaType(media, params)
}

/*
encodeFileContent renders a file for JSON, base64 when asked and needed.

A PNG put through string() is not valid UTF-8, and the JSON encoder replaces
every bad byte with U+FFFD — so the plain form loses the file rather than
mangling it, and no client can recover an image from it.

Opt-in, on ?encoding=auto, because base64 is plain ASCII with no NUL: a client
written before this asks for nothing, and would print the encoding instead of
saying "binary file", which is the correct answer it gives today. Callers that
pass the parameter are declaring they read the encoding field.

Text is never base64'd. It would cost a third more bytes on the path the editor
uses, for nothing.
*/
func encodeFileContent(content []byte, want string) (text, encoding string) {
	if want != "auto" {
		return string(content), ""
	}
	if utf8.Valid(content) {
		return string(content), "utf8"
	}
	return base64.StdEncoding.EncodeToString(content), "base64"
}

// resolveSafePath cleans and resolves the path, rejecting traversal attempts.
// Expands a leading ~ to the current user's home directory.
func resolveSafePath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	// Reject paths that try to escape via symlinks by resolving them.
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// Path doesn't exist yet or symlink broken — use abs directly.
		// os.Stat will catch non-existent paths later.
		return abs, nil
	}
	return resolved, nil
}
