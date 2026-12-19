package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"whatsapp-bridge/internal/types"

	waLog "go.mau.fi/whatsmeow/util/log"
)

const testSecret = "test-secret-123"

func hmacHex(secret string, data []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

type capturedRequest struct {
	headers http.Header
	body    []byte
}

func newTestDeliveryService(t *testing.T, scheme string) (*DeliveryService, chan capturedRequest, *httptest.Server) {
	t.Helper()
	got := make(chan capturedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- capturedRequest{headers: r.Header.Clone(), body: body}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	ds := NewDeliveryService(nil, waLog.Stdout("webhook-test", "ERROR", false))
	ds.signatureScheme = scheme
	return ds, got, srv
}

func TestSignatureSchemeFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want string
	}{
		{"unset defaults to both", "", SignatureSchemeBoth},
		{"v1", "v1", SignatureSchemeV1},
		{"v2", "v2", SignatureSchemeV2},
		{"both", "both", SignatureSchemeBoth},
		{"case and spaces", " V2 ", SignatureSchemeV2},
		{"unknown falls back to both", "bogus", SignatureSchemeBoth},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WEBHOOK_SIGNATURE_SCHEME", tt.env)
			if got := signatureSchemeFromEnv(); got != tt.want {
				t.Fatalf("signatureSchemeFromEnv() with env %q = %q, want %q", tt.env, got, tt.want)
			}
		})
	}
}

func TestSendHTTPRequestSignatures(t *testing.T) {
	payload := []byte(`{"event_type":"message_received","message":{"content":"hello"}}`)

	tests := []struct {
		name        string
		scheme      string
		secret      string
		wantV1      bool
		wantV2      bool
	}{
		{"both (default)", SignatureSchemeBoth, testSecret, true, true},
		{"v1 only (legacy opt-out)", SignatureSchemeV1, testSecret, true, false},
		{"v2 only", SignatureSchemeV2, testSecret, false, true},
		{"no secret, no signature headers", SignatureSchemeBoth, "", false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds, got, srv := newTestDeliveryService(t, tt.scheme)
			cfg := &types.WebhookConfig{WebhookURL: srv.URL, SecretToken: tt.secret}

			ok, status, _ := ds.sendHTTPRequest(cfg, payload)
			if !ok || status != http.StatusOK {
				t.Fatalf("sendHTTPRequest() = ok %v status %d, want true/200", ok, status)
			}

			req := <-got
			if string(req.body) != string(payload) {
				t.Fatalf("body = %q, want %q", req.body, payload)
			}

			v1 := req.headers.Get("X-Webhook-Signature")
			ts := req.headers.Get("X-Webhook-Timestamp")
			v2 := req.headers.Get("X-Webhook-Signature-V2")

			if tt.wantV1 {
				want := "sha256=" + hmacHex(tt.secret, payload)
				if v1 != want {
					t.Errorf("X-Webhook-Signature = %q, want %q", v1, want)
				}
			} else if v1 != "" {
				t.Errorf("X-Webhook-Signature unexpectedly present: %q", v1)
			}

			if tt.wantV2 {
				if ts == "" {
					t.Fatal("X-Webhook-Timestamp missing")
				}
				epoch, err := strconv.ParseInt(ts, 10, 64)
				if err != nil {
					t.Fatalf("X-Webhook-Timestamp %q is not unix seconds: %v", ts, err)
				}
				if skew := time.Since(time.Unix(epoch, 0)); skew < -5*time.Second || skew > 5*time.Second {
					t.Errorf("X-Webhook-Timestamp skew %v exceeds 5s", skew)
				}
				want := hmacHex(tt.secret, []byte(ts+"."+string(payload)))
				if v2 != want {
					t.Errorf("X-Webhook-Signature-V2 = %q, want %q", v2, want)
				}
			} else {
				if ts != "" {
					t.Errorf("X-Webhook-Timestamp unexpectedly present: %q", ts)
				}
				if v2 != "" {
					t.Errorf("X-Webhook-Signature-V2 unexpectedly present: %q", v2)
				}
			}
		})
	}
}
