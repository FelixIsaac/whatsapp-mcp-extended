package whatsapp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLimitTransport(t *testing.T) {
	const limit = 100
	tests := []struct {
		name    string
		size    int
		marked  bool
		chunked bool
		wantErr bool
	}{
		{name: "unmarked request is not limited", size: 1000},
		{name: "at the limit", size: limit + encryptedOverhead, marked: true},
		{name: "over the limit", size: limit + encryptedOverhead + 1, marked: true, wantErr: true},
		{name: "over the limit without Content-Length", size: 1000, marked: true, chunked: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.chunked {
					w.(http.Flusher).Flush()
				}
				_, _ = w.Write([]byte(strings.Repeat("a", tt.size)))
			}))
			defer srv.Close()

			ctx := context.Background()
			if tt.marked {
				ctx = withDownloadLimit(ctx, limit)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: limitTransport{http.DefaultTransport}}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			data, err := io.ReadAll(resp.Body)
			if tt.wantErr {
				if !errors.Is(err, errMediaTooLarge) {
					t.Fatalf("err = %v, want errMediaTooLarge", err)
				}
				return
			}
			if err != nil || len(data) != tt.size {
				t.Fatalf("read %d bytes, err %v; want %d", len(data), err, tt.size)
			}
		})
	}
}

func TestSweepMedia(t *testing.T) {
	now := time.Now()
	store := t.TempDir()
	outside := filepath.Join(t.TempDir(), "keep.jpg")

	tests := []struct {
		path     string
		old      bool
		wantKept bool
	}{
		{path: "messages.db", old: true, wantKept: true},
		{path: "whatsapp.db-wal", old: true, wantKept: true},
		{path: "backups/messages.db", old: true, wantKept: true},
		{path: "123_s.whatsapp.net/old.jpg", old: true},
		{path: "123_s.whatsapp.net/new.jpg", wantKept: true},
		{path: "456_g.us/old.mp4", old: true},
		{path: "789_lid/old.ogg", old: true},
		{path: "media/123@s.whatsapp.net/old.bin", old: true},
		{path: "media/123@s.whatsapp.net/new.bin", wantKept: true},
	}

	write := func(path string, old bool) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if old {
			then := now.AddDate(0, 0, -30)
			if err := os.Chtimes(path, then, then); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tt := range tests {
		write(filepath.Join(store, tt.path), tt.old)
	}
	write(outside, true)
	if err := os.Symlink(outside, filepath.Join(store, "media", "link.jpg")); err != nil {
		t.Fatal(err)
	}

	removed, err := sweepMedia(store, now.AddDate(0, 0, -7))
	if err != nil {
		t.Fatal(err)
	}
	if removed != 4 {
		t.Errorf("removed = %d, want 4", removed)
	}
	for _, tt := range tests {
		_, err := os.Stat(filepath.Join(store, tt.path))
		if kept := err == nil; kept != tt.wantKept {
			t.Errorf("%s: kept = %v, want %v", tt.path, kept, tt.wantKept)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("file behind a symlink was removed: %v", err)
	}
}
