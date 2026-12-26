"""Utility functions and logging setup for WhatsApp MCP server."""

import logging
import os
import re
from pathlib import Path

# Load .env file from project root - check multiple locations
try:
    from dotenv import load_dotenv

    # Try multiple locations for .env
    possible_paths = [
        Path(__file__).parent.parent.parent / ".env",  # /app/.env (Docker)
        Path(__file__).parent.parent.parent.parent / ".env",  # /whatsapp-mcp-extended/.env (local)
        Path.cwd() / ".env",  # Current working directory
    ]

    for env_path in possible_paths:
        if env_path.exists():
            load_dotenv(env_path)
            break
except ImportError:
    pass  # python-dotenv not available, continue without it


# People post these logs in public issues. Message text, names and file names must never be
# logged, at any level; phone numbers and chat ids are shortened to their last four digits.
_LONG_NUMBER = re.compile(r"(?<![0-9A-Za-z])\d{3,}(\d{4})(?![0-9A-Za-z])")
# Errors that quote data: SQLite on text that isn't UTF-8, the MCP library on a notification it
# rejects (both quote it last, so cut to the end), and pydantic on input that fails validation.
_QUOTED_TO_END = re.compile(r"(with text '|Message was: ).*", re.DOTALL)
_REJECTED_INPUT = re.compile(r"input_value=.*?, input_type=", re.DOTALL)

# Loggers that DEBUG=true switches to debug: they log method names and stream states. The
# debug lines of other libraries hold whole requests and answers, so those stay at INFO.
_DEBUG_LOGGERS = ("whatsapp-mcp", "mcp.server.streamable_http", "mcp.server.streamable_http_manager")


def redact(text: str) -> str:
    """Shorten phone numbers and chat ids in a log line, and leave out data that errors quote.

    Args:
        text: Log line.

    Returns:
        The line, with 6500001234@s.whatsapp.net as …1234@s.whatsapp.net.
    """
    text = _REJECTED_INPUT.sub("input_value=…, input_type=", text)
    text = _QUOTED_TO_END.sub(r"\1…", text)
    return _LONG_NUMBER.sub(r"…\1", text)


class _RedactingFormatter(logging.Formatter):
    """Formatter that passes the finished line, traceback included, through redact()."""

    def format(self, record: logging.LogRecord) -> str:
        return redact(super().format(record))


# Set up logging
def setup_logging(debug: bool = False) -> logging.Logger:
    """Configure and return the application logger.

    Args:
        debug: Enable DEBUG level logging if True, for this server and the MCP transport only.

    Returns:
        Configured logger instance.
    """
    handler = logging.StreamHandler()
    handler.setFormatter(_RedactingFormatter("%(asctime)s - %(name)s - %(levelname)s - %(message)s"))
    logging.basicConfig(level=logging.INFO, handlers=[handler])
    for name in _DEBUG_LOGGERS:
        logging.getLogger(name).setLevel(logging.DEBUG if debug else logging.INFO)
    return logging.getLogger("whatsapp-mcp")


# Initialize logger based on DEBUG env var
logger = setup_logging(os.getenv("DEBUG", "false").lower() == "true")


# Database paths — resolution order:
#   1. WA_STORE_PATH env var (explicit override)
#   2. /app/store  (Docker bind mount)
#   3. <project_root>/whatsapp-bridge/store  (local dev, bridge-relative)
#   4. <project_root>/store  (legacy / symlink)
_wa_store_env = os.getenv("WA_STORE_PATH")
if _wa_store_env:
    _store_path = _wa_store_env
elif os.path.exists("/app/store"):
    _store_path = "/app/store"
else:
    _project_root = os.path.dirname(os.path.dirname(os.path.dirname(__file__)))
    _local_dev_path = os.path.join(_project_root, "whatsapp-bridge", "store")
    _legacy_path = os.path.join(_project_root, "store")
    _store_path = _local_dev_path if os.path.exists(_local_dev_path) else _legacy_path

MESSAGES_DB_PATH = os.path.join(_store_path, "messages.db")
WHATSAPP_DB_PATH = os.path.join(_store_path, "whatsapp.db")

# Fail loudly on import if the bridge DB is missing — sqlite3.connect() silently
# creates an empty file at a wrong path, which causes every query to return empty
# results with no error. Set WA_SKIP_DB_CHECK=1 to bypass (tests, lint).
if not os.getenv("WA_SKIP_DB_CHECK") and not os.path.exists(MESSAGES_DB_PATH):
    raise FileNotFoundError(
        f"WhatsApp MCP: messages.db not found at {MESSAGES_DB_PATH}\n"
        f"  Bridge store resolved to: {_store_path}\n"
        f"  Override with: WA_STORE_PATH=/path/to/store\n"
        f"  Bridge not running or store not mounted?"
    )


# Bridge API configuration
_bridge_host = os.getenv("BRIDGE_HOST", "localhost:8080")
if ":" not in _bridge_host:
    _bridge_host = f"{_bridge_host}:8080"
BRIDGE_HOST = _bridge_host
WHATSAPP_API_BASE_URL = f"http://{BRIDGE_HOST}/api"


def get_sender_name(sender_jid: str) -> str:
    """Get display name for a sender JID.

    Args:
        sender_jid: WhatsApp JID of the sender.

    Returns:
        Display name or phone number if name not found.
    """
    from .database import get_contact_by_jid

    if sender_jid.endswith("@s.whatsapp.net"):
        contact = get_contact_by_jid(sender_jid)
        if contact:
            return contact.name or contact.push_name or contact.phone_number
    return sender_jid.split("@")[0]
