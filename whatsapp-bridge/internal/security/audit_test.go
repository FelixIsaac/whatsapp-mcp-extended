package security

import (
	"log"
	"strings"
	"testing"
)

// Every authenticated API call is logged with its path, and some paths hold a chat id.
func TestAuditLogShortensChatIDs(t *testing.T) {
	var out strings.Builder
	audit := &AuditLogger{logger: log.New(&out, "[AUDIT] ", 0)}
	audit.Log(AuditEvent{EventType: "auth_success", IP: "172.18.0.10", Resource: "/api/group/120363000000009876@g.us", Status: "success"})

	got := out.String()
	if strings.Contains(got, "120363000000009876") {
		t.Errorf("full chat id in audit log: %s", got)
	}
	for _, want := range []string{`"event_type":"auth_success"`, `"ip":"172.18.0.10"`, `"resource":"/api/group/…9876@g.us"`} {
		if !strings.Contains(got, want) {
			t.Errorf("audit log misses %s: %s", want, got)
		}
	}
}
