package webhook

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"time"

	"whatsapp-bridge/internal/database"
	"whatsapp-bridge/internal/types"
	"whatsapp-bridge/internal/whatsapp"

	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Manager handles webhook processing and delivery
type Manager struct {
	messageStore    *database.MessageStore
	logger          waLog.Logger
	configs         []*types.WebhookConfig
	mutex           sync.RWMutex
	delivery        *DeliveryService
	downloadBaseURL string
}

// NewManager creates a new webhook manager
func NewManager(messageStore *database.MessageStore, logger waLog.Logger) *Manager {
	port := os.Getenv("API_PORT")
	if port == "" {
		port = "8080"
	}

	return &Manager{
		messageStore:    messageStore,
		logger:          logger,
		configs:         make([]*types.WebhookConfig, 0),
		delivery:        NewDeliveryService(messageStore, logger),
		downloadBaseURL: fmt.Sprintf("http://localhost:%s/api/download", port),
	}
}

// LoadWebhookConfigs loads webhook configurations from database
func (wm *Manager) LoadWebhookConfigs() error {
	wm.mutex.Lock()
	defer wm.mutex.Unlock()

	configs, err := wm.messageStore.GetAllWebhookConfigs()
	if err != nil {
		return fmt.Errorf("failed to load webhook configs: %v", err)
	}

	wm.configs = configs
	wm.logger.Infof("Loaded %d webhook configurations", len(configs))

	// Debug logging. Names and trigger values stay out of the log: a value is a phone
	// number, a chat id or words to look for. GET /api/webhooks shows them.
	for i, config := range configs {
		wm.logger.Infof("Webhook %d: ID=%d, Triggers=%d", i, config.ID, len(config.Triggers))
		for j, trigger := range config.Triggers {
			wm.logger.Infof("  Trigger %d: ID=%d, type=%s, match=%s, enabled=%t",
				j, trigger.ID, trigger.TriggerType, trigger.MatchType, trigger.Enabled)
		}
	}

	return nil
}

// GetWebhookConfigs returns a copy of current webhook configurations
func (wm *Manager) GetWebhookConfigs() []*types.WebhookConfig {
	wm.mutex.RLock()
	defer wm.mutex.RUnlock()

	// Return a copy to avoid race conditions
	configs := make([]*types.WebhookConfig, len(wm.configs))
	copy(configs, wm.configs)
	return configs
}

// MatchesTriggers checks if a message matches any webhook triggers
func (wm *Manager) MatchesTriggers(msg *events.Message, chatName string) []*types.WebhookConfig {
	wm.mutex.RLock()
	defer wm.mutex.RUnlock()

	var matchedConfigs []*types.WebhookConfig

	// Extract message content
	content := whatsapp.ExtractTextContent(msg.Message)
	mediaType, _, _, _, _, _, _, _ := whatsapp.ExtractMediaInfo(msg.Message)

	for _, config := range wm.configs {
		if !config.Enabled {
			continue
		}

		matched := false
		for _, trigger := range config.Triggers {
			if !trigger.Enabled {
				continue
			}

			if wm.matchesTrigger(trigger, msg, content, mediaType, chatName) {
				matched = true
				break
			}
		}

		if matched {
			matchedConfigs = append(matchedConfigs, config)
		}
	}

	return matchedConfigs
}

// matchesTrigger checks if a single trigger matches the message
func (wm *Manager) matchesTrigger(trigger types.WebhookTrigger, msg *events.Message, content, mediaType, chatName string) bool {
	switch trigger.TriggerType {
	case "all":
		return true

	case "chat_jid":
		return wm.matchesString(msg.Info.Chat.String(), trigger)

	case "sender":
		senderJID := msg.Info.Sender.String()
		senderUser := msg.Info.Sender.User
		return wm.matchesString(senderJID, trigger) || wm.matchesString(senderUser, trigger)

	case "keyword":
		return wm.matchesString(content, trigger)

	case "media_type":
		return wm.matchesString(mediaType, trigger)

	default:
		wm.logger.Warnf("Unknown trigger type: %s", trigger.TriggerType)
		return false
	}
}

// matchesString compares text with the trigger's value, based on its match type
func (wm *Manager) matchesString(text string, trigger types.WebhookTrigger) bool {
	pattern := trigger.TriggerValue
	switch trigger.MatchType {
	case "exact":
		return text == pattern

	case "contains":
		return strings.Contains(strings.ToLower(text), strings.ToLower(pattern))

	case "regex":
		matched, err := regexp.MatchString(pattern, text)
		if err != nil {
			// The error quotes the pattern, so log only what is wrong with it
			reason := "cannot be compiled"
			var syntaxErr *syntax.Error
			if errors.As(err, &syntaxErr) {
				reason = syntaxErr.Code.String()
			}
			wm.logger.Warnf("Invalid regex pattern in trigger %d of webhook %d: %s", trigger.ID, trigger.WebhookConfigID, reason)
			return false
		}
		return matched

	default:
		wm.logger.Warnf("Unknown match type: %s", trigger.MatchType)
		return false
	}
}

// DeliverConnectionEvent broadcasts a connection state change to all enabled webhooks.
// Unlike message webhooks, these are not trigger-filtered — any webhook that is enabled
// receives connection events so operators can monitor bridge health out-of-band.
func (wm *Manager) DeliverConnectionEvent(payload *types.ConnectionEventPayload) {
	wm.mutex.RLock()
	configs := make([]*types.WebhookConfig, len(wm.configs))
	copy(configs, wm.configs)
	wm.mutex.RUnlock()

	if len(configs) == 0 {
		return
	}

	// Build a synthetic WebhookPayload wrapping the connection event.
	systemTrigger := types.WebhookTrigger{TriggerType: "system", TriggerValue: payload.EventType, MatchType: "exact", Enabled: true}
	for _, config := range configs {
		if !config.Enabled {
			continue
		}
		wp := &types.WebhookPayload{
			EventType: payload.EventType,
			Timestamp: payload.Timestamp,
			WebhookConfig: types.WebhookConfigInfo{
				ID:   config.ID,
				Name: config.Name,
			},
			Trigger: types.WebhookTriggerInfo{
				Type:      "system",
				Value:     payload.EventType,
				MatchType: "exact",
			},
			Metadata: types.WebhookMetadata{DeliveryAttempt: 1},
		}
		// Embed connection details in the message field so existing payload schema is preserved.
		wp.Message = types.WebhookMessageInfo{
			Content: payload.EventType,
			Sender:  payload.JID,
		}
		localConfig := config
		localTrigger := systemTrigger
		go wm.delivery.DeliverWebhook(localConfig, wp, "system-"+payload.EventType, "", &localTrigger)
	}
}

// ProcessMessage processes a message and sends webhooks if triggers match
func (wm *Manager) ProcessMessage(client interface{}, msg *events.Message, chatName string) {
	startTime := time.Now()

	// Find matching webhook configurations
	matchedConfigs := wm.MatchesTriggers(msg, chatName)
	if len(matchedConfigs) == 0 {
		return
	}

	wm.logger.Infof("Found %d matching webhook configs for message %s", len(matchedConfigs), msg.Info.ID)

	// Extract message content and media info
	content := whatsapp.ExtractTextContent(msg.Message)
	mediaType, filename, _, _, _, _, _, _ := whatsapp.ExtractMediaInfo(msg.Message)
	quotedMsgID, quotedSender := whatsapp.ExtractQuotedContext(msg.Message)

	// Determine sender name
	senderName := msg.Info.Sender.User
	// Note: We'll need to handle contact lookup when integrating with the client

	// Build base payload
	basePayload := types.WebhookPayload{
		EventType: "message_received",
		Timestamp: msg.Info.Timestamp.Format(time.RFC3339),
		Message: types.WebhookMessageInfo{
			ID:              msg.Info.ID,
			ChatJID:         msg.Info.Chat.String(),
			ChatName:        chatName,
			Sender:          msg.Info.Sender.String(),
			SenderName:      senderName,
			Content:         content,
			Timestamp:       msg.Info.Timestamp.Format(time.RFC3339),
			PushName:        msg.Info.PushName,
			IsFromMe:        msg.Info.IsFromMe,
			MediaType:       mediaType,
			Filename:        filename,
			QuotedMessageID: quotedMsgID,
			QuotedSender:    quotedSender,
		},
		Metadata: types.WebhookMetadata{
			ProcessingTimeMs: time.Since(startTime).Milliseconds(),
		},
	}

	// Add media download URL if it's a media message
	if mediaType != "" {
		basePayload.Message.MediaDownloadURL = wm.downloadBaseURL
	}

	// Add group info if it's a group chat
	if msg.Info.Chat.Server == "g.us" {
		basePayload.Metadata.GroupInfo = &types.GroupInfo{
			IsGroup:   true,
			GroupName: chatName,
			// ParticipantCount would require additional API call
		}
	}

	// Send webhooks for each matched configuration
	for _, config := range matchedConfigs {
		// Find the specific trigger that matched
		var matchedTrigger *types.WebhookTrigger
		content := whatsapp.ExtractTextContent(msg.Message)
		mediaType, _, _, _, _, _, _, _ := whatsapp.ExtractMediaInfo(msg.Message)

		for _, trigger := range config.Triggers {
			if trigger.Enabled && wm.matchesTrigger(trigger, msg, content, mediaType, chatName) {
				matchedTrigger = &trigger
				break
			}
		}

		if matchedTrigger == nil {
			continue
		}

		// Customize payload for this webhook
		payload := basePayload
		payload.WebhookConfig = types.WebhookConfigInfo{
			ID:   config.ID,
			Name: config.Name,
		}
		payload.Trigger = types.WebhookTriggerInfo{
			Type:      matchedTrigger.TriggerType,
			Value:     matchedTrigger.TriggerValue,
			MatchType: matchedTrigger.MatchType,
		}
		payload.Metadata.DeliveryAttempt = 1

		// Send webhook asynchronously
		go wm.delivery.DeliverWebhook(config, &payload, msg.Info.ID, msg.Info.Chat.String(), matchedTrigger)
	}
}
