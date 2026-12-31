import base64
import binascii
import json
import os
import os.path
import sqlite3
import tempfile
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
from typing import Any

import requests

# Load .env file from project root - check multiple locations
try:
    from dotenv import load_dotenv

    # Try multiple locations for .env
    possible_paths = [
        Path(__file__).parent.parent / ".env",  # /app/.env (Docker)
        Path(__file__).parent.parent.parent / ".env",  # One more level up for local
        Path.cwd() / ".env",  # Current working directory
    ]

    for env_path in possible_paths:
        if env_path.exists():
            load_dotenv(env_path)
            break
except ImportError:
    pass  # python-dotenv not available, continue without it

import audio
from lib.bridge import _get_headers
from lib.utils import MESSAGES_DB_PATH, WHATSAPP_DB_PATH, logger

# Use environment variable for bridge host, default to localhost:8080 for development
# BRIDGE_HOST can be "hostname" (uses :8080) or "hostname:port" (uses specified port)
_bridge_host = os.getenv("BRIDGE_HOST", "localhost:8080")
if ":" not in _bridge_host:
    _bridge_host = f"{_bridge_host}:8080"
BRIDGE_HOST = _bridge_host
WHATSAPP_API_BASE_URL = f"http://{BRIDGE_HOST}/api"

# Where base64 uploads are staged for the bridge to read. Must stay one of the
# directories allowed by validateMediaPath in the Go bridge
# (whatsapp-bridge/internal/whatsapp/messages.go); /tmp is the only one of those
# not tied to a particular deployment layout. Literal rather than
# tempfile.gettempdir(), since the allowlist names that exact path.
# Under Docker, docker-compose.yaml shares MEDIA_TEMP_DIR/whatsapp-outgoing
# between this server and the bridge, so staged files must go in there.
MEDIA_TEMP_DIR = "/tmp"


@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: str | None = None
    media_type: str | None = None
    filename: str | None = None
    file_length: int | None = None
    quoted_message_id: str | None = None
    quoted_sender_jid: str | None = None
    quoted_text_preview: str | None = None
    is_forwarded: bool = False

    def to_dict(self) -> dict[str, Any]:
        """Convert Message to dictionary for structured output."""
        result: dict[str, Any] = {
            "id": self.id,
            "chat_jid": self.chat_jid,
            "chat_name": self.chat_name,
            "sender": self.sender,
            "content": self.content,
            "timestamp": self.timestamp.isoformat() if self.timestamp else None,
            "is_from_me": self.is_from_me,
            "media_type": self.media_type,
        }
        # Include media metadata if present
        if self.media_type:
            result["filename"] = self.filename
            result["file_length"] = self.file_length
        if self.quoted_message_id:
            result["quoted_message_id"] = self.quoted_message_id
            if self.quoted_sender_jid:
                # WhatsApp often names the author by LID; try the phone JID too.
                # Replies we send store the bare number, so try both address forms.
                sender = self.quoted_sender_jid
                bare = "@" not in sender
                for address in [f"{sender}@s.whatsapp.net", f"{sender}@lid"] if bare else [sender]:
                    name = next(
                        (n for jid in _resolve_equivalent_jids(address) if (n := get_sender_name(jid)) != jid), sender
                    )
                    if name != sender:
                        break
                result["quoted_sender_name"] = name
            text = self.quoted_text_preview
            result["quoted_text_preview"] = f"{text[:200]}…" if text and len(text) > 200 else text
        if self.is_forwarded:
            result["is_forwarded"] = True
        return result


@dataclass
class Chat:
    jid: str
    name: str | None
    last_message_time: datetime | None
    last_message: str | None = None
    last_message_id: str | None = None
    last_sender: str | None = None
    last_is_from_me: bool | None = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

    def to_dict(self) -> dict[str, Any]:
        """Convert Chat to dictionary for structured output."""
        return {
            "jid": self.jid,
            "name": self.name,
            "is_group": self.is_group,
            "last_message_time": self.last_message_time.isoformat() if self.last_message_time else None,
            "last_message": self.last_message,
            "last_message_id": self.last_message_id,
            "last_sender": self.last_sender,
            "last_is_from_me": self.last_is_from_me,
        }


def _resolve_equivalent_jids(jid: str) -> list[str]:
    """Resolve a JID to its LID/phone equivalent(s) using whatsmeow_lid_map.

    WhatsApp migrated one-to-one chats to LID addressing. A single conversation
    can be split across two chat_jid values in messages.db:
      - Phone format: 34663060433@s.whatsapp.net
      - LID format:   154713345548441@lid

    Returns a list including the original JID plus any equivalent found.
    Groups (@g.us) and unknown suffixes pass through unchanged.
    """
    if "@" not in jid:
        return [jid]
    bare, suffix = jid.split("@", 1)
    if suffix not in ("s.whatsapp.net", "lid"):
        return [jid]
    try:
        conn = sqlite3.connect(WHATSAPP_DB_PATH)
        cursor = conn.cursor()
        if suffix == "s.whatsapp.net":
            row = cursor.execute("SELECT lid FROM whatsmeow_lid_map WHERE pn = ?", (bare,)).fetchone()
            if row:
                return [jid, f"{row[0]}@lid"]
        else:
            row = cursor.execute("SELECT pn FROM whatsmeow_lid_map WHERE lid = ?", (bare,)).fetchone()
            if row:
                return [jid, f"{row[0]}@s.whatsapp.net"]
        return [jid]
    except sqlite3.Error:
        return [jid]
    finally:
        if "conn" in locals():
            conn.close()


@dataclass
class Contact:
    phone_number: str
    name: str | None
    jid: str
    first_name: str | None = None
    full_name: str | None = None
    push_name: str | None = None
    business_name: str | None = None
    nickname: str | None = None  # User-defined nickname

    def to_dict(self) -> dict[str, Any]:
        """Convert Contact to dictionary for structured output."""
        return {
            "jid": self.jid,
            "phone_number": self.phone_number,
            "name": self.name,
            "first_name": self.first_name,
            "full_name": self.full_name,
            "push_name": self.push_name,
            "business_name": self.business_name,
            "nickname": self.nickname,
        }


@dataclass
class MessageContext:
    message: Message
    before: list[Message]
    after: list[Message]

    def to_dict(self) -> dict[str, Any]:
        """Convert MessageContext to dictionary."""
        return {
            "message": self.message.to_dict(),
            "before": [message.to_dict() for message in self.before],
            "after": [message.to_dict() for message in self.after],
        }


def get_sender_name(sender_jid: str) -> str:
    """Get the best available name for a sender using both contact and chat data."""
    try:
        # First check for custom nickname
        nickname = get_contact_nickname(sender_jid)
        if nickname:
            return nickname

        # Try to get rich contact information from WhatsApp store
        whatsapp_conn = sqlite3.connect(WHATSAPP_DB_PATH)
        whatsapp_cursor = whatsapp_conn.cursor()

        # Look for contact in WhatsApp contacts
        whatsapp_cursor.execute(
            """
            SELECT first_name, full_name, push_name, business_name
            FROM whatsmeow_contacts
            WHERE their_jid = ?
            LIMIT 1
        """,
            (sender_jid,),
        )

        contact_result = whatsapp_cursor.fetchone()
        whatsapp_conn.close()

        if contact_result:
            first_name, full_name, push_name, business_name = contact_result
            # Return the best available name
            return full_name or push_name or first_name or business_name or sender_jid

        # Fall back to chat database
        messages_conn = sqlite3.connect(MESSAGES_DB_PATH)
        messages_cursor = messages_conn.cursor()

        # First try matching by exact JID
        messages_cursor.execute(
            """
            SELECT name
            FROM chats
            WHERE jid = ?
            LIMIT 1
        """,
            (sender_jid,),
        )

        result = messages_cursor.fetchone()

        # If no result, try looking for the number within JIDs
        if not result:
            # Extract the phone number part if it's a JID
            if "@" in sender_jid:
                phone_part = sender_jid.split("@")[0]
            else:
                phone_part = sender_jid

            messages_cursor.execute(
                """
                SELECT name
                FROM chats
                WHERE jid LIKE ?
                LIMIT 1
            """,
                (f"%{phone_part}%",),
            )

            result = messages_cursor.fetchone()

        if result and result[0]:
            return result[0]
        else:
            return sender_jid

    except sqlite3.Error as e:
        logger.error("Database error while getting sender name: %s", e)
        return sender_jid
    finally:
        if "messages_conn" in locals():
            messages_conn.close()


def format_message(message: Message, show_chat_info: bool = True) -> str:
    """Print a single message with consistent formatting."""
    output = ""

    if show_chat_info and message.chat_name:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] Chat: {message.chat_name} "
    else:
        output += f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "

    content_prefix = ""
    if hasattr(message, "media_type") and message.media_type:
        content_prefix = f"[{message.media_type} - Message ID: {message.id} - Chat JID: {message.chat_jid}] "

    try:
        sender_name = get_sender_name(message.sender) if not message.is_from_me else "Me"
        output += f"From: {sender_name}: {content_prefix}{message.content}\n"
    except Exception as e:
        logger.error("Error formatting message: %s", e)
    return output


def format_messages_list(messages: list[Message], show_chat_info: bool = True) -> str:
    output = ""
    if not messages:
        output += "No messages to display."
        return output

    for message in messages:
        output += format_message(message, show_chat_info)
    return output


def list_messages(
    after: str | None = None,
    before: str | None = None,
    sender_phone_number: str | None = None,
    chat_jid: str | None = None,
    query: str | None = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = False,
    context_before: int = 1,
    context_after: int = 1,
) -> list[dict[str, Any]]:
    """Get messages matching the specified criteria with optional context.

    Returns a list of message dictionaries with structured data.
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Build base query - include filename and file_length for media metadata
        query_parts = [
            "SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, messages.filename, messages.file_length, messages.quoted_message_id, messages.quoted_sender_name, messages.quoted_text_preview, messages.is_forwarded FROM messages"
        ]
        query_parts.append("JOIN chats ON messages.chat_jid = chats.jid")
        where_clauses = []
        params: list[Any] = []

        # Add filters
        if after:
            try:
                after_dt = datetime.fromisoformat(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")
            where_clauses.append("messages.timestamp > ?")
            params.append(after_dt)

        if before:
            try:
                before_dt = datetime.fromisoformat(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")
            where_clauses.append("messages.timestamp < ?")
            params.append(before_dt)

        if sender_phone_number:
            where_clauses.append("messages.sender = ?")
            params.append(sender_phone_number)

        if chat_jid:
            equiv = _resolve_equivalent_jids(chat_jid)
            if len(equiv) > 1:
                ph = ",".join("?" * len(equiv))
                where_clauses.append(f"messages.chat_jid IN ({ph})")
                params.extend(equiv)
            else:
                where_clauses.append("messages.chat_jid = ?")
                params.append(chat_jid)

        if query:
            where_clauses.append("LOWER(messages.content) LIKE LOWER(?)")
            params.append(f"%{query}%")

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        # Add pagination
        offset = page * limit
        query_parts.append("ORDER BY messages.timestamp DESC")
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        messages = cursor.fetchall()

        result = []
        for msg in messages:
            message = Message(
                timestamp=datetime.fromisoformat(msg[0]),
                sender=msg[1],
                chat_name=msg[2],
                content=msg[3],
                is_from_me=msg[4],
                chat_jid=msg[5],
                id=msg[6],
                media_type=msg[7],
                filename=msg[8],
                file_length=msg[9],
                quoted_message_id=msg[10],
                quoted_sender_jid=msg[11],
                quoted_text_preview=msg[12],
                is_forwarded=bool(msg[13]),
            )
            result.append(message)

        if include_context and result:
            # Add context for each message
            messages_with_context = []
            seen_ids = set()
            for msg in result:
                context = get_message_context(msg.id, context_before, context_after)
                for ctx_msg in context.before:
                    if ctx_msg.id not in seen_ids:
                        messages_with_context.append(ctx_msg.to_dict())
                        seen_ids.add(ctx_msg.id)
                if context.message.id not in seen_ids:
                    messages_with_context.append(context.message.to_dict())
                    seen_ids.add(context.message.id)
                for ctx_msg in context.after:
                    if ctx_msg.id not in seen_ids:
                        messages_with_context.append(ctx_msg.to_dict())
                        seen_ids.add(ctx_msg.id)
            return messages_with_context

        # Return messages as list of dicts
        return [msg.to_dict() for msg in result]

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return []
    finally:
        if "conn" in locals():
            conn.close()


def get_message_context(message_id: str, before: int = 5, after: int = 5) -> MessageContext:
    """Get context around a specific message."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Get the target message first
        cursor.execute(
            """
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.chat_jid, messages.media_type, messages.filename, messages.file_length, messages.quoted_message_id, messages.quoted_sender_name, messages.quoted_text_preview, messages.is_forwarded
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.id = ?
        """,
            (message_id,),
        )
        msg_data = cursor.fetchone()

        if not msg_data:
            raise ValueError(f"Message with ID {message_id} not found")

        target_message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[8],
            filename=msg_data[9],
            file_length=msg_data[10],
            quoted_message_id=msg_data[11],
            quoted_sender_jid=msg_data[12],
            quoted_text_preview=msg_data[13],
            is_forwarded=bool(msg_data[14]),
        )

        # Get messages before
        cursor.execute(
            """
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, messages.filename, messages.file_length, messages.quoted_message_id, messages.quoted_sender_name, messages.quoted_text_preview, messages.is_forwarded
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp < ?
            ORDER BY messages.timestamp DESC
            LIMIT ?
        """,
            (msg_data[7], msg_data[0], before),
        )

        before_messages = []
        for msg in cursor.fetchall():
            before_messages.append(
                Message(
                    timestamp=datetime.fromisoformat(msg[0]),
                    sender=msg[1],
                    chat_name=msg[2],
                    content=msg[3],
                    is_from_me=msg[4],
                    chat_jid=msg[5],
                    id=msg[6],
                    media_type=msg[7],
                    filename=msg[8],
                    file_length=msg[9],
                    quoted_message_id=msg[10],
                    quoted_sender_jid=msg[11],
                    quoted_text_preview=msg[12],
                    is_forwarded=bool(msg[13]),
                )
            )

        # Get messages after
        cursor.execute(
            """
            SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me, chats.jid, messages.id, messages.media_type, messages.filename, messages.file_length, messages.quoted_message_id, messages.quoted_sender_name, messages.quoted_text_preview, messages.is_forwarded
            FROM messages
            JOIN chats ON messages.chat_jid = chats.jid
            WHERE messages.chat_jid = ? AND messages.timestamp > ?
            ORDER BY messages.timestamp ASC
            LIMIT ?
        """,
            (msg_data[7], msg_data[0], after),
        )

        after_messages = []
        for msg in cursor.fetchall():
            after_messages.append(
                Message(
                    timestamp=datetime.fromisoformat(msg[0]),
                    sender=msg[1],
                    chat_name=msg[2],
                    content=msg[3],
                    is_from_me=msg[4],
                    chat_jid=msg[5],
                    id=msg[6],
                    media_type=msg[7],
                    filename=msg[8],
                    file_length=msg[9],
                    quoted_message_id=msg[10],
                    quoted_sender_jid=msg[11],
                    quoted_text_preview=msg[12],
                    is_forwarded=bool(msg[13]),
                )
            )

        return MessageContext(message=target_message, before=before_messages, after=after_messages)

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        raise
    finally:
        if "conn" in locals():
            conn.close()


def list_chats(
    query: str | None = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active",
) -> list[dict[str, Any]]:
    """Get chats matching the specified criteria."""
    print(f"Debug: Database path: {MESSAGES_DB_PATH}")
    print(f"Debug: Database exists: {os.path.exists(MESSAGES_DB_PATH)}")

    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Debug: Check if tables exist
        cursor.execute("SELECT name FROM sqlite_master WHERE type='table';")
        tables = cursor.fetchall()
        print(f"Debug: Available tables: {tables}")

        # Debug: Check row counts
        try:
            cursor.execute("SELECT COUNT(*) FROM chats")
            chat_count = cursor.fetchone()[0]
            print(f"Debug: Total chats in database: {chat_count}")
        except Exception as e:
            print(f"Debug: Error counting chats: {e}")

        # Build base query.
        # Always join the latest message per chat to avoid SELECT/JOIN drift when
        # include_last_message=False (regression in issue #39).
        query_parts = [
            """
            SELECT
                chats.jid,
                chats.name,
                chats.last_message_time,
                lm.content as last_message,
                lm.id as last_message_id,
                lm.sender as last_sender,
                lm.is_from_me as last_is_from_me
            FROM chats
            LEFT JOIN (
                SELECT
                    chat_jid,
                    content,
                    id,
                    sender,
                    is_from_me,
                    ROW_NUMBER() OVER (
                        PARTITION BY chat_jid
                        ORDER BY timestamp DESC, id DESC
                    ) as rn
                FROM messages
            ) lm ON chats.jid = lm.chat_jid AND lm.rn = 1
            """
        ]

        where_clauses = []
        params: list[Any] = []

        if query:
            where_clauses.append("(LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?)")
            params.extend([f"%{query}%", f"%{query}%"])

        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))

        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")

        # Add pagination
        offset = (page) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])

        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()

        result = []
        for chat_data in chats:
            last_message = chat_data[3] if include_last_message else None
            last_message_id = chat_data[4] if include_last_message else None
            last_sender = chat_data[5] if include_last_message else None
            last_is_from_me = chat_data[6] if include_last_message else None

            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=last_message,
                last_message_id=last_message_id,
                last_sender=last_sender,
                last_is_from_me=last_is_from_me,
            )
            result.append(chat.to_dict())

        return result

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return []
    finally:
        if "conn" in locals():
            conn.close()


def search_contacts(query: str) -> list[dict[str, Any]]:
    """Search contacts by name or phone number using both WhatsApp contacts and chat data."""
    try:
        # Connect to both databases
        whatsapp_conn = sqlite3.connect(WHATSAPP_DB_PATH)
        whatsapp_cursor = whatsapp_conn.cursor()

        # Split query into characters to support partial matching
        search_pattern = "%" + query + "%"

        # Query WhatsApp contacts database for rich contact information
        whatsapp_cursor.execute(
            """
            SELECT DISTINCT
                their_jid,
                first_name,
                full_name,
                push_name,
                business_name
            FROM whatsmeow_contacts
            WHERE
                (LOWER(COALESCE(first_name, '')) LIKE LOWER(?) OR
                 LOWER(COALESCE(full_name, '')) LIKE LOWER(?) OR
                 LOWER(COALESCE(push_name, '')) LIKE LOWER(?) OR
                 LOWER(COALESCE(business_name, '')) LIKE LOWER(?) OR
                 LOWER(their_jid) LIKE LOWER(?))
                AND their_jid NOT LIKE '%@g.us'
            ORDER BY
                CASE
                    WHEN full_name IS NOT NULL AND full_name != '' THEN full_name
                    WHEN push_name IS NOT NULL AND push_name != '' THEN push_name
                    WHEN first_name IS NOT NULL AND first_name != '' THEN first_name
                    ELSE their_jid
                END
            LIMIT 50
        """,
            (search_pattern, search_pattern, search_pattern, search_pattern, search_pattern),
        )
        whatsapp_contacts = whatsapp_cursor.fetchall()
        result = []
        # If whatsapp_contacts is not empty, use only those
        for contact_data in whatsapp_contacts:
            jid = contact_data[0]
            phone_number = jid.split("@")[0] if "@" in jid else jid
            # Determine best display name
            first_name = contact_data[1]
            full_name = contact_data[2]
            push_name = contact_data[3]
            business_name = contact_data[4]
            display_name = full_name or push_name or first_name or business_name or phone_number
            contact = Contact(
                phone_number=phone_number,
                name=display_name,
                jid=jid,
                first_name=first_name,
                full_name=full_name,
                push_name=push_name,
                business_name=business_name,
            )
            result.append(contact.to_dict())
        return result

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return []
    finally:
        if "whatsapp_conn" in locals():
            whatsapp_conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> list[dict[str, Any]]:
    """Get all chats involving the contact.

    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        equiv = _resolve_equivalent_jids(jid)
        bare_ids = [e.split("@")[0] for e in equiv]
        sender_ph = ",".join("?" * len(bare_ids))
        jid_ph = ",".join("?" * len(equiv))

        cursor.execute(
            f"""
            SELECT DISTINCT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.id as last_message_id,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            JOIN messages m ON c.jid = m.chat_jid
            WHERE m.sender IN ({sender_ph}) OR c.jid IN ({jid_ph})
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """,
            (*bare_ids, *equiv, limit, page * limit),
        )

        chats = cursor.fetchall()

        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
                last_message=chat_data[3],
                last_message_id=chat_data[4],
                last_sender=chat_data[5],
                last_is_from_me=chat_data[6],
            )
            result.append(chat.to_dict())

        return result

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return []
    finally:
        if "conn" in locals():
            conn.close()


def get_last_interaction(jid: str) -> dict[str, Any] | None:
    """Get most recent message involving the contact."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        equiv = _resolve_equivalent_jids(jid)
        bare_ids = [e.split("@")[0] for e in equiv]
        sender_ph = ",".join("?" * len(bare_ids))
        jid_ph = ",".join("?" * len(equiv))

        cursor.execute(
            f"""
            SELECT
                m.timestamp,
                m.sender,
                c.name,
                m.content,
                m.is_from_me,
                c.jid,
                m.id,
                m.media_type,
                m.filename,
                m.file_length, m.quoted_message_id, m.quoted_sender_name, m.quoted_text_preview, m.is_forwarded
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.sender IN ({sender_ph}) OR c.jid IN ({jid_ph})
            ORDER BY m.timestamp DESC
            LIMIT 1
        """,
            (*bare_ids, *equiv),
        )

        msg_data = cursor.fetchone()

        if not msg_data:
            return None

        message = Message(
            timestamp=datetime.fromisoformat(msg_data[0]),
            sender=msg_data[1],
            chat_name=msg_data[2],
            content=msg_data[3],
            is_from_me=msg_data[4],
            chat_jid=msg_data[5],
            id=msg_data[6],
            media_type=msg_data[7],
            filename=msg_data[8],
            file_length=msg_data[9],
            quoted_message_id=msg_data[10],
            quoted_sender_jid=msg_data[11],
            quoted_text_preview=msg_data[12],
            is_forwarded=bool(msg_data[13]),
        )

        return message.to_dict()

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return None
    finally:
        if "conn" in locals():
            conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> dict[str, Any] | None:
    """Get chat metadata by JID."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        query = """
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                lm.content as last_message,
                lm.sender as last_sender,
                lm.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN (
                SELECT
                    chat_jid,
                    content,
                    sender,
                    is_from_me,
                    ROW_NUMBER() OVER (
                        PARTITION BY chat_jid
                        ORDER BY timestamp DESC, id DESC
                    ) as rn
                FROM messages
            ) lm ON c.jid = lm.chat_jid AND lm.rn = 1
        """

        query += " WHERE c.jid = ?"

        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        last_message = chat_data[3] if include_last_message else None
        last_sender = chat_data[4] if include_last_message else None
        last_is_from_me = chat_data[5] if include_last_message else None

        chat = Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=last_message,
            last_sender=last_sender,
            last_is_from_me=last_is_from_me,
        )
        return chat.to_dict()

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return None
    finally:
        if "conn" in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> dict[str, Any] | None:
    """Get chat metadata by sender phone number."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        equiv = _resolve_equivalent_jids(f"{sender_phone_number}@s.whatsapp.net")
        jid_ph = ",".join("?" * len(equiv))

        cursor.execute(
            f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid
                AND c.last_message_time = m.timestamp
            WHERE c.jid IN ({jid_ph}) AND c.jid NOT LIKE '%@g.us'
            LIMIT 1
        """,
            equiv,
        )

        chat_data = cursor.fetchone()

        if not chat_data:
            return None

        chat = Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=datetime.fromisoformat(chat_data[2]) if chat_data[2] else None,
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_is_from_me=chat_data[5],
        )
        return chat.to_dict()

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return None
    finally:
        if "conn" in locals():
            conn.close()


def send_message(
    recipient: str,
    message: str,
    mentioned_jids: list[str] | None = None,
    quoted_message_id: str | None = None,
) -> dict[str, Any]:
    """Send a WhatsApp message and return structured result with message_id.

    Args:
        recipient: WhatsApp JID of the recipient
        message: Text content to send
        mentioned_jids: Optional list of JIDs to mention (e.g. ["5521998593002@s.whatsapp.net"])
        quoted_message_id: Optional ID of a message to quote/reply to
    """
    try:
        # Validate input
        if not recipient:
            return {"success": False, "error": "Recipient must be provided"}

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload: dict[str, Any] = {
            "recipient": recipient,
            "message": message,
        }
        if mentioned_jids:
            payload["mentioned_jids"] = mentioned_jids
        if quoted_message_id:
            payload["quoted_message_id"] = quoted_message_id

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "message_id": result.get("message_id"),
                "timestamp": result.get("timestamp"),
                "recipient": result.get("recipient"),
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {"success": False, "error": f"Error parsing response: {response.text}"}
    except Exception as e:
        return {"success": False, "error": f"Unexpected error: {str(e)}"}


def send_file(
    recipient: str,
    media_path: str | None = None,
    file_content_base64: str | None = None,
    filename: str | None = None,
) -> dict[str, Any]:
    """Send a file via WhatsApp and return structured result with message_id.

    Accepts either a path on this server's filesystem, or the file's bytes as
    base64. The latter exists because MCP clients generally run somewhere else:
    a client holding a file it just produced has no way to put it on this
    server's disk, so a path-only interface makes sending it impossible.
    """
    temp_path: str | None = None
    temp_dir: str | None = None
    try:
        # Validate input
        if not recipient:
            return {"success": False, "error": "Recipient must be provided"}

        if media_path and file_content_base64:
            return {
                "success": False,
                "error": "Provide either media_path or file_content_base64, not both",
            }

        if file_content_base64:
            if filename is None:
                return {
                    "success": False,
                    "error": "filename must be provided with file_content_base64",
                }

            try:
                content = base64.b64decode(file_content_base64, validate=True)
            except (binascii.Error, ValueError) as e:
                return {"success": False, "error": f"Invalid base64 content: {str(e)}"}

            # The bridge reads the file off disk, so the bytes have to land
            # there first — and somewhere validateMediaPath allows.
            media_dir = os.path.join(MEDIA_TEMP_DIR, "whatsapp-outgoing")
            os.makedirs(media_dir, exist_ok=True)
            # Keep the document name exact; put uniqueness in its directory.
            # Empty names and directory markers must still name a regular file.
            safe_name = os.path.basename(filename)
            if safe_name in ("", ".", ".."):
                safe_name = "upload"
            temp_dir = tempfile.mkdtemp(dir=media_dir)
            temp_path = os.path.join(temp_dir, safe_name)
            with open(temp_path, "xb", opener=lambda path, flags: os.open(path, flags, 0o600)) as f:
                os.fchmod(f.fileno(), 0o600)
                f.write(content)

            media_path = temp_path

        if not media_path:
            return {
                "success": False,
                "error": "Either media_path or file_content_base64 must be provided",
            }

        if not os.path.isfile(media_path):
            return {"success": False, "error": f"Media file not found: {media_path}"}

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {"recipient": recipient, "media_path": media_path}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "message_id": result.get("message_id"),
                "timestamp": result.get("timestamp"),
                "recipient": result.get("recipient"),
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {"success": False, "error": f"Error parsing response: {response.text}"}
    except Exception as e:
        return {"success": False, "error": f"Unexpected error: {str(e)}"}
    finally:
        # The bridge reads the file synchronously during /send, so it is safe to
        # remove once that call has returned either way.
        if temp_path:
            try:
                os.remove(temp_path)
            except OSError:
                pass
        if temp_dir:
            try:
                os.rmdir(temp_dir)
            except OSError:
                pass


def send_audio_message(recipient: str, media_path: str) -> dict[str, Any]:
    """Send an audio message via WhatsApp and return structured result with message_id."""
    temp_path: str | None = None
    try:
        # Validate input
        if not recipient:
            return {"success": False, "error": "Recipient must be provided"}

        if not media_path:
            return {"success": False, "error": "Media path must be provided"}

        if not os.path.isfile(media_path):
            return {"success": False, "error": f"Media file not found: {media_path}"}

        if not media_path.endswith(".ogg"):
            try:
                # The bridge reads the converted file off disk, so it goes in the staging dir
                media_dir = os.path.join(MEDIA_TEMP_DIR, "whatsapp-outgoing")
                os.makedirs(media_dir, exist_ok=True)
                temp_path = audio.convert_to_opus_ogg_temp(media_path, output_dir=media_dir)
                media_path = temp_path
            except Exception as e:
                return {
                    "success": False,
                    "error": f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}",
                }

        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {"recipient": recipient, "media_path": media_path}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "message_id": result.get("message_id"),
                "timestamp": result.get("timestamp"),
                "recipient": result.get("recipient"),
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {"success": False, "error": f"Error parsing response: {response.text}"}
    except Exception as e:
        return {"success": False, "error": f"Unexpected error: {str(e)}"}
    finally:
        # The bridge has read the file by the time /send returns
        if temp_path:
            try:
                os.remove(temp_path)
            except OSError:
                pass


def download_media(message_id: str, chat_jid: str) -> str | None:
    """Download media from a message and return the local file path.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message

    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {"message_id": message_id, "chat_jid": chat_jid}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                if path and not os.path.isabs(path):
                    # The bridge reports media paths relative to its own
                    # working directory (the bridge's project root, one
                    # level above WA_STORE_PATH), not this server's cwd.
                    bridge_root = os.path.dirname(os.path.dirname(MESSAGES_DB_PATH))
                    path = os.path.join(bridge_root, path)
                logger.info("Media of message %s downloaded", message_id)
                return path
            else:
                logger.error("Download of message %s failed: %s", message_id, result.get("message", "Unknown error"))
                return None
        else:
            logger.error("Download of message %s failed: HTTP %s - %s", message_id, response.status_code, response.text)
            return None

    except requests.RequestException as e:
        logger.error("Download of message %s failed: request error: %s", message_id, e)
        return None
    except json.JSONDecodeError:
        logger.error("Download of message %s failed: the bridge's answer is not JSON", message_id)
        return None
    except Exception as e:
        logger.error("Download of message %s failed: %s", message_id, e)
        return None


def get_contact_by_jid(jid: str) -> Contact | None:
    """Get detailed contact information by JID."""
    try:
        # First try WhatsApp contacts database
        whatsapp_conn = sqlite3.connect(WHATSAPP_DB_PATH)
        whatsapp_cursor = whatsapp_conn.cursor()

        whatsapp_cursor.execute(
            """
            SELECT their_jid, first_name, full_name, push_name, business_name
            FROM whatsmeow_contacts
            WHERE their_jid = ?
            LIMIT 1
        """,
            (jid,),
        )

        contact_data = whatsapp_cursor.fetchone()
        whatsapp_conn.close()

        # Get custom nickname
        nickname = get_contact_nickname(jid)

        if contact_data:
            phone_number = contact_data[0].split("@")[0] if "@" in contact_data[0] else contact_data[0]
            display_name = (
                nickname or contact_data[2] or contact_data[3] or contact_data[1] or contact_data[4] or phone_number
            )

            return Contact(
                phone_number=phone_number,
                name=display_name,
                jid=contact_data[0],
                first_name=contact_data[1],
                full_name=contact_data[2],
                push_name=contact_data[3],
                business_name=contact_data[4],
                nickname=nickname,
            )

        # Fall back to chats database
        messages_conn = sqlite3.connect(MESSAGES_DB_PATH)
        messages_cursor = messages_conn.cursor()

        messages_cursor.execute(
            """
            SELECT jid, name
            FROM chats
            WHERE jid = ? AND jid NOT LIKE '%@g.us'
            LIMIT 1
        """,
            (jid,),
        )

        chat_data = messages_cursor.fetchone()
        messages_conn.close()

        if chat_data:
            phone_number = chat_data[0].split("@")[0] if "@" in chat_data[0] else chat_data[0]
            display_name = nickname or chat_data[1] or phone_number

            return Contact(phone_number=phone_number, name=display_name, jid=chat_data[0], nickname=nickname)

        return None

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return None


def get_contact_by_phone(phone_number: str) -> Contact | None:
    """Get contact information by phone number."""
    try:
        # Try different JID formats
        possible_jids = [f"{phone_number}@s.whatsapp.net", f"{phone_number}@c.us", phone_number]

        for jid in possible_jids:
            contact = get_contact_by_jid(jid)
            if contact:
                return contact

        # Try partial matching in chats
        messages_conn = sqlite3.connect(MESSAGES_DB_PATH)
        messages_cursor = messages_conn.cursor()

        messages_cursor.execute(
            """
            SELECT jid, name
            FROM chats
            WHERE jid LIKE ? AND jid NOT LIKE '%@g.us'
            LIMIT 1
        """,
            (f"%{phone_number}%",),
        )

        chat_data = messages_cursor.fetchone()
        messages_conn.close()

        if chat_data:
            actual_phone = chat_data[0].split("@")[0] if "@" in chat_data[0] else chat_data[0]
            return Contact(phone_number=actual_phone, name=chat_data[1] or actual_phone, jid=chat_data[0])

        return None

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return None


def list_all_contacts(limit: int = 100) -> list[Contact]:
    """Get all contacts with their detailed information."""
    try:
        contacts = []

        # Get contacts from WhatsApp store
        whatsapp_conn = sqlite3.connect(WHATSAPP_DB_PATH)
        whatsapp_cursor = whatsapp_conn.cursor()

        whatsapp_cursor.execute(
            """
            SELECT their_jid, first_name, full_name, push_name, business_name
            FROM whatsmeow_contacts
            WHERE 1=1 AND their_jid NOT LIKE '%@g.us'
            ORDER BY 
                CASE 
                    WHEN full_name IS NOT NULL AND full_name != '' THEN full_name
                    WHEN push_name IS NOT NULL AND push_name != '' THEN push_name
                    WHEN first_name IS NOT NULL AND first_name != '' THEN first_name
                    ELSE their_jid
                END
            LIMIT ?
        """,
            (limit,),
        )

        whatsapp_contacts = whatsapp_cursor.fetchall()
        whatsapp_conn.close()

        for contact_data in whatsapp_contacts:
            jid = contact_data[0]
            phone_number = jid.split("@")[0] if "@" in jid else jid

            first_name = contact_data[1]
            full_name = contact_data[2]
            push_name = contact_data[3]
            business_name = contact_data[4]

            display_name = full_name or push_name or first_name or business_name or phone_number

            contact = Contact(
                phone_number=phone_number,
                name=display_name,
                jid=jid,
                first_name=first_name,
                full_name=full_name,
                push_name=push_name,
                business_name=business_name,
            )
            contacts.append(contact)

        return contacts

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return []


def format_contact_info(contact: Contact) -> str:
    """Format contact information for display."""
    output = f"📱 {contact.name} ({contact.phone_number})\n"
    output += f"   JID: {contact.jid}\n"

    if contact.full_name and contact.full_name != contact.name:
        output += f"   Full Name: {contact.full_name}\n"

    if contact.first_name and contact.first_name != contact.name:
        output += f"   First Name: {contact.first_name}\n"

    if contact.push_name and contact.push_name != contact.name:
        output += f"   Display Name: {contact.push_name}\n"

    if contact.business_name:
        output += f"   Business: {contact.business_name}\n"

    if contact.nickname:
        output += f"   Nickname: {contact.nickname}\n"

    return output


def set_contact_nickname(jid: str, nickname: str) -> dict[str, Any]:
    """Set a custom nickname for a contact.

    Returns:
        Structured dict with success, jid, nickname, updated_at
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        # Insert or update nickname
        cursor.execute(
            """
            INSERT OR REPLACE INTO contact_nicknames (jid, nickname, updated_at)
            VALUES (?, ?, CURRENT_TIMESTAMP)
        """,
            (jid, nickname),
        )

        conn.commit()

        # Get the updated timestamp
        cursor.execute("SELECT updated_at FROM contact_nicknames WHERE jid = ?", (jid,))
        row = cursor.fetchone()
        updated_at = row[0] if row else None

        return {"success": True, "jid": jid, "nickname": nickname, "updated_at": updated_at}

    except sqlite3.Error as e:
        return {"success": False, "jid": jid, "error": str(e)}
    finally:
        if "conn" in locals():
            conn.close()


def get_contact_nickname(jid: str) -> str | None:
    """Get a contact's custom nickname."""
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        cursor.execute(
            """
            SELECT nickname
            FROM contact_nicknames
            WHERE jid = ?
        """,
            (jid,),
        )

        result = cursor.fetchone()
        return result[0] if result else None

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return None
    finally:
        if "conn" in locals():
            conn.close()


def remove_contact_nickname(jid: str) -> dict[str, Any]:
    """Remove a contact's custom nickname.

    Returns:
        Structured dict with success, jid
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        cursor.execute("DELETE FROM contact_nicknames WHERE jid = ?", (jid,))

        if cursor.rowcount > 0:
            conn.commit()
            return {"success": True, "jid": jid}
        else:
            return {"success": False, "jid": jid, "error": "No nickname found"}

    except sqlite3.Error as e:
        return {"success": False, "jid": jid, "error": str(e)}
    finally:
        if "conn" in locals():
            conn.close()


def list_contact_nicknames() -> list[dict[str, Any]]:
    """List all custom contact nicknames with timestamps.

    Returns:
        List of dicts with jid, nickname, created_at, updated_at
    """
    try:
        conn = sqlite3.connect(MESSAGES_DB_PATH)
        cursor = conn.cursor()

        cursor.execute("""
            SELECT jid, nickname, created_at, updated_at
            FROM contact_nicknames
            ORDER BY nickname
        """)

        return [
            {"jid": row[0], "nickname": row[1], "created_at": row[2], "updated_at": row[3]} for row in cursor.fetchall()
        ]

    except sqlite3.Error as e:
        logger.error("Database error: %s", e)
        return []
    finally:
        if "conn" in locals():
            conn.close()


# Phase 1 Features: Reactions, Edit, Delete, Group Info, Mark Read


def send_reaction(chat_jid: str, message_id: str, emoji: str) -> dict[str, Any]:
    """Send an emoji reaction to a message.

    Args:
        chat_jid: The JID of the chat containing the message
        message_id: The ID of the message to react to
        emoji: The emoji to react with (empty string to remove reaction)

    Returns:
        Structured dict with success, chat_jid, message_id, emoji, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/reaction"
        payload = {"chat_jid": chat_jid, "message_id": message_id, "emoji": emoji}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "chat_jid": chat_jid,
                "message_id": message_id,
                "emoji": emoji,
                "action": "remove" if emoji == "" else "add",
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {
                "success": False,
                "chat_jid": chat_jid,
                "message_id": message_id,
                "error": f"HTTP {response.status_code} - {response.text}",
            }

    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "message_id": message_id, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_id": message_id,
            "error": f"Error parsing response: {response.text}",
        }
    except Exception as e:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_id": message_id,
            "error": f"Unexpected error: {str(e)}",
        }


def edit_message(chat_jid: str, message_id: str, new_content: str) -> dict[str, Any]:
    """Edit a previously sent message.

    Args:
        chat_jid: The JID of the chat containing the message
        message_id: The ID of the message to edit
        new_content: The new message content

    Returns:
        Structured dict with success, chat_jid, message_id, new_content, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/edit"
        payload = {"chat_jid": chat_jid, "message_id": message_id, "new_content": new_content}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "chat_jid": chat_jid,
                "message_id": message_id,
                "new_content": new_content,
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {
                "success": False,
                "chat_jid": chat_jid,
                "message_id": message_id,
                "error": f"HTTP {response.status_code} - {response.text}",
            }

    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "message_id": message_id, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_id": message_id,
            "error": f"Error parsing response: {response.text}",
        }
    except Exception as e:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_id": message_id,
            "error": f"Unexpected error: {str(e)}",
        }


def delete_message(chat_jid: str, message_id: str, sender_jid: str | None = None) -> dict[str, Any]:
    """Delete/revoke a message.

    Args:
        chat_jid: The JID of the chat containing the message
        message_id: The ID of the message to delete
        sender_jid: Optional sender JID for admin revoking others' messages in groups

    Returns:
        Structured dict with success, chat_jid, message_id, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/delete"
        payload = {"chat_jid": chat_jid, "message_id": message_id}
        if sender_jid:
            payload["sender_jid"] = sender_jid

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "chat_jid": chat_jid,
                "message_id": message_id,
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {
                "success": False,
                "chat_jid": chat_jid,
                "message_id": message_id,
                "error": f"HTTP {response.status_code} - {response.text}",
            }

    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "message_id": message_id, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_id": message_id,
            "error": f"Error parsing response: {response.text}",
        }
    except Exception as e:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_id": message_id,
            "error": f"Unexpected error: {str(e)}",
        }


def get_group_info(group_jid: str) -> dict[str, Any]:
    """Get information about a WhatsApp group.

    Args:
        group_jid: The JID of the group (e.g., "123456789@g.us")

    Returns:
        Structured dict with success, group_jid, name, topic, participants, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/{group_jid}"

        response = requests.get(url, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                data = result.get("data", {})
                # Enrich participants with names from contacts
                participants = data.get("participants", [])
                enriched_participants = []
                for p in participants:
                    jid = p.get("jid", "")
                    phone = jid.split("@")[0] if "@" in jid else jid
                    # Try to get contact name
                    contact_name = None
                    try:
                        contacts = search_contacts(phone)
                        if contacts:
                            contact_name = (
                                contacts[0].get("name") or contacts[0].get("full_name") or contacts[0].get("push_name")
                            )
                    except Exception:
                        pass
                    enriched_participants.append(
                        {
                            "jid": jid,
                            "name": contact_name,
                            "is_admin": p.get("is_admin", False),
                            "is_super_admin": p.get("is_super_admin", False),
                        }
                    )
                return {
                    "success": True,
                    "group_jid": group_jid,
                    "name": data.get("name"),
                    "topic": data.get("topic"),
                    "created_at": data.get("created_at"),
                    "created_by": data.get("created_by"),
                    "participant_count": len(enriched_participants),
                    "participants": enriched_participants,
                }
            else:
                return {"success": False, "group_jid": group_jid, "error": result.get("message", "Unknown error")}
        else:
            return {"success": False, "group_jid": group_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "group_jid": group_jid, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {"success": False, "group_jid": group_jid, "error": f"Error parsing response: {response.text}"}
    except Exception as e:
        return {"success": False, "group_jid": group_jid, "error": f"Unexpected error: {str(e)}"}


def mark_messages_read(
    chat_jid: str,
    message_ids: list[str],
    sender_jid: str | None = None,
    receipt_type: str | None = None,
) -> dict[str, Any]:
    """Mark messages as read.

    Args:
        chat_jid: The JID of the chat containing the messages
        message_ids: List of message IDs to mark as read
        sender_jid: Optional sender JID (required for group chats)
        receipt_type: "read" (default) or "played" for voice messages that were listened to

    Returns:
        Structured dict with success, chat_jid, message_ids, count, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/read"
        payload = {"chat_jid": chat_jid, "message_ids": message_ids}
        if sender_jid:
            payload["sender_jid"] = sender_jid
        if receipt_type:
            payload["receipt_type"] = receipt_type

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "chat_jid": chat_jid,
                "message_ids": message_ids,
                "count": len(message_ids),
                "error": result.get("message") if not result.get("success") else None,
            }
        else:
            return {
                "success": False,
                "chat_jid": chat_jid,
                "message_ids": message_ids,
                "error": f"HTTP {response.status_code} - {response.text}",
            }

    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "message_ids": message_ids, "error": f"Request error: {str(e)}"}
    except json.JSONDecodeError:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_ids": message_ids,
            "error": f"Error parsing response: {response.text}",
        }
    except Exception as e:
        return {
            "success": False,
            "chat_jid": chat_jid,
            "message_ids": message_ids,
            "error": f"Unexpected error: {str(e)}",
        }


# Phase 2: Group Management


def create_group(name: str, participants: list[str]) -> dict[str, Any]:
    """Create a new WhatsApp group.

    Args:
        name: The name for the new group
        participants: List of participant JIDs to add to the group

    Returns:
        Structured dict with success, group_jid, name, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/create"
        payload = {"name": name, "participants": participants}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": result.get("group_jid"),
                "name": result.get("name"),
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def add_group_members(group_jid: str, participants: list[str]) -> dict[str, Any]:
    """Add members to a WhatsApp group.

    Args:
        group_jid: The JID of the group
        participants: List of participant JIDs to add

    Returns:
        Structured dict with success, group_jid, participants, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/add-members"
        payload = {"group_jid": group_jid, "participants": participants}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": group_jid,
                "participants": result.get("participants", []),
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "group_jid": group_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "group_jid": group_jid, "error": f"Request error: {str(e)}"}


def remove_group_members(group_jid: str, participants: list[str]) -> dict[str, Any]:
    """Remove members from a WhatsApp group.

    Args:
        group_jid: The JID of the group
        participants: List of participant JIDs to remove

    Returns:
        Structured dict with success, group_jid, participants, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/remove-members"
        payload = {"group_jid": group_jid, "participants": participants}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": group_jid,
                "participants": result.get("participants", []),
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "group_jid": group_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "group_jid": group_jid, "error": f"Request error: {str(e)}"}


def promote_to_admin(group_jid: str, participant: str) -> dict[str, Any]:
    """Promote a group member to admin.

    Args:
        group_jid: The JID of the group
        participant: The JID of the participant to promote

    Returns:
        Structured dict with success, group_jid, participant, action, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/promote"
        payload = {"group_jid": group_jid, "participant": participant}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": group_jid,
                "participant": participant,
                "action": "promoted",
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {
                "success": False,
                "group_jid": group_jid,
                "participant": participant,
                "error": f"HTTP {response.status_code} - {response.text}",
            }

    except requests.RequestException as e:
        return {
            "success": False,
            "group_jid": group_jid,
            "participant": participant,
            "error": f"Request error: {str(e)}",
        }


def demote_admin(group_jid: str, participant: str) -> dict[str, Any]:
    """Demote a group admin to regular member.

    Args:
        group_jid: The JID of the group
        participant: The JID of the admin to demote

    Returns:
        Structured dict with success, group_jid, participant, action, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/demote"
        payload = {"group_jid": group_jid, "participant": participant}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": group_jid,
                "participant": participant,
                "action": "demoted",
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {
                "success": False,
                "group_jid": group_jid,
                "participant": participant,
                "error": f"HTTP {response.status_code} - {response.text}",
            }

    except requests.RequestException as e:
        return {
            "success": False,
            "group_jid": group_jid,
            "participant": participant,
            "error": f"Request error: {str(e)}",
        }


def leave_group(group_jid: str) -> dict[str, Any]:
    """Leave a WhatsApp group.

    Args:
        group_jid: The JID of the group to leave

    Returns:
        Structured dict with success, group_jid, action, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/leave"
        payload = {"group_jid": group_jid}

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": group_jid,
                "action": "left",
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "group_jid": group_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "group_jid": group_jid, "error": f"Request error: {str(e)}"}


def update_group(group_jid: str, name: str | None = None, topic: str | None = None) -> dict[str, Any]:
    """Update group name and/or topic/description.

    Args:
        group_jid: The JID of the group
        name: Optional new name for the group
        topic: Optional new topic/description for the group

    Returns:
        Structured dict with success, group_jid, error
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/group/update"
        payload: dict[str, Any] = {"group_jid": group_jid}
        if name:
            payload["name"] = name
        if topic:
            payload["topic"] = topic

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "group_jid": group_jid,
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "group_jid": group_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "group_jid": group_jid, "error": f"Request error: {str(e)}"}


# Phase 3: Polls


def create_poll(chat_jid: str, question: str, options: list[str], multi_select: bool = False) -> dict[str, Any]:
    """Create and send a poll to a chat.

    Args:
        chat_jid: The JID of the chat to send the poll to
        question: The poll question
        options: List of poll options (2-12 options)
        multi_select: If True, allows multiple selections; if False, single selection only

    Returns:
        Structured dict with success, message_id, timestamp, chat_jid, question, options
    """
    try:
        if len(options) < 2:
            return {"success": False, "error": "At least 2 options are required"}
        if len(options) > 12:
            return {"success": False, "error": "Maximum 12 options allowed"}

        url = f"{WHATSAPP_API_BASE_URL}/poll/create"
        payload = {
            "chat_jid": chat_jid,
            "question": question,
            "options": options,
            "multi_select": multi_select,
        }

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "message_id": result.get("message_id"),
                "timestamp": result.get("timestamp"),
                "chat_jid": chat_jid,
                "question": question,
                "options": options,
                "multi_select": multi_select,
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}


# Phase 4: History Sync


def request_chat_history(
    chat_jid: str, oldest_msg_id: str, oldest_msg_timestamp: int, oldest_msg_from_me: bool = False, count: int = 50
) -> dict[str, Any]:
    """Request older messages for a specific chat (on-demand history sync).

    This sends a request to your phone to sync older messages.
    The messages will arrive asynchronously via the HistorySync event handler.

    Args:
        chat_jid: The JID of the chat to request history for
        oldest_msg_id: The ID of the oldest message you have (messages before this will be requested)
        oldest_msg_timestamp: Unix timestamp in milliseconds of the oldest message
        oldest_msg_from_me: Whether the oldest message was sent by you
        count: Number of messages to request (max 50)

    Returns:
        Structured dict with success, message, chat_jid, count
    """
    try:
        if count <= 0 or count > 50:
            count = 50

        url = f"{WHATSAPP_API_BASE_URL}/history/request"
        payload = {
            "chat_jid": chat_jid,
            "oldest_msg_id": oldest_msg_id,
            "oldest_msg_from_me": oldest_msg_from_me,
            "oldest_msg_timestamp": oldest_msg_timestamp,
            "count": count,
        }

        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            result = response.json()
            return {
                "success": result.get("success", False),
                "message": result.get("message", "History request sent"),
                "chat_jid": chat_jid,
                "count": count,
                "error": result.get("error") if not result.get("success") else None,
            }
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}

    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}


# Phase 5: Advanced Features


def set_presence(presence: str) -> dict[str, Any]:
    """Set your own presence status (available/unavailable).

    Args:
        presence: Either "available" or "unavailable"

    Returns:
        Dict with success status and presence
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/presence/set"
        payload = {"presence": presence}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def subscribe_presence(jid: str) -> dict[str, Any]:
    """Subscribe to presence updates for a contact.

    After subscribing, you'll receive presence events for this contact.

    Args:
        jid: The JID of the contact to subscribe to

    Returns:
        Dict with success status
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/presence/subscribe"
        payload = {"jid": jid}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def get_profile_picture(jid: str, preview: bool = False) -> dict[str, Any]:
    """Get the profile picture URL for a user or group.

    Args:
        jid: The JID of the user or group
        preview: If True, get thumbnail instead of full resolution

    Returns:
        Dict with url, id, type, direct_path (or has_picture=False if none)
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/profile-picture"
        params = {"jid": jid}
        if preview:
            params["preview"] = "true"
        response = requests.get(url, params=params, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def get_blocklist() -> dict[str, Any]:
    """Get the list of blocked users.

    Returns:
        Dict with users list and count
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/blocklist"
        response = requests.get(url, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def update_blocklist(jid: str, action: str) -> dict[str, Any]:
    """Block or unblock a user.

    Args:
        jid: The JID of the user
        action: Either "block" or "unblock"

    Returns:
        Dict with success status
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/blocklist/update"
        payload = {"jid": jid, "action": action}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def follow_newsletter(jid: str) -> dict[str, Any]:
    """Follow (join) a WhatsApp newsletter/channel.

    Args:
        jid: The JID of the newsletter

    Returns:
        Dict with success status
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/newsletter/follow"
        payload = {"jid": jid}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def unfollow_newsletter(jid: str) -> dict[str, Any]:
    """Unfollow a WhatsApp newsletter/channel.

    Args:
        jid: The JID of the newsletter

    Returns:
        Dict with success status
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/newsletter/unfollow"
        payload = {"jid": jid}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def create_newsletter(name: str, description: str = "") -> dict[str, Any]:
    """Create a new WhatsApp newsletter/channel.

    Args:
        name: The name for the newsletter
        description: Optional description

    Returns:
        Dict with jid, name, description of created newsletter
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/newsletter/create"
        payload = {"name": name}
        if description:
            payload["description"] = description
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


# Phase 6: Chat Features


def send_typing(chat_jid: str, state: str = "typing") -> dict[str, Any]:
    """Send typing indicator to a WhatsApp chat.

    This shows "typing..." or "recording audio..." in the chat.
    The indicator automatically clears after a few seconds of inactivity.

    Args:
        chat_jid: The JID of the chat to send typing indicator to
        state: The typing state - "typing" (text), "paused" (stopped), or "recording" (audio)

    Returns:
        Dict with success, chat_jid, state
    """
    try:
        if state not in ("typing", "paused", "recording"):
            return {"success": False, "error": "state must be 'typing', 'paused', or 'recording'"}

        url = f"{WHATSAPP_API_BASE_URL}/typing"
        payload = {"chat_jid": chat_jid, "state": state}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}


def set_about_text(text: str) -> dict[str, Any]:
    """Set your WhatsApp profile "About" status text.

    This updates the text shown in your profile's "About" section,
    visible to your contacts. This is NOT a disappearing status story.

    Args:
        text: The new about text to set (can be empty to clear)

    Returns:
        Dict with success status and the text that was set
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/set-about"
        payload = {"text": text}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def set_disappearing_timer(chat_jid: str, duration: str) -> dict[str, Any]:
    """Set disappearing messages timer for a WhatsApp chat.

    Controls how long messages remain visible before being automatically deleted.
    In groups, only admins can change this setting.

    Args:
        chat_jid: The JID of the chat to configure
        duration: Timer duration - "off" (disabled), "24h", "7d", or "90d"

    Returns:
        Dict with success status, chat_jid, and duration
    """
    try:
        valid_durations = ("off", "24h", "7d", "90d")
        if duration not in valid_durations:
            return {"success": False, "error": f"duration must be one of: {', '.join(valid_durations)}"}

        url = f"{WHATSAPP_API_BASE_URL}/disappearing"
        payload = {"chat_jid": chat_jid, "duration": duration}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}


def send_paused(chat_jid: str) -> dict[str, Any]:
    """Send a "paused typing" indicator to a WhatsApp chat.

    This clears the typing indicator, showing the user has stopped typing.
    Usually called after sending a typing indicator to signal the end of typing.

    Args:
        chat_jid: The JID of the chat to send paused indicator to

    Returns:
        Dict with success status, chat_jid, and state
    """
    return send_typing(chat_jid, "paused")


def get_privacy_settings() -> dict[str, Any]:
    """Fetch your WhatsApp privacy settings.

    Returns the current settings for who can add you to groups, see your status,
    last seen time, profile picture, read receipts, call you, and online status.

    Returns:
        Dict with success status and settings dict containing:
        - group_add: "all", "contacts", "contact_blacklist", or "none"
        - last_seen: "all", "contacts", "contact_blacklist", or "none"
        - status: "all", "contacts", "contact_blacklist", or "none"
        - profile: "all", "contacts", "contact_blacklist", or "none"
        - read_receipts: "all" or "none"
        - call_add: "all" or "known"
        - online: "all" or "match_last_seen"
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/privacy"
        response = requests.get(url, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "error": f"Request error: {str(e)}"}


def pin_chat(chat_jid: str, pin: bool = True) -> dict[str, Any]:
    """Pin or unpin a WhatsApp chat.

    Pinned chats appear at the top of your chat list. You can pin up to 3 chats.

    Args:
        chat_jid: The JID of the chat to pin/unpin
        pin: True to pin the chat, False to unpin (default: True)

    Returns:
        Dict with success status, chat_jid, and pin status
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/pin"
        payload = {"chat_jid": chat_jid, "pin": pin}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}


def mute_chat(chat_jid: str, mute: bool = True, duration: str = "forever") -> dict[str, Any]:
    """Mute or unmute a WhatsApp chat.

    Muted chats won't produce notifications. Mute durations apply relative to when you unmute.

    Args:
        chat_jid: The JID of the chat to mute/unmute
        mute: True to mute the chat, False to unmute (default: True)
        duration: Mute duration - "forever", "15m", "1h", "8h", "1w" (default: "forever", ignored if mute=False)

    Returns:
        Dict with success status, chat_jid, mute, and duration
    """
    try:
        valid_durations = ("forever", "15m", "1h", "8h", "1w")
        if mute and duration not in valid_durations:
            return {"success": False, "error": f"duration must be one of: {', '.join(valid_durations)}"}

        url = f"{WHATSAPP_API_BASE_URL}/mute"
        payload = {"chat_jid": chat_jid, "mute": mute, "duration": duration}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}


def archive_chat(chat_jid: str, archive: bool = True) -> dict[str, Any]:
    """Archive or unarchive a WhatsApp chat.

    Archived chats don't appear in the chat list by default but can be restored.
    Note: Archiving a chat also unpins it automatically.

    Args:
        chat_jid: The JID of the chat to archive/unarchive
        archive: True to archive the chat, False to unarchive (default: True)

    Returns:
        Dict with success status, chat_jid, and archive status
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/archive"
        payload = {"chat_jid": chat_jid, "archive": archive}
        response = requests.post(url, json=payload, headers=_get_headers(), timeout=30)

        if response.status_code == 200:
            return response.json()
        else:
            return {"success": False, "chat_jid": chat_jid, "error": f"HTTP {response.status_code} - {response.text}"}
    except requests.RequestException as e:
        return {"success": False, "chat_jid": chat_jid, "error": f"Request error: {str(e)}"}
