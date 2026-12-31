package database

import (
	"database/sql"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func newTestMessageStore(t *testing.T) *MessageStore {
	t.Helper()

	db, err := sql.Open("sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_foreign_keys=on")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := createTables(db); err != nil {
		t.Fatalf("create tables: %v", err)
	}
	if err := runMigrations(db); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	return &MessageStore{db: db}
}

func TestStoreChatKeepsNewestTimestamp(t *testing.T) {
	store := newTestMessageStore(t)
	older := time.Date(2026, 5, 15, 10, 0, 0, 0, time.UTC)
	newer := older.Add(2 * time.Hour)

	if err := store.StoreChat("123@s.whatsapp.net", "Alice", newer); err != nil {
		t.Fatalf("store newer chat: %v", err)
	}
	if err := store.StoreChat("123@s.whatsapp.net", "Alice Old", older); err != nil {
		t.Fatalf("store older chat: %v", err)
	}

	var name string
	var got time.Time
	if err := store.db.QueryRow("SELECT name, last_message_time FROM chats WHERE jid = ?", "123@s.whatsapp.net").Scan(&name, &got); err != nil {
		t.Fatalf("read chat: %v", err)
	}
	if !got.Equal(newer) {
		t.Fatalf("last_message_time = %v, want %v", got, newer)
	}
	if name != "Alice Old" {
		t.Fatalf("name = %q, want latest non-empty name", name)
	}
}

func TestStoreChatEmptyNameDoesNotEraseExistingName(t *testing.T) {
	store := newTestMessageStore(t)
	now := time.Date(2026, 5, 15, 10, 0, 0, 0, time.UTC)

	if err := store.StoreChat("123@s.whatsapp.net", "Alice", now); err != nil {
		t.Fatalf("store named chat: %v", err)
	}
	if err := store.StoreChat("123@s.whatsapp.net", "", now.Add(time.Hour)); err != nil {
		t.Fatalf("store empty-name chat: %v", err)
	}

	var name string
	if err := store.db.QueryRow("SELECT name FROM chats WHERE jid = ?", "123@s.whatsapp.net").Scan(&name); err != nil {
		t.Fatalf("read chat: %v", err)
	}
	if name != "Alice" {
		t.Fatalf("name = %q, want existing name", name)
	}
}

func TestRenameChatReplacesTheStoredGroupName(t *testing.T) {
	store := newTestMessageStore(t)
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)

	if err := store.StoreChat("120363000000000001@g.us", "Old Group Name", now); err != nil {
		t.Fatalf("store chat: %v", err)
	}
	if err := store.RenameChat("120363000000000001@g.us", "New Group Name"); err != nil {
		t.Fatalf("rename chat: %v", err)
	}

	var name string
	var got time.Time
	if err := store.db.QueryRow("SELECT name, last_message_time FROM chats WHERE jid = ?", "120363000000000001@g.us").Scan(&name, &got); err != nil {
		t.Fatalf("read chat: %v", err)
	}
	if name != "New Group Name" {
		t.Fatalf("name = %q, want the new group name", name)
	}
	if !got.Equal(now) {
		t.Fatalf("last_message_time = %v, want it unchanged at %v", got, now)
	}
}

func TestRenameChatOfAnUnknownGroupCreatesNoChat(t *testing.T) {
	store := newTestMessageStore(t)

	if err := store.RenameChat("999@g.us", "Never Seen"); err != nil {
		t.Fatalf("rename chat: %v", err)
	}

	var count int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM chats").Scan(&count); err != nil {
		t.Fatalf("count chats: %v", err)
	}
	if count != 0 {
		t.Fatalf("chats = %d, want 0", count)
	}
}

func TestStoreMessageContext(t *testing.T) {
	store := newTestMessageStore(t)
	ts := time.Date(2026, 10, 13, 19, 43, 0, 0, time.UTC)
	if err := store.StoreChat("g@g.us", "Friday", ts); err != nil {
		t.Fatalf("store chat: %v", err)
	}
	if err := store.StoreMessage("M1", "g@g.us", "me", "Simon", "analyze this", ts, true, "", "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("store: %v", err)
	}
	if err := store.StoreMessageContext("M1", "g@g.us", "Q1", "123@s.whatsapp.net", "https://x.test/reel", true); err != nil {
		t.Fatalf("store context: %v", err)
	}
	var qid, qtext, reply string
	var fwd bool
	if err := store.db.QueryRow("SELECT quoted_message_id, quoted_text_preview, reply_to_message_id, is_forwarded FROM messages WHERE id = 'M1'").Scan(&qid, &qtext, &reply, &fwd); err != nil {
		t.Fatalf("read: %v", err)
	}
	if qid != "Q1" || qtext != "https://x.test/reel" || reply != "Q1" || !fwd {
		t.Fatalf("got qid=%q qtext=%q reply=%q fwd=%v", qid, qtext, reply, fwd)
	}
}
