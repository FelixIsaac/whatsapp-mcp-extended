package whatsapp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"whatsapp-bridge/internal/config"
	"whatsapp-bridge/internal/logsafe"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// lineLog collects log lines in a builder.
type lineLog struct{ b *strings.Builder }

func (l lineLog) Errorf(msg string, args ...any) { fmt.Fprintf(l.b, msg+"\n", args...) }
func (l lineLog) Warnf(msg string, args ...any)  { fmt.Fprintf(l.b, msg+"\n", args...) }
func (l lineLog) Infof(msg string, args ...any)  { fmt.Fprintf(l.b, msg+"\n", args...) }
func (l lineLog) Debugf(msg string, args ...any) { fmt.Fprintf(l.b, msg+"\n", args...) }
func (l lineLog) Sub(string) waLog.Logger        { return l }

// The path of a downloaded file holds the chat id and the sender's file name. The log must
// still say which file it was: kind, message id, short chat id. All cases end before the
// download itself, so nothing goes over the network.
func TestAutoDownloadLogHoldsNoFileName(t *testing.T) {
	const chat, file = "6500001234@s.whatsapp.net", "MARKFILE.pdf"
	tests := []struct {
		name  string
		limit uint32
		setup func(t *testing.T, path string)
		want  string
	}{
		{"over the size cap", 1, func(*testing.T, string) {},
			"auto-download: skipping document 3EB0A1 in …1234@s.whatsapp.net: 9765 KB is over MEDIA_MAX_DOWNLOAD_MB\n"},
		{"already there", 0, func(t *testing.T, path string) {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "auto-download: document 3EB0A1 in …1234@s.whatsapp.net already exists, skipping\n"},
		{"folder cannot be made", 0, func(t *testing.T, _ string) {
			if err := os.WriteFile("store", nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "auto-download: folder for document 3EB0A1 in …1234@s.whatsapp.net: mkdir: not a directory\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			tt.setup(t, autoDownloadPath(chat, "3EB0A1", file))
			var got strings.Builder
			c := &Client{logger: logsafe.Wrap(lineLog{&got}), cfg: &config.Config{MediaMaxDownloadMB: tt.limit}}
			c.autoDownloadMedia("3EB0A1", chat, "document", file, "", "", nil, nil, nil, 10_000_000)
			if got.String() != tt.want {
				t.Errorf("log = %q, want %q", got.String(), tt.want)
			}
		})
	}
}
