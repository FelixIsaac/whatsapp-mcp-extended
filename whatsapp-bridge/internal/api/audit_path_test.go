package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestAuditPathHoldsNoGroupName(t *testing.T) {
	var got string
	mux := http.NewServeMux()
	for _, route := range []string{"/api/send", "/api/webhooks/", "/api/group/", "/api/group/create"} {
		mux.HandleFunc(route, func(_ http.ResponseWriter, r *http.Request) { got = auditPath(r) })
	}
	for path, want := range map[string]string{
		"/api/send":                          "/api/send",
		"/api/group/create":                  "/api/group/create",
		"/api/webhooks/3/test":               "/api/webhooks/3/test",
		"/api/group/120363000000009876@g.us": "/api/group/120363000000009876@g.us", // shortened by the audit logger
		"/api/group/MARKGROUP chat":          "/api/group/…",
		"/api/group/markgroup":               "/api/group/…",
	} {
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, (&url.URL{Path: path}).String(), nil))
		if got != want {
			t.Errorf("auditPath(%q) = %q, want %q", path, got, want)
		}
	}
}
