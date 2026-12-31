"""The server log must not hold message text, names or full phone numbers.

People post it in public issues, and docker-compose.yaml runs the server with DEBUG=true.
"""

import asyncio
import logging
import os
import socket
import sqlite3
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest
from mcp import ClientSession
from mcp.client.sse import sse_client
from mcp.client.streamable_http import streamablehttp_client

from lib.utils import _RedactingFormatter, redact

SERVER_DIR = Path(__file__).parent.parent
PHONE = "6500001234"
SECRETS = {
    "stored message": "MARKSTORED",
    "message with a broken character": "MARKBROKEN",
    "sent message": "MARKSENT",
    "contact name": "MARKNAME",
    "API key": "MARKKEY",
    "phone number": PHONE,
}


@pytest.mark.parametrize(
    ("line", "expected"),
    [
        ("from 6500001234@s.whatsapp.net", "from …1234@s.whatsapp.net"),
        (
            "404 for url: http://bridge:8080/api/group/120363000000009876@g.us",
            "404 for url: http://bridge:8080/api/group/…9876@g.us",
        ),
        ("?jid=6500001234%40s.whatsapp.net", "?jid=…1234%40s.whatsapp.net"),
        ("mkdir store/media/6500001234_s.whatsapp.net: denied", "mkdir store/media/…1234_s.whatsapp.net: denied"),
        ("message 3EB0123456789ABCDEF012 failed", "message 3EB0123456789ABCDEF012 failed"),
        ("2026-12-26 05:17:36,123 stored 123456", "2026-12-26 05:17:36,123 stored 123456"),
        ("[type=x, input_value={'message': 'MARK, x'}, input_type=dict]", "[type=x, input_value=…, input_type=dict]"),
        (
            "Could not decode to UTF-8 column 'content' with text 'it's\nMARK'",
            "Could not decode to UTF-8 column 'content' with text '…",
        ),
        (
            "Failed to validate notification: x. Message was: method='y' params={'message': 'MARK'}",
            "Failed to validate notification: x. Message was: …",
        ),
    ],
)
def test_redact(line: str, expected: str) -> None:
    """Ids are shortened, everything needed to find a fault stays."""
    assert redact(line) == expected


def test_formatter_redacts_tracebacks() -> None:
    """The text of an exception goes through redact() too."""
    try:
        raise ValueError(f"no chat {PHONE}")
    except ValueError:
        record = logging.LogRecord("x", logging.ERROR, __file__, 1, "failed for %s", (PHONE,), sys.exc_info())
    text = _RedactingFormatter("%(message)s").format(record)

    assert PHONE not in text
    assert "failed for …1234" in text
    assert "ValueError: no chat …1234" in text


class _FailingBridge(BaseHTTPRequestHandler):
    """Stands in for the Go bridge and refuses everything, so that errors get logged."""

    def _refuse(self) -> None:
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.send_error(500)

    do_GET = do_POST = _refuse

    def log_message(self, format: str, *args: object) -> None:
        pass


def _make_store(path: Path) -> None:
    conn = sqlite3.connect(path / "messages.db")
    conn.executescript(
        f"""
        CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
        CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
            media_type TEXT, filename TEXT, file_length INTEGER,
            quoted_message_id TEXT, quoted_sender_name TEXT, quoted_text_preview TEXT,
            is_forwarded BOOLEAN);
        INSERT INTO chats VALUES ('{PHONE}@s.whatsapp.net', 'MARKNAME', '2026-12-01T10:00:00+00:00');
        INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES
            ('M1', '{PHONE}@s.whatsapp.net', '{PHONE}', 'MARKSTORED', '2026-12-01T10:00:00+00:00', 0),
            ('M0', '{PHONE}@s.whatsapp.net', '{PHONE}', CAST(x'{b"MARKBROKEN".hex()}ff' AS TEXT), '2026-11-01T10:00:00+00:00', 0);
        """
    )
    conn.close()


async def _use_tools(transport: str, port: int) -> str:
    """List chats, then send and download, which the bridge refuses. Return the answers."""
    client = (
        sse_client(f"http://127.0.0.1:{port}/sse")
        if transport == "sse"
        else streamablehttp_client(f"http://127.0.0.1:{port}/mcp")
    )
    chat = f"{PHONE}@s.whatsapp.net"
    answers = []
    async with client as streams, ClientSession(streams[0], streams[1]) as session:
        await session.initialize()
        for name, arguments in (
            ("list_chats", {}),
            ("list_messages", {"chat_jid": chat}),  # M0 is not valid UTF-8; SQLite's error quotes it
            ("send_message", {"recipient": PHONE, "message": "MARKSENT"}),
            ("download_media", {"message_id": "M1", "chat_jid": chat}),
        ):
            result = await session.call_tool(name, arguments)
            answers.append(str(result.content))
    return "\n".join(answers)


@pytest.mark.parametrize("transport", ["streamable-http", "sse"])
def test_server_log_holds_no_private_data(transport: str, tmp_path: Path) -> None:
    """Run the real server with DEBUG=true, as Docker does, and search its output."""
    _make_store(tmp_path)
    bridge = ThreadingHTTPServer(("127.0.0.1", 0), _FailingBridge)
    threading.Thread(target=bridge.serve_forever, daemon=True).start()
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]

    env = os.environ | {
        "DEBUG": "true",
        "MCP_TRANSPORT": transport,
        "HOST": "127.0.0.1",
        "PORT": str(port),
        "WA_STORE_PATH": str(tmp_path),
        "BRIDGE_HOST": f"127.0.0.1:{bridge.server_port}",
        "API_KEY": "MARKKEY",
        "WHATSAPP_MCP_TOOLSETS": "all",
        "PYTHONUNBUFFERED": "1",
    }
    log_path = tmp_path / "server.log"
    with log_path.open("wb") as out:
        server = subprocess.Popen([sys.executable, "main.py"], cwd=SERVER_DIR, env=env, stdout=out, stderr=out)
        try:
            for _ in range(300):
                with socket.socket() as probe:
                    if probe.connect_ex(("127.0.0.1", port)) == 0:
                        break
                assert server.poll() is None, log_path.read_text()
                time.sleep(0.1)
            answers = asyncio.run(_use_tools(transport, port))
        finally:
            server.terminate()
            server.wait(timeout=10)
            bridge.shutdown()
    log = log_path.read_text(encoding="utf-8")

    # The client got the data, so it did pass through the server
    assert "MARKSTORED" in answers
    assert PHONE in answers

    leaks = [f"{label}: {line}" for label, mark in SECRETS.items() for line in log.splitlines() if mark in line]
    assert not leaks, "\n".join(leaks)

    # What the log is for
    assert "Processing request of type CallToolRequest" in log
    assert "Download of message M1 failed: HTTP 500" in log
    assert "Database error: Could not decode to UTF-8 column 'content'" in log
    if transport == "streamable-http":
        assert "mcp.server.streamable_http - DEBUG - " in log
