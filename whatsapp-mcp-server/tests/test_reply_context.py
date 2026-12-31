"""Replies must tell the reader what they answer."""

import sqlite3

import whatsapp


def test_tools_return_reply_context(temp_messages_db, tmp_path, monkeypatch):
    store = str(tmp_path / "whatsapp.db")
    with sqlite3.connect(store) as conn:
        conn.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT, pn TEXT)")
        conn.execute("INSERT INTO whatsmeow_lid_map VALUES ('999', '123456789')")
        conn.execute(
            "CREATE TABLE whatsmeow_contacts "
            "(their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT)"
        )
        conn.execute(
            "INSERT INTO whatsmeow_contacts (their_jid, full_name) VALUES ('123456789@s.whatsapp.net', 'Rina')"
        )
    with sqlite3.connect(temp_messages_db) as conn:
        conn.execute(
            "INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, "
            "quoted_message_id, quoted_sender_name, quoted_text_preview) "
            "VALUES ('reply', '123456789@s.whatsapp.net', '123456789', 'yes, that one', "
            "'2099-01-01T00:00:00', 0, 'original', '999@lid', 'Dinner Friday?')"
        )
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", temp_messages_db)
    monkeypatch.setattr(whatsapp, "WHATSAPP_DB_PATH", store)
    monkeypatch.setattr(whatsapp, "get_contact_nickname", lambda jid: None)

    listed = whatsapp.list_messages(limit=50)
    reply = next(m for m in listed if m["id"] == "reply")
    for message in (
        reply,
        whatsapp.get_message_context("reply").to_dict()["message"],
        whatsapp.get_last_interaction("123456789@s.whatsapp.net"),
    ):
        assert message["quoted_message_id"] == "original"
        assert message["quoted_sender_name"] == "Rina"
        assert message["quoted_text_preview"] == "Dinner Friday?"
    assert all("quoted_message_id" not in m for m in listed if m["id"] != "reply")
