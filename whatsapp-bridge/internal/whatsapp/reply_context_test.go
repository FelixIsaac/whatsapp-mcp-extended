package whatsapp

import (
	"testing"
	"time"

	"whatsapp-bridge/internal/database"

	"go.mau.fi/whatsmeow"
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

// A reply must still say what it quotes after it goes through the live and history-sync paths.
func TestReplyContextIsStored(t *testing.T) {
	t.Chdir(t.TempDir())
	messageStore, err := database.NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	c := &Client{Client: whatsmeow.NewClient(&store.Device{Contacts: &store.NoopStore{}}, waLog.Noop), logger: waLog.Noop}
	chat := types.JID{User: "628111", Server: types.DefaultUserServer}
	reply := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("yes, that one"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String("ORIGINAL"),
			QuotedMessage: &waE2E.Message{Conversation: proto.String("Dinner Friday?")},
		},
	}}

	c.HandleMessage(messageStore, nil, &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: chat}, ID: "LIVE", PushName: "Rina", Timestamp: time.Now()},
		Message: reply,
	})
	c.HandleHistorySync(messageStore, &events.HistorySync{Data: &waHistorySync.HistorySync{
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(chat.String()), Messages: []*waHistorySync.HistorySyncMsg{{
			Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{ID: proto.String("HISTORY"), RemoteJID: proto.String(chat.String()), FromMe: proto.Bool(false)},
				MessageTimestamp: proto.Uint64(uint64(time.Now().Unix())),
				Message:          reply,
			},
		}}}},
	}})

	for _, id := range []string{"LIVE", "HISTORY"} {
		var quotedID, quotedText string
		err := messageStore.GetDB().QueryRow("SELECT quoted_message_id, quoted_text_preview FROM messages WHERE id = ?", id).Scan(&quotedID, &quotedText)
		if err != nil || quotedID != "ORIGINAL" || quotedText != "Dinner Friday?" {
			t.Errorf("%s: quoted id %q, text %q, err %v", id, quotedID, quotedText, err)
		}
	}
}
