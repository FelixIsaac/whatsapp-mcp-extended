package logsafe

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func TestRedact(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"phone id", "from 6500001234@s.whatsapp.net", "from …1234@s.whatsapp.net"},
		{"phone id with device", "6500001234:12@s.whatsapp.net", "…1234:12@s.whatsapp.net"},
		{"LID", "123456789012345@lid", "…2345@lid"},
		{"group", "120363000000009876@g.us", "…9876@g.us"},
		{"old group id holds a phone number", "6500001234-1612345678@g.us", "…1234-…5678@g.us"},
		{"broken id with dots", "Failed to parse JID 6500001234.1.2@s.whatsapp.net", "Failed to parse JID …1234.1.2@s.whatsapp.net"},
		{"bare phone number", "for phone +6500001234 (expires in 160s)", "for phone +…1234 (expires in 160s)"},
		{"signal address", "from 6500001234_1 to 6500001234:0", "from …1234_1 to …1234:0"},
		{"media folder", "store/6500001234_s.whatsapp.net", "store/…1234_s.whatsapp.net"},
		{"API path", "/api/group/120363000000009876@g.us", "/api/group/…9876@g.us"},
		{"message id is kept", "message 3EB0123456789ABCDEF012 failed", "message 3EB0123456789ABCDEF012 failed"},
		{"client version is kept", "Client outdated (405) connect failure (client version: 2.3000.1012345678)", "Client outdated (405) connect failure (client version: 2.3000.1012345678)"},
		{"times, counts and addresses are kept", "2026-12-26T05:17:36Z 172.18.0.10:41234 stored 123456", "2026-12-26T05:17:36Z 172.18.0.10:41234 stored 123456"},
		{"status", "status@broadcast", "status@broadcast"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Redact(tt.in); got != tt.want {
				t.Errorf("Redact() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCause(t *testing.T) {
	pathErr := &fs.PathError{Op: "open", Path: "store/x/MARKFILE.pdf", Err: fs.ErrPermission}
	urlErr := &url.Error{Op: "Post", URL: "https://example.com/MARKTOKEN", Err: errors.New("connection refused")}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"path", pathErr, "open: permission denied"},
		{"wrapped path", fmt.Errorf("write: %w", pathErr), "open: permission denied"},
		{"URL", urlErr, "Post: connection refused"},
		{"rename", &os.LinkError{Op: "rename", Old: "x/MARKFILE.tmp", New: "x/MARKFILE", Err: fs.ErrPermission}, "rename: permission denied"},
		{"joined", errors.Join(pathErr, urlErr), "open: permission denied\nPost: connection refused"},
		{"other", errors.New("disk full"), "disk full"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Cause(tt.err).Error(); got != tt.want {
				t.Errorf("Cause() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://MARKUSER@hooks.example.com:8443/T0/MARKTOKEN?key=MARKTOKEN": "hooks.example.com:8443",
		"http://[::1": "(invalid URL)",
		"":            "(invalid URL)",
	} {
		if got := Host(in); got != want {
			t.Errorf("Host(%q) = %q, want %q", in, got, want)
		}
	}
}

type lastLine struct{ line *string }

func (l lastLine) set(level, msg string, args []any) { *l.line = level + fmt.Sprintf(msg, args...) }
func (l lastLine) Errorf(msg string, args ...any)    { l.set("E ", msg, args) }
func (l lastLine) Warnf(msg string, args ...any)     { l.set("W ", msg, args) }
func (l lastLine) Infof(msg string, args ...any)     { l.set("I ", msg, args) }
func (l lastLine) Debugf(msg string, args ...any)    { l.set("D ", msg, args) }
func (l lastLine) Sub(string) waLog.Logger           { return l }

// The library's own lines hold full ids, and it prints whole protocol nodes when handling
// one is slow. Those nodes carry push names and group names as attributes.
func TestWrapCoversLibraryLines(t *testing.T) {
	var got string
	log := Wrap(lastLine{&got}).Sub("Recv")
	chat := types.NewJID("120363000000009876", types.GroupServer)
	sender := types.NewJID("6500001234", types.DefaultUserServer)
	node := waBinary.Node{
		Tag:   "notification",
		Attrs: waBinary.Attrs{"id": "3EB0A1", "from": chat, "participant": sender, "notify": "MARKPUSH", "type": "w:gp2"},
		Content: []waBinary.Node{
			{Tag: "subject", Attrs: waBinary.Attrs{"subject": "MARKGROUP"}},
			{Tag: "body", Content: []byte("MARKTEXT")},
		},
	}
	const outline = `<notification from="…9876@g.us" id="3EB0A1" notify="…" participant="…1234@s.whatsapp.net" type="w:gp2">` +
		`<subject subject="…"/><body/></notification>`

	tests := []struct {
		name string
		call func()
		want string
	}{
		{"decrypt warning", func() {
			log.Warnf("Error decrypting message %s from %s in %s: %v", "3EB0A1", sender, chat, errors.New("no session"))
		},
			"W Error decrypting message 3EB0A1 from …1234@s.whatsapp.net in …9876@g.us: no session"},
		{"node", func() { log.Warnf("Node handling took %s for %s", "6s", node) }, "W Node handling took 6s for " + outline},
		{"node pointer", func() { log.Errorf("Unknown stream error: %s", &node) }, "E Unknown stream error: " + outline},
		{"refused connection keeps its reason", func() {
			log.Warnf("Unknown connect failure: %s", &waBinary.Node{Tag: "failure", Attrs: waBinary.Attrs{"reason": "499", "message": "try later"}})
		},
			`W Unknown connect failure: <failure message="try later" reason="499"/>`},
		{"library debug lines are dropped", func() {
			got = "nothing"
			NoDebug(log).Sub("x").Debugf("Push name of %s changed to %s", sender, "MARKPUSH")
		}, "nothing"},
		{"percent sign in a value", func() { log.Infof("got %s", "100%d") }, "I got 100%d"},
		{"debug", func() { log.Debugf("JID: %v", sender) }, "D JID: …1234@s.whatsapp.net"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.call(); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}
