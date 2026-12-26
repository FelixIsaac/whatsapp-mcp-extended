package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"whatsapp-bridge/internal/database"
	"whatsapp-bridge/internal/logsafe"
	"whatsapp-bridge/internal/types"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// Webhook signature schemes. V1 is the legacy body-only HMAC in X-Webhook-Signature;
// V2 adds X-Webhook-Timestamp and X-Webhook-Signature-V2 = hex HMAC-SHA256(secret, "<timestamp>.<body>").
const (
	SignatureSchemeV1   = "v1"
	SignatureSchemeV2   = "v2"
	SignatureSchemeBoth = "both"
)

// signatureSchemeFromEnv reads WEBHOOK_SIGNATURE_SCHEME. "both" (default) emits V1 and V2,
// "v1" emits only the legacy header, "v2" emits only the timestamped headers.
// Unknown or empty values fall back to "both".
func signatureSchemeFromEnv() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WEBHOOK_SIGNATURE_SCHEME"))) {
	case SignatureSchemeV1:
		return SignatureSchemeV1
	case SignatureSchemeV2:
		return SignatureSchemeV2
	default:
		return SignatureSchemeBoth
	}
}

// DeliveryService handles webhook delivery with retry logic
type DeliveryService struct {
	messageStore    *database.MessageStore
	logger          waLog.Logger
	httpClient      *http.Client
	signatureScheme string
}

// NewDeliveryService creates a new delivery service
func NewDeliveryService(messageStore *database.MessageStore, logger waLog.Logger) *DeliveryService {
	return &DeliveryService{
		messageStore: messageStore,
		logger:       logger,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		signatureScheme: signatureSchemeFromEnv(),
	}
}

// DeliverWebhook delivers a webhook with retry logic
func (ds *DeliveryService) DeliverWebhook(config *types.WebhookConfig, payload *types.WebhookPayload, messageID, chatJID string, trigger *types.WebhookTrigger) {
	maxRetries := 5
	backoffIntervals := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

	if _, err := json.Marshal(payload); err != nil {
		ds.logger.Errorf("Failed to marshal webhook payload: %v", err)
		return
	}

	for attempt := 1; attempt <= maxRetries; attempt++ {
		payload.Metadata.DeliveryAttempt = attempt

		// Update payload with current attempt
		payloadBytes, _ := json.Marshal(payload)

		success, statusCode, responseBody := ds.sendHTTPRequest(config, payloadBytes)

		// Log the delivery attempt
		log := &types.WebhookLog{
			WebhookConfigID: config.ID,
			MessageID:       messageID,
			ChatJID:         chatJID,
			TriggerType:     trigger.TriggerType,
			TriggerValue:    trigger.TriggerValue,
			Payload:         string(payloadBytes),
			ResponseStatus:  statusCode,
			ResponseBody:    responseBody,
			AttemptCount:    attempt,
		}

		if success {
			now := time.Now()
			log.DeliveredAt = &now
			ds.logger.Infof("Webhook %d delivered successfully to %s (attempt %d)", config.ID, logsafe.Host(config.WebhookURL), attempt)
		} else {
			ds.logger.Warnf("Webhook %d delivery failed to %s (attempt %d): status %d", config.ID, logsafe.Host(config.WebhookURL), attempt, statusCode)
		}

		// Store log
		if err := ds.messageStore.StoreWebhookLog(log); err != nil {
			ds.logger.Errorf("Failed to store webhook log: %v", err)
		}

		if success {
			return // Success, no need to retry
		}

		// Wait before retry (except for last attempt)
		if attempt < maxRetries {
			time.Sleep(backoffIntervals[attempt-1])
		}
	}

	ds.logger.Errorf("Webhook %d delivery failed permanently to %s after %d attempts", config.ID, logsafe.Host(config.WebhookURL), maxRetries)
}

// sendHTTPRequest sends the actual HTTP request
func (ds *DeliveryService) sendHTTPRequest(config *types.WebhookConfig, payload []byte) (success bool, statusCode int, responseBody string) {
	req, err := http.NewRequest("POST", config.WebhookURL, bytes.NewBuffer(payload))
	if err != nil {
		ds.logger.Errorf("Failed to create HTTP request: %v", logsafe.Cause(err))
		return false, 0, err.Error()
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "WhatsApp-Bridge-Webhook/1.0")

	// Add HMAC signature(s) if a secret token is provided.
	if config.SecretToken != "" {
		scheme := ds.signatureScheme
		if scheme == "" {
			scheme = SignatureSchemeBoth
		}
		if scheme != SignatureSchemeV2 {
			// Legacy body-only signature (V1), kept for backward compatibility.
			signature := ds.generateHMACSignature(payload, config.SecretToken)
			req.Header.Set("X-Webhook-Signature", signature)
		}
		if scheme != SignatureSchemeV1 {
			// Replay-resistant signature (V2): HMAC-SHA256("<timestamp>.<body>").
			timestamp := strconv.FormatInt(time.Now().Unix(), 10)
			macV2 := hmac.New(sha256.New, []byte(config.SecretToken))
			macV2.Write([]byte(timestamp))
			macV2.Write([]byte("."))
			macV2.Write(payload)
			req.Header.Set("X-Webhook-Timestamp", timestamp)
			req.Header.Set("X-Webhook-Signature-V2", hex.EncodeToString(macV2.Sum(nil)))
		}
	}

	// Send request
	resp, err := ds.httpClient.Do(req)
	if err != nil {
		ds.logger.Errorf("HTTP request failed: %v", logsafe.Cause(err))
		return false, 0, err.Error()
	}
	defer resp.Body.Close()

	// Read response body
	responseBytes := make([]byte, 1024) // Limit response size
	n, _ := resp.Body.Read(responseBytes)
	responseBody = string(responseBytes[:n])

	// Consider 2xx status codes as successful
	success = resp.StatusCode >= 200 && resp.StatusCode < 300

	return success, resp.StatusCode, responseBody
}

// generateHMACSignature generates HMAC-SHA256 signature for webhook authentication
func (ds *DeliveryService) generateHMACSignature(payload []byte, secret string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(payload)
	signature := hex.EncodeToString(h.Sum(nil))
	return "sha256=" + signature
}
