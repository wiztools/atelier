package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// writeCountingRecorder counts body writes: each one reaches WebKit as its own
// delivery. The embedded interface hides the recorder's other methods, the way
// Wails' writer offers nothing beyond http.ResponseWriter.
type writeCountingRecorder struct {
	http.ResponseWriter
	writes int
}

func (w *writeCountingRecorder) Write(p []byte) (int, error) {
	w.writes++
	return w.ResponseWriter.Write(p)
}

// TestArtifactHandlerDeliversImagesWhole pins that an image's body is ONE
// write (see wholeBodyWriter), with ranges and revalidation intact, while
// other media keep streaming in pieces.
func TestArtifactHandlerDeliversImagesWhole(t *testing.T) {
	dir := t.TempDir()
	data := bytes.Repeat([]byte("atelier!"), 64*1024) // 512 KiB
	for _, name := range []string{"page.png", "clip.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	serve := func(name string, header http.Header) (*httptest.ResponseRecorder, int) {
		req := httptest.NewRequest(http.MethodGet, artifactPrefix+filepath.Join(dir, name), nil)
		for key, values := range header {
			req.Header[key] = values
		}
		rec := httptest.NewRecorder()
		counter := &writeCountingRecorder{ResponseWriter: rec}
		artifactHandler(counter, req)
		return rec, counter.writes
	}

	rec, writes := serve("page.png", nil)
	if rec.Code != http.StatusOK || writes != 1 || !bytes.Equal(rec.Body.Bytes(), data) {
		t.Errorf("image: status %d, %d writes, %d bytes; want 200, 1 write, %d bytes", rec.Code, writes, rec.Body.Len(), len(data))
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Errorf("image content type = %q", got)
	}
	modified := rec.Header().Get("Last-Modified")

	rec, writes = serve("page.png", http.Header{"Range": {"bytes=8-100007"}})
	if rec.Code != http.StatusPartialContent || writes != 1 || !bytes.Equal(rec.Body.Bytes(), data[8:100008]) {
		t.Errorf("image range: status %d, %d writes, %d bytes", rec.Code, writes, rec.Body.Len())
	}
	rec, _ = serve("page.png", http.Header{"If-Modified-Since": {modified}})
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Errorf("image revalidation: status %d, %d bytes", rec.Code, rec.Body.Len())
	}

	rec, writes = serve("clip.mp4", nil)
	if writes < 2 || !bytes.Equal(rec.Body.Bytes(), data) {
		t.Errorf("video: %d writes, %d bytes; want it streamed whole in pieces", writes, rec.Body.Len())
	}
}

// TestPrependMissingPathDirs pins the GUI PATH augmentation merge: existing
// Homebrew directories are prepended in order, anything already on the PATH
// (or nonexistent) is left alone, and an empty PATH degrades to just the
// prepended entries.
func TestPrependMissingPathDirs(t *testing.T) {
	always := func(string) bool { return true }
	never := func(string) bool { return false }

	if got := prependMissingPathDirs("/usr/bin:/bin", []string{"/opt/homebrew/bin", "/usr/local/bin"}, always); got != "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin" {
		t.Errorf("both missing: got %q", got)
	}
	if got := prependMissingPathDirs("/opt/homebrew/bin:/usr/bin:/bin", []string{"/opt/homebrew/bin", "/usr/local/bin"}, always); got != "/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin" {
		t.Errorf("one already present: got %q", got)
	}
	if got := prependMissingPathDirs("/opt/homebrew/bin:/usr/local/bin:/usr/bin", []string{"/opt/homebrew/bin", "/usr/local/bin"}, always); got != "/opt/homebrew/bin:/usr/local/bin:/usr/bin" {
		t.Errorf("all present must be a no-op: got %q", got)
	}
	if got := prependMissingPathDirs("/usr/bin:/bin", []string{"/opt/homebrew/bin", "/usr/local/bin"}, never); got != "/usr/bin:/bin" {
		t.Errorf("nonexistent dirs must not be added: got %q", got)
	}
	if got := prependMissingPathDirs("", []string{"/opt/homebrew/bin", "/usr/local/bin"}, always); got != "/opt/homebrew/bin:/usr/local/bin" {
		t.Errorf("empty path: got %q", got)
	}
	if got := prependMissingPathDirs("/usr/bin", []string{"/opt/homebrew/bin", "/opt/homebrew/bin"}, always); got != "/opt/homebrew/bin:/usr/bin" {
		t.Errorf("duplicate dir entries must not repeat: got %q", got)
	}
	if got := prependMissingPathDirs("/usr/bin", nil, always); got != "/usr/bin" {
		t.Errorf("no dirs must be a no-op: got %q", got)
	}
	if got := prependMissingPathDirs("/opt/homebrew/bin/:/usr/bin", []string{"/opt/homebrew/bin"}, always); got != "/opt/homebrew/bin/:/usr/bin" {
		t.Errorf("a trailing-slash variant of an entry counts as present: got %q", got)
	}
}
