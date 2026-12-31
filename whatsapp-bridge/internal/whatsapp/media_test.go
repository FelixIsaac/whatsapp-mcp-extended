package whatsapp

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestExtractTextContent(t *testing.T) {
	tests := []struct {
		name         string
		msg          *waE2E.Message
		wantText     string
		wantContains string
	}{
		{
			name:     "nil message",
			msg:      nil,
			wantText: "",
		},
		{
			name:     "empty message",
			msg:      &waE2E.Message{},
			wantText: "",
		},
		{
			name:     "plain text",
			msg:      &waE2E.Message{Conversation: proto.String("hello world")},
			wantText: "hello world",
		},
		{
			name: "extended text",
			msg: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String("rich text with link"),
			}},
			wantText: "rich text with link",
		},
		{
			name: "image with caption",
			msg: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
				Caption: proto.String("photo caption"),
			}},
			wantText: "photo caption",
		},
		{
			name:     "image without caption",
			msg:      &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}},
			wantText: "",
		},
		{
			name: "video with caption",
			msg: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
				Caption: proto.String("video caption"),
			}},
			wantText: "video caption",
		},
		{
			name: "document with caption",
			msg: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
				Caption: proto.String("doc caption"),
			}},
			wantText: "doc caption",
		},
		{
			name: "document with title only",
			msg: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
				Title: proto.String("report.pdf"),
			}},
			wantText: "report.pdf",
		},
		{
			name:     "sticker",
			msg:      &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}},
			wantText: "[Sticker]",
		},
		{
			name: "location with name",
			msg: &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
				Name:             proto.String("Raffles Place"),
				DegreesLatitude:  proto.Float64(1.2840),
				DegreesLongitude: proto.Float64(103.8510),
			}},
			wantText: "[Location: Raffles Place]",
		},
		{
			name: "location without name",
			msg: &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
				DegreesLatitude:  proto.Float64(1.2840),
				DegreesLongitude: proto.Float64(103.8510),
			}},
			wantContains: "[Location:",
		},
		{
			name: "contact card",
			msg: &waE2E.Message{ContactMessage: &waE2E.ContactMessage{
				DisplayName: proto.String("John Doe"),
			}},
			wantText: "[Contact: John Doe]",
		},
		{
			name: "poll",
			msg: &waE2E.Message{PollCreationMessage: &waE2E.PollCreationMessage{
				Name: proto.String("Favourite food?"),
			}},
			wantText: "[Poll: Favourite food?]",
		},
		{
			name: "reaction",
			msg: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
				Text: proto.String("👍"),
			}},
			wantText: "[Reaction: 👍]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractTextContent(tt.msg)
			if tt.wantText != "" {
				if got != tt.wantText {
					t.Errorf("ExtractTextContent() = %q, want %q", got, tt.wantText)
				}
			} else if tt.wantContains != "" {
				if !strings.Contains(got, tt.wantContains) {
					t.Errorf("ExtractTextContent() = %q, want to contain %q", got, tt.wantContains)
				}
			}
		})
	}
}

func TestExtractReplyContext(t *testing.T) {
	quotedLink := &waE2E.Message{Conversation: proto.String("https://www.instagram.com/reel/abc/")}
	reply := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("analyze this post"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String("QUOTED1"),
			Participant:   proto.String("123@s.whatsapp.net"),
			QuotedMessage: quotedLink,
		},
	}}
	rc := ExtractReplyContext(reply)
	if rc.QuotedID != "QUOTED1" || rc.QuotedSender != "123@s.whatsapp.net" || rc.QuotedText != "https://www.instagram.com/reel/abc/" || rc.IsForwarded {
		t.Fatalf("reply context = %+v", rc)
	}

	fwdImage := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Mimetype:    proto.String("image/jpeg"),
		ContextInfo: &waE2E.ContextInfo{IsForwarded: proto.Bool(true)},
	}}
	if rc := ExtractReplyContext(fwdImage); !rc.IsForwarded || rc.QuotedID != "" {
		t.Fatalf("forwarded image context = %+v", rc)
	}

	quotedPhoto := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("what is this"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String("Q2"),
			QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg"), URL: proto.String("https://mmg.whatsapp.net/x")}},
		},
	}}
	if rc := ExtractReplyContext(quotedPhoto); rc.QuotedText != "[image]" {
		t.Fatalf("quoted photo text = %q, want [image]", rc.QuotedText)
	}

	if rc := ExtractReplyContext(&waE2E.Message{Conversation: proto.String("plain")}); rc != (ReplyContext{}) {
		t.Fatalf("plain message context = %+v", rc)
	}
}
