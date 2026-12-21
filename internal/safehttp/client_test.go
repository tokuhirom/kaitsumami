package safehttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGet_BlocksLoopback(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()

	_, err := New("test", false).Get(context.Background(), srv.URL, Options{MaxBytes: 10})
	if !errors.Is(err, errBlockedAddress) {
		t.Fatalf("err = %v, want errBlockedAddress", err)
	}
	if hit {
		t.Fatal("the loopback server was contacted")
	}
}

func TestGet_RejectsOtherSchemes(t *testing.T) {
	for _, u := range []string{"file:///etc/passwd", "gopher://example.com/", "http://"} {
		if _, err := New("test", true).Get(context.Background(), u, Options{MaxBytes: 10}); err == nil {
			t.Errorf("Get(%q) succeeded", u)
		}
	}
}

func TestGet_RedirectToOtherSchemeIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("file:///etc/passwd", http.StatusFound))
	defer srv.Close()
	if _, err := New("test", true).Get(context.Background(), srv.URL, Options{MaxBytes: 10}); err == nil {
		t.Fatal("redirect to file:// was followed")
	}
}

func TestLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			w.(http.Flusher).Flush() // no Content-Length
		}
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	defer srv.Close()
	c := New("test", true)
	if _, err := c.Get(context.Background(), srv.URL, Options{MaxBytes: 99}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Get err = %v, want ErrTooLarge", err)
	}
	dest := filepath.Join(t.TempDir(), "a")
	for _, p := range []string{"/", "/chunked"} {
		if err := c.Download(context.Background(), srv.URL+p, dest, 99); !errors.Is(err, ErrTooLarge) {
			t.Errorf("Download(%s) err = %v, want ErrTooLarge", p, err)
		}
	}
	if err := c.Download(context.Background(), srv.URL, dest, 100); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dest); len(b) != 100 {
		t.Errorf("downloaded %d bytes, want 100", len(b))
	}
}
