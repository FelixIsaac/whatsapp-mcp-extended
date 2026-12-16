package api

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// withAuth sets the API key configuration for one test and restores it afterwards.
func withAuth(t *testing.T, key string, disabled bool) {
	t.Helper()
	authMu.RLock()
	oldKey, oldDisabled := authAPIKey, authDisabled
	authMu.RUnlock()
	ConfigureAuth(key, disabled)
	t.Cleanup(func() { ConfigureAuth(oldKey, oldDisabled) })
}

// withTrustedProxies sets TRUSTED_PROXIES for one test and restores it afterwards.
func withTrustedProxies(t *testing.T, spec string) {
	t.Helper()
	trustedProxiesMu.RLock()
	old := trustedProxies
	trustedProxiesMu.RUnlock()
	if err := ConfigureTrustedProxies(spec); err != nil {
		t.Fatalf("ConfigureTrustedProxies(%q): %v", spec, err)
	}
	t.Cleanup(func() {
		trustedProxiesMu.Lock()
		trustedProxies = old
		trustedProxiesMu.Unlock()
	})
}

// withRateLimiter swaps in a fresh limiter for one test and restores the old one afterwards.
func withRateLimiter(t *testing.T, l *rateLimiter) {
	t.Helper()
	old := apiRateLimiter
	apiRateLimiter = l
	t.Cleanup(func() { apiRateLimiter = old })
}

// okHandler records whether it was reached and answers 200.
func okHandler(called *bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		*called = true
		w.WriteHeader(http.StatusOK)
	}
}

// TestAuthMiddleware covers the fail-closed behaviour and the explicit opt-out.
func TestAuthMiddleware(t *testing.T) {
	tests := []struct {
		name       string
		apiKey     string
		disabled   bool
		header     string
		wantStatus int
		wantNext   bool
	}{
		{name: "empty key fails closed", apiKey: "", header: "", wantStatus: http.StatusServiceUnavailable},
		{name: "empty key rejects any supplied key", apiKey: "", header: "guess", wantStatus: http.StatusServiceUnavailable},
		{name: "missing key header", apiKey: "secret", header: "", wantStatus: http.StatusUnauthorized},
		{name: "wrong key", apiKey: "secret", header: "nope", wantStatus: http.StatusUnauthorized},
		{name: "correct key", apiKey: "secret", header: "secret", wantStatus: http.StatusOK, wantNext: true},
		{name: "opt-out without key", apiKey: "", disabled: true, wantStatus: http.StatusOK, wantNext: true},
		{name: "opt-out wins over configured key", apiKey: "secret", disabled: true, wantStatus: http.StatusOK, wantNext: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withAuth(t, tt.apiKey, tt.disabled)

			called := false
			req := httptest.NewRequest(http.MethodGet, "/api/chats", nil)
			if tt.header != "" {
				req.Header.Set("X-API-Key", tt.header)
			}
			rec := httptest.NewRecorder()

			AuthMiddleware(okHandler(&called))(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if called != tt.wantNext {
				t.Errorf("next handler called = %v, want %v", called, tt.wantNext)
			}
		})
	}
}

// TestAuthDisabledFromEnv checks that only "true" and "1" disable authentication.
func TestAuthDisabledFromEnv(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"true", true},
		{"1", true},
		{"false", false},
		{"0", false},
		{"", false},
		{"yes", false},
		{"TRUE", false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.value), func(t *testing.T) {
			t.Setenv("DISABLE_AUTH_CHECK", tt.value)
			if got := AuthDisabledFromEnv(); got != tt.want {
				t.Errorf("AuthDisabledFromEnv() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestParseTrustedProxies covers IPs, CIDRs, whitespace and invalid entries.
func TestParseTrustedProxies(t *testing.T) {
	tests := []struct {
		name      string
		spec      string
		wantLen   int
		wantErr   bool
		contains  []string
		notInList []string
	}{
		{name: "empty", spec: "", wantLen: 0},
		{name: "only separators", spec: " , ,", wantLen: 0},
		{name: "single IPv4", spec: "10.0.0.1", wantLen: 1, contains: []string{"10.0.0.1"}, notInList: []string{"10.0.0.2"}},
		{name: "IPv4 CIDR", spec: "172.18.0.0/16", wantLen: 1, contains: []string{"172.18.5.4"}, notInList: []string{"172.19.0.1"}},
		{name: "IPv6 and spaces", spec: " ::1 , 2001:db8::/32 ", wantLen: 2, contains: []string{"::1", "2001:db8::42"}, notInList: []string{"::2"}},
		{name: "not an IP", spec: "proxy.local", wantErr: true},
		{name: "bad CIDR", spec: "10.0.0.0/33", wantErr: true},
		{name: "one bad entry fails all", spec: "10.0.0.1, nope", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nets, err := ParseTrustedProxies(tt.spec)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error for %q", tt.spec)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(nets) != tt.wantLen {
				t.Errorf("got %d ranges, want %d", len(nets), tt.wantLen)
			}
			inAny := func(s string) bool {
				ip := net.ParseIP(s)
				for _, n := range nets {
					if n.Contains(ip) {
						return true
					}
				}
				return false
			}
			for _, s := range tt.contains {
				if !inAny(s) {
					t.Errorf("%s should be trusted", s)
				}
			}
			for _, s := range tt.notInList {
				if inAny(s) {
					t.Errorf("%s should not be trusted", s)
				}
			}
		})
	}
}

// TestConfigureTrustedProxiesInvalidKeepsPrevious checks that a bad value does not wipe the old list.
func TestConfigureTrustedProxiesInvalidKeepsPrevious(t *testing.T) {
	withTrustedProxies(t, "10.0.0.1")

	if err := ConfigureTrustedProxies("not-an-ip"); err == nil {
		t.Fatal("expected an error")
	}
	if !isTrustedProxy(net.ParseIP("10.0.0.1")) {
		t.Error("previous trusted proxy list was replaced by an invalid value")
	}
}

// TestClientIP covers which address is used for rate limiting and logging.
func TestClientIP(t *testing.T) {
	tests := []struct {
		name       string
		trusted    string
		remoteAddr string
		xff        []string
		want       string
	}{
		{
			name:       "no trusted proxies ignores spoofed header",
			remoteAddr: "203.0.113.7:51000",
			xff:        []string{"1.2.3.4"},
			want:       "203.0.113.7:51000",
		},
		{
			name:       "untrusted peer ignores header",
			trusted:    "10.0.0.0/8",
			remoteAddr: "203.0.113.7:51000",
			xff:        []string{"1.2.3.4"},
			want:       "203.0.113.7:51000",
		},
		{
			name:       "trusted peer with one hop",
			trusted:    "10.0.0.1",
			remoteAddr: "10.0.0.1:40000",
			xff:        []string{"198.51.100.9"},
			want:       "198.51.100.9",
		},
		{
			name:       "trusted peer takes right-most hop, not client-supplied left-most",
			trusted:    "10.0.0.1",
			remoteAddr: "10.0.0.1:40000",
			xff:        []string{"1.2.3.4, 198.51.100.9"},
			want:       "198.51.100.9",
		},
		{
			name:       "skips trusted hops in a proxy chain",
			trusted:    "10.0.0.0/8",
			remoteAddr: "10.0.0.1:40000",
			xff:        []string{"1.2.3.4, 198.51.100.9, 10.0.0.2"},
			want:       "198.51.100.9",
		},
		{
			name:       "all hops trusted uses left-most",
			trusted:    "10.0.0.0/8",
			remoteAddr: "10.0.0.1:40000",
			xff:        []string{"10.0.0.3, 10.0.0.2"},
			want:       "10.0.0.3",
		},
		{
			name:       "multiple header lines are read in order",
			trusted:    "10.0.0.1",
			remoteAddr: "10.0.0.1:40000",
			xff:        []string{"1.2.3.4", "198.51.100.9"},
			want:       "198.51.100.9",
		},
		{
			name:       "invalid hop falls back to peer",
			trusted:    "10.0.0.1",
			remoteAddr: "10.0.0.1:40000",
			xff:        []string{"1.2.3.4, not-an-ip"},
			want:       "10.0.0.1:40000",
		},
		{
			name:       "trusted peer without header uses peer",
			trusted:    "10.0.0.1",
			remoteAddr: "10.0.0.1:40000",
			want:       "10.0.0.1:40000",
		},
		{
			name:       "IPv6 trusted peer",
			trusted:    "::1",
			remoteAddr: "[::1]:40000",
			xff:        []string{"2001:db8::7"},
			want:       "2001:db8::7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withTrustedProxies(t, tt.trusted)

			req := httptest.NewRequest(http.MethodGet, "/api/chats", nil)
			req.RemoteAddr = tt.remoteAddr
			for _, v := range tt.xff {
				req.Header.Add("X-Forwarded-For", v)
			}

			if got := clientIP(req); got != tt.want {
				t.Errorf("clientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRateLimitSpoofedHeaderKeepsRemoteAddrBucket checks that an untrusted peer cannot
// escape the limit, or grow the limiter's maps, by changing X-Forwarded-For per request.
func TestRateLimitSpoofedHeaderKeepsRemoteAddrBucket(t *testing.T) {
	withTrustedProxies(t, "")
	limiter := newRateLimiter(3, time.Minute)
	withRateLimiter(t, limiter)

	handler := RateLimitMiddleware(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	for i := 1; i <= 4; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/chats", nil)
		req.RemoteAddr = "203.0.113.7:51000"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i))
		rec := httptest.NewRecorder()
		handler(rec, req)

		want := http.StatusOK
		if i == 4 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Errorf("request %d: status = %d, want %d", i, rec.Code, want)
		}
	}

	if n := limiter.size(); n != 1 {
		t.Errorf("limiter tracks %d keys, want 1 (the RemoteAddr bucket)", n)
	}
}

// TestRateLimitTrustedProxyUsesForwardedClient checks that clients behind a trusted proxy get their own buckets.
func TestRateLimitTrustedProxyUsesForwardedClient(t *testing.T) {
	withTrustedProxies(t, "10.0.0.1")
	limiter := newRateLimiter(1, time.Minute)
	withRateLimiter(t, limiter)

	handler := RateLimitMiddleware(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	send := func(client string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/chats", nil)
		req.RemoteAddr = "10.0.0.1:40000"
		req.Header.Set("X-Forwarded-For", client)
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Code
	}

	if code := send("198.51.100.1"); code != http.StatusOK {
		t.Errorf("first client: status = %d, want 200", code)
	}
	if code := send("198.51.100.2"); code != http.StatusOK {
		t.Errorf("second client: status = %d, want 200 (separate bucket)", code)
	}
	if code := send("198.51.100.1"); code != http.StatusTooManyRequests {
		t.Errorf("first client again: status = %d, want 429", code)
	}
}

// TestRateLimiterWindow checks the limit and the reset after the window passes.
func TestRateLimiterWindow(t *testing.T) {
	l := newRateLimiter(2, time.Minute)
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	for i, want := range []bool{true, true, false} {
		if got := l.allow("a", t0.Add(time.Duration(i)*time.Second)); got != want {
			t.Errorf("request %d: allow = %v, want %v", i+1, got, want)
		}
	}
	if !l.allow("a", t0.Add(61*time.Second)) {
		t.Error("request after the window should be allowed")
	}
}

// TestRateLimiterSweepsExpiredEntries checks that the limiter's maps are bounded.
func TestRateLimiterSweepsExpiredEntries(t *testing.T) {
	l := newRateLimiter(5, time.Minute)
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 1000; i++ {
		l.allow(fmt.Sprintf("client-%d", i), t0)
	}
	if n := l.size(); n != 1000 {
		t.Fatalf("tracked keys = %d, want 1000", n)
	}

	// A request after the window has passed triggers a sweep of every expired key.
	l.allow("late-client", t0.Add(2*time.Minute))
	if n := l.size(); n != 1 {
		t.Errorf("tracked keys after sweep = %d, want 1", n)
	}
	l.mu.Lock()
	countsLen := len(l.counts)
	l.mu.Unlock()
	if countsLen != 1 {
		t.Errorf("counts map has %d keys after sweep, want 1", countsLen)
	}
}
