package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"whatsapp-bridge/internal/config"
	"whatsapp-bridge/internal/database"
	"whatsapp-bridge/internal/logsafe"
	localTypes "whatsapp-bridge/internal/types"
	"whatsapp-bridge/internal/webhook"
	"whatsapp-bridge/internal/whatsapp"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// logRecorder is a waLog.Logger that keeps every line of every level.
type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *logRecorder) add(level, msg string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, level+" "+fmt.Sprintf(msg, args...))
}

func (r *logRecorder) Errorf(msg string, args ...any) { r.add("ERROR", msg, args...) }
func (r *logRecorder) Warnf(msg string, args ...any)  { r.add("WARN", msg, args...) }
func (r *logRecorder) Infof(msg string, args ...any)  { r.add("INFO", msg, args...) }
func (r *logRecorder) Debugf(msg string, args ...any) { r.add("DEBUG", msg, args...) }
func (r *logRecorder) Sub(string) waLog.Logger        { return r }

func (r *logRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

// fakeContacts answers every lookup with the same contact.
type fakeContacts struct {
	store.ContactStore
	info types.ContactInfo
}

func (f fakeContacts) GetContact(context.Context, types.JID) (types.ContactInfo, error) {
	return f.info, nil
}

// People paste the bridge log into public issues (docs/TROUBLESHOOTING.md asks for it), so
// nothing that identifies a chat or shows what was said may reach it. This runs marked
// messages through the history sync, the live path and a webhook, as main does.
func TestLogHoldsNoPrivateData(t *testing.T) {
	const (
		phone   = "6500001234"
		member  = "6500005678"
		groupID = "120363000000009876"
	)
	secrets := map[string]string{
		"message text":    "MARKTEXT",
		"caption":         "MARKCAPTION",
		"file name":       "MARKFILE",
		"contact name":    "MARKCONTACT",
		"push name":       "MARKPUSH",
		"group name":      "MARKGROUP",
		"webhook name":    "MARKHOOK",
		"webhook URL":     "MARKTOKEN",
		"chat phone":      phone,
		"member phone":    member,
		"group id":        groupID,
		"bad chat id":     "6500004321",
		"broken trigger":  "MARKREGEX",
		"unknown trigger": "MARKVALUE",
	}

	t.Chdir(t.TempDir())
	messageStore, err := database.NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer messageStore.Close()

	log := &logRecorder{}
	client, err := whatsapp.NewClientWithConfig(log, config.NewConfig())
	if err != nil {
		t.Fatal(err)
	}
	client.Store.Contacts = fakeContacts{info: types.ContactInfo{Found: true, FullName: "MARKCONTACT"}}

	hook := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer hook.Close()
	hookConfig := &localTypes.WebhookConfig{
		Name: "MARKHOOK", WebhookURL: hook.URL + "/MARKTOKEN?key=MARKTOKEN", Enabled: true,
		Triggers: []localTypes.WebhookTrigger{
			{TriggerType: "keyword", TriggerValue: "MARKREGEX(", MatchType: "regex", Enabled: true},
			{TriggerType: "MARKLESS", TriggerValue: "MARKVALUE", MatchType: "exact", Enabled: true},
			{TriggerType: "chat_jid", TriggerValue: phone, MatchType: "contains", Enabled: true},
			{TriggerType: "keyword", TriggerValue: "MARKCAPTION", MatchType: "contains", Enabled: true},
		},
	}
	if err := messageStore.StoreWebhookConfig(hookConfig); err != nil {
		t.Fatal(err)
	}
	webhooks := webhook.NewManager(messageStore, log)
	if err := webhooks.LoadWebhookConfigs(); err != nil {
		t.Fatal(err)
	}

	text := &waE2E.Message{Conversation: proto.String("MARKTEXT hello")}
	document := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		FileName: proto.String("MARKFILE.pdf"), Caption: proto.String("MARKCAPTION"),
	}}
	groupJID := groupID + "@g.us"
	now := time.Now()

	// History sync: a contact, a group with a name, and an id that cannot be parsed
	history := func(id, participant string, msg *waE2E.Message, ts time.Time) *waHistorySync.HistorySyncMsg {
		info := &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: proto.String(id)}, Message: msg}
		if participant != "" {
			info.Key.Participant = proto.String(participant)
		}
		if !ts.IsZero() {
			info.MessageTimestamp = proto.Uint64(uint64(ts.Unix()))
		}
		return &waHistorySync.HistorySyncMsg{Message: info}
	}
	client.HandleHistorySync(messageStore, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{
			{ID: proto.String(phone + "@s.whatsapp.net"), Messages: []*waHistorySync.HistorySyncMsg{
				history("H1", "", text, now),
				history("H2", "", &waE2E.Message{}, now),
				history("H3", "", text, time.Time{}),
			}},
			{ID: proto.String(groupJID), Name: proto.String("MARKGROUP"), Messages: []*waHistorySync.HistorySyncMsg{
				history("H4", member+"@s.whatsapp.net", document, now),
				history("H5", member+"@s.whatsapp.net", text, now),
			}},
			{ID: proto.String("6500004321.1.2@s.whatsapp.net")},
		},
	}})

	// Live messages: no download URL, so nothing is fetched
	live := func(id, chat string, msg *waE2E.Message) {
		chatJID, err := types.ParseJID(chat)
		if err != nil {
			t.Fatal(err)
		}
		client.HandleMessage(messageStore, webhooks, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: chatJID, Sender: types.NewJID(member, types.DefaultUserServer)},
				ID:            id, PushName: "MARKPUSH", Timestamp: now,
			},
			Message: msg,
		})
	}
	live("L1", phone+"@s.whatsapp.net", text)
	live("L2", groupJID, document)
	live("L3", "120363000000001111@g.us", text) // no stored name, so the group is looked up

	// A group gets a new name
	renamed, err := types.ParseJID(groupJID)
	if err != nil {
		t.Fatal(err)
	}
	renameChat(messageStore, logsafe.Wrap(log), &events.GroupInfo{JID: renamed, Name: &types.GroupName{Name: "MARKGROUP 2"}})

	// L1 and L2 match the webhook. Its log row is written after the log line.
	deadline := time.Now().Add(10 * time.Second)
	for {
		rows, err := messageStore.GetWebhookLogs(hookConfig.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("webhook deliveries stored = %d, want 2", len(rows))
		}
		time.Sleep(10 * time.Millisecond)
	}

	got := log.text()
	for label, secret := range secrets {
		for _, line := range strings.Split(got, "\n") {
			if strings.Contains(line, secret) {
				t.Errorf("%s in log: %s", label, line)
			}
		}
	}
	if strings.Contains(got, "120363000000001111") {
		t.Error("id of a group without a stored name in log")
	}

	// The messages themselves must still be stored
	if n, err := messageStore.GetMessageCount(); err != nil || n != 6 {
		t.Errorf("stored messages = %d (%v), want 6", n, err)
	}

	// What the log is for: which chat (short id), what kind, how many, and what was skipped
	for _, want := range []string{
		"Received history sync event with 3 conversations",
		"History sync: chat …1234@s.whatsapp.net: 3 messages, stored map[text:1], 1 without text or media, 1 without a time, 0 failed",
		"History sync: chat …9876@g.us: 2 messages, stored map[document:1 text:1], 0 without text or media, 0 without a time, 0 failed",
		"History sync complete. Stored 3 messages.",
		"Failed to parse JID …4321",
		"Renamed chat …9876@g.us",
		"Webhook 1 delivered successfully to " + strings.TrimPrefix(hook.URL, "http://"),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log misses %q", want)
		}
	}
	if t.Failed() {
		t.Logf("full log:\n%s", got)
	}
}
