package api

import (
	"crypto/subtle"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"whatsapp-bridge/internal/security"
)

// API key settings, set once at startup by ConfigureAuth. The zero value
// (no key, auth not disabled) rejects every request: authentication fails closed.
var (
	authMu       sync.RWMutex
	authAPIKey   string
	authDisabled bool
)

// AuthDisabledFromEnv reports whether DISABLE_AUTH_CHECK explicitly turns API
// authentication off ("true" or "1"). It is the only way to run without a key.
func AuthDisabledFromEnv() bool {
	v := os.Getenv("DISABLE_AUTH_CHECK")
	return v == "true" || v == "1"
}

// ConfigureAuth sets the API key that AuthMiddleware checks. It is called once
// at startup. With disabled=true every request is let through; otherwise an
// empty apiKey makes AuthMiddleware reject every request.
func ConfigureAuth(apiKey string, disabled bool) {
	authMu.Lock()
	authAPIKey = apiKey
	authDisabled = disabled
	authMu.Unlock()
}

// rateLimiter counts requests per client key in fixed windows. Entries whose
// window has expired are swept at most once per window, so the maps only hold
// clients seen in roughly the last two windows instead of growing without bound.
type rateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	counts    map[string]int
	windows   map[string]time.Time
	lastSweep time.Time
}

// newRateLimiter returns a limiter that allows limit requests per key per window.
func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		limit:   limit,
		window:  window,
		counts:  make(map[string]int),
		windows: make(map[string]time.Time),
	}
}

// allow records a request for key at time now and reports whether it is within the limit.
func (l *rateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastSweep) > l.window {
		l.sweepLocked(now)
		l.lastSweep = now
	}

	// Start a new window if this key has none or its window expired
	if start, exists := l.windows[key]; !exists || now.Sub(start) > l.window {
		l.windows[key] = now
		l.counts[key] = 0
	}

	l.counts[key]++
	return l.counts[key] <= l.limit
}

// sweepLocked removes every key whose window has expired. l.mu must be held.
func (l *rateLimiter) sweepLocked(now time.Time) {
	for key, start := range l.windows {
		if now.Sub(start) > l.window {
			delete(l.windows, key)
			delete(l.counts, key)
		}
	}
}

// size returns the number of keys currently tracked.
func (l *rateLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.windows)
}

// apiRateLimiter allows 100 requests per minute per client.
var apiRateLimiter = newRateLimiter(100, time.Minute)

// getAllowedOrigins returns the list of allowed CORS origins
func getAllowedOrigins() map[string]bool {
	origins := map[string]bool{
		"http://localhost:8089": true, // Webhook UI (localhost)
		"http://localhost:8090": true, // Pairing UI (localhost)
		"http://127.0.0.1:8089": true, // Webhook UI (IP — browsers use IP when accessed via 127.0.0.1)
		"http://127.0.0.1:8090": true, // Pairing UI (IP)
	}

	// Allow additional origins from env var (comma-separated)
	if extra := os.Getenv("CORS_ORIGINS"); extra != "" {
		for _, origin := range strings.Split(extra, ",") {
			origins[strings.TrimSpace(origin)] = true
		}
	}

	return origins
}

// AuthMiddleware validates API key authentication using constant-time comparison.
// It fails closed: when no API key is configured, every request is rejected with
// 503 unless authentication was explicitly disabled with DISABLE_AUTH_CHECK.
func AuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authMu.RLock()
		expectedKey, disabled := authAPIKey, authDisabled
		authMu.RUnlock()

		if disabled {
			next(w, r)
			return
		}

		ip := clientIP(r)

		if expectedKey == "" {
			security.LogAuthFailure(ip, r.Header.Get("User-Agent"), "API_KEY not configured")
			http.Error(w, "API authentication is not configured", http.StatusServiceUnavailable)
			return
		}

		// Check X-API-Key header using constant-time comparison to prevent timing attacks
		apiKey := r.Header.Get("X-API-Key")
		if subtle.ConstantTimeCompare([]byte(apiKey), []byte(expectedKey)) != 1 {
			security.LogAuthFailure(ip, r.Header.Get("User-Agent"), "Invalid API key")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		security.LogAuthSuccess(ip, auditPath(r))
		next(w, r)
	}
}

// pathID matches what follows a route that ends in a slash when it is an id, as in
// /api/webhooks/3/test or /api/group/120363000000009876@g.us.
var pathID = regexp.MustCompile(`^[0-9][0-9:._-]*(@[a-z.]+)?(/[a-z]+)?$`)

// auditPath returns the request path for the audit log. Callers sometimes put a group's
// name where its id belongs, so anything after the route that is not an id is left out.
func auditPath(r *http.Request) string {
	rest := strings.TrimPrefix(r.URL.Path, r.Pattern)
	if !strings.HasSuffix(r.Pattern, "/") || rest == "" || pathID.MatchString(rest) {
		return r.URL.Path
	}
	return r.Pattern + "…"
}

// RateLimitMiddleware limits requests per client (see clientIP for how the
// client is identified; X-Forwarded-For only counts from trusted proxies).
func RateLimitMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)

		if !apiRateLimiter.allow(ip, time.Now()) {
			security.LogRateLimitExceeded(ip)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		next(w, r)
	}
}

// CorsMiddleware adds CORS headers with restricted origins
func CorsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	allowedOrigins := getAllowedOrigins()

	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		// Check if origin is allowed
		if allowedOrigins[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		// If origin not allowed, don't set Access-Control-Allow-Origin (browser blocks)

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")
		w.Header().Set("Access-Control-Max-Age", "86400")

		// Handle preflight requests
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		next(w, r)
	}
}

// SecurityHeadersMiddleware adds security headers to all responses
func SecurityHeadersMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Prevent MIME type sniffing
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// Prevent clickjacking
		w.Header().Set("X-Frame-Options", "DENY")
		// XSS protection (legacy but still useful)
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		// Referrer policy
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// Content Security Policy for API
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		// Permissions policy
		w.Header().Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")

		next(w, r)
	}
}

// SecureMiddleware chains security headers, auth, rate limiting, and CORS middleware
func SecureMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return SecurityHeadersMiddleware(CorsMiddleware(RateLimitMiddleware(AuthMiddleware(next))))
}
