package webhook

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"whatsapp-bridge/internal/types"

	waLog "go.mau.fi/whatsmeow/util/log"
)

type errorLines struct {
	waLog.Logger
	b *strings.Builder
}

func (l errorLines) Errorf(msg string, args ...any) { fmt.Fprintf(l.b, msg+"\n", args...) }

// Go puts the whole URL in a request error, and a webhook URL can hold a token.
func TestFailedDeliveryLogHoldsNoURL(t *testing.T) {
	closed := httptest.NewServer(nil)
	closed.Close()

	tests := []struct{ name, url, want string }{
		{"no answer", closed.URL + "/MARKTOKEN", "connect"},
		{"broken URL", "http://example.com/MARKTOKEN\x7f", "invalid control character"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log strings.Builder
			ds := NewDeliveryService(nil, errorLines{waLog.Noop, &log})
			if ok, _, _ := ds.sendHTTPRequest(&types.WebhookConfig{WebhookURL: tt.url}, []byte("{}")); ok {
				t.Fatal("delivery succeeded, want failure")
			}
			if strings.Contains(log.String(), "MARKTOKEN") {
				t.Errorf("webhook URL in log: %s", log.String())
			}
			if !strings.Contains(log.String(), tt.want) {
				t.Errorf("log misses the reason %q: %s", tt.want, log.String())
			}
		})
	}
}
