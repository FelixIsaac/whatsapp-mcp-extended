# Troubleshooting Runbook

This guide covers the most common errors in the bridge, the MCP server and the Docker setup, and how to fix them.

Find your symptom or log line below. Each entry follows the same shape: **Symptom → Cause → Solution → Verify**.

Commands assume the default `docker-compose.yaml` (bridge API on `127.0.0.1:8180`, web UI on `127.0.0.1:8090`) and are run from the repository root.
For how sessions expire and what forces a logout, see [Session Reliability](../README.md#session-reliability).

- [Quick Diagnostics](#quick-diagnostics)
- [Connection Errors](#connection-errors): 405, websocket 1006 / EOF, 401, KeepAlive timeout, reconnect loop
- [Session and Pairing](#session-and-pairing): logged out, stream replaced, QR code not showing
- [Sending Errors](#sending-errors): 463, anti-ban refusals, allowlist, API 401 / 429, single tick
- [Database Errors](#database-errors): read-only, locked, corrupted
- [MCP Server Errors](#mcp-server-errors): `messages.db not found`, `BridgeError`, missing module
- [Operational Issues](#operational-issues): restart loops, high memory
- [Questions?](#questions): posting an issue, and [what to take out of a log first](#before-you-post-a-log)

---

## Quick Diagnostics

Run these first. Together they cover most of the entries below.

```bash
# 1. Is the bridge up, connected and paired? (no API key needed)
curl -s http://127.0.0.1:8180/api/health
#   connected        true/false; the endpoint returns HTTP 503 while disconnected
#   needs_pairing    true = the session is gone and a QR / pairing code is required
#   disconnected_for how long the bridge has been offline
#   reconnect_errs   consecutive failed reconnect attempts

# 2. Are the containers running, and how often have they restarted?
docker-compose ps
docker inspect -f '{{.Name}} restarts={{.RestartCount}} oom={{.State.OOMKilled}} exit={{.State.ExitCode}}' \
  $(docker-compose ps -q)

# 3. Recent errors and warnings from the bridge (✗ = error, ⚠ = warning)
docker-compose logs --tail=200 whatsapp-bridge | grep -E '✗|⚠|ERROR|WARN|WATCHDOG|antiban'

# 4. Connection details with the API key (connection state, JID)
make status
```

| `/api/health` says | Meaning | Go to |
|---|---|---|
| `connected: true` | Bridge is fine; the problem is elsewhere | [Sending Errors](#sending-errors), [MCP Server Errors](#mcp-server-errors) |
| `connected: false`, `needs_pairing: false` | Network or protocol problem; the session still exists | [Connection Errors](#connection-errors) |
| `needs_pairing: true` | Session is gone | [Device Logged Out](#device-logged-out--needs_pairing-true) |
| No response at all | Bridge not running or restarting | [Container Keeps Restarting](#container-keeps-restarting) |

---

## Connection Errors

### Error: "Client outdated (405)"

**Symptom:** The bridge never connects and no QR code appears. Logs show `Client outdated (405) connect failure`.

**Cause:** WhatsApp rejects clients whose protocol version is too old. The version comes from the `whatsmeow` dependency, and WhatsApp raises the minimum every few months, so a bridge that worked last month can suddenly start failing.

**Solution:** Update to the latest version of this project, which keeps whatsmeow current, and rebuild:

```bash
git pull
docker-compose up -d --build whatsapp-bridge
```

**Verify:** `docker-compose logs -f whatsapp-bridge` shows `✓ Connected to WhatsApp!`, or a QR code if the device isn't paired yet.

### Websocket `1006` / `EOF` on Connect

**Symptom:** Logs show `websocket: close 1006 (abnormal closure)`, `EOF`, or repeated `AutoReconnect: attempt N (...)` lines with a network error.

**Cause:** One of these:
1. The client is outdated. WhatsApp sometimes closes the socket instead of returning a clean 405. Treat it as [405](#error-client-outdated-405) first.
2. The network blocks or interrupts the connection (firewall, proxy, VPN, captive portal, or DNS failing inside the container). The compose file pins DNS to `8.8.8.8` / `8.8.4.4`, so a network that blocks public DNS also breaks the bridge.

**Solution:**
1. Update to the latest version as described under [405](#error-client-outdated-405).
2. Check that the container can reach WhatsApp:
   ```bash
   docker-compose exec whatsapp-bridge wget -qO /dev/null --timeout=10 https://web.whatsapp.com && echo reachable
   ```
   If it can't, fix the host network, or change the `dns:` entries in `docker-compose.yaml` to resolvers your network allows.

**Verify:** `/api/health` reports `connected: true` and `reconnect_errs: 0`.

### `401` When Connecting to WhatsApp

**Symptom:** The bridge fails to connect with a `401` / `logged out` connect failure, and `/api/health` shows `needs_pairing: true`.

**Cause:** WhatsApp no longer accepts this device's credentials: it was unlinked, or the session expired.

**Solution:** See [Device Logged Out](#device-logged-out--needs_pairing-true).

> A `401` / `Unauthorized` from the **bridge's REST API** is a different problem: a missing or wrong `API_KEY`. See [API 401](#error-401-unauthorized-from-the-api).

### KeepAlive Timeout

**Symptom:** Repeated `⚠ KeepAlive timeout (errors: N)` warnings. They're sometimes followed by `KeepAlive: N consecutive failures, forcing disconnect+reconnect` or `✓ KeepAlive restored after timeout`.

**Cause:** The WhatsApp server stopped answering keepalive pings. This is usually a brief network drop or the host sleeping.

**What the bridge does automatically:**
- After **3** consecutive keepalive failures, it disconnects and reconnects.
- If it stays disconnected for more than **3 minutes**, the watchdog logs `WATCHDOG: disconnected for ..., exiting to force container restart` and exits. Docker's `restart: unless-stopped` then starts it again.

**Solution:** Occasional timeouts that end in `KeepAlive restored` need no action. If they're constant, check the host's network stability and power or sleep settings. On laptops, sleep is the most common cause.

**Verify:** The timeouts stop, and `/api/health` shows `connected: true`.

### Error: "AutoReconnect: 30 consecutive failures, giving up"

**Symptom:** A long run of `AutoReconnect: attempt N` lines ending in `giving up (watchdog will restart)`, and the container restarts.

**Cause:** The bridge couldn't reconnect 30 times in a row. The underlying error is shown in parentheses on each attempt line.

**Solution:** Read the error in the attempt lines and follow the matching entry: [405](#error-client-outdated-405), [1006 / EOF](#websocket-1006--eof-on-connect) or [401](#401-when-connecting-to-whatsapp). The restart itself is intentional.

---

## Session and Pairing

### Device Logged Out / `needs_pairing: true`

**Symptom:** Logs show `✗ Device logged out - credentials wiped, re-pairing required`. `/api/health` reports `needs_pairing: true`, and a QR code appears again after a restart.

**Cause:** WhatsApp revoked the linked device. The usual reasons: it was removed under *Settings → Linked devices* on the phone, the phone was offline for more than 14 days, the companion device was inactive for more than 30 days, or WhatsApp flagged the session. See [Session Reliability](../README.md#session-reliability).

**Solution:** Pair again:

```bash
make pair PHONE=+<country code><number>   # 8-character pairing code, no QR needed
# or open http://127.0.0.1:8090 and scan the QR code
```

**Verify:** `/api/health` shows `needs_pairing: false` and `connected: true`.
**Prevent:** Configure a webhook for the `logged_out` event so you hear about it immediately (see [Session Reliability](../README.md#session-reliability)).

### Error: "Stream replaced"

**Symptom:** The bridge exits with `✗ Stream replaced — another process took this session, exiting`. Two bridges may take turns kicking each other off, which looks like a restart loop.

**Cause:** Two processes are using the **same** WhatsApp session. WhatsApp allows one connection per linked device, so the newer connection replaces the older one. Typical causes:
- `docker-compose up` was run from two copies of the repository that share the same `store/`.
- `go run main.go` was started locally while the container is still running.
- An old container from a previous setup is still running.

**Solution:** Keep exactly one bridge per session:

```bash
docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}' | grep -i whatsapp
# stop every bridge except the one you intend to keep
docker stop <container-name>
```

Stop any locally running `go run` / `whatsapp-bridge` process too.

**Verify:** The bridge stays connected, and the log shows no new `Stream replaced` lines.

### QR Code Not Showing

**Symptom:** No QR code appears in the logs or the web UI.

**Cause and fix:**

| Cause | How to tell | Solution |
|---|---|---|
| Already paired | `/api/health` shows `needs_pairing: false` | Nothing to do: the session is reused from `store/whatsapp.db` |
| Client outdated | `405` or `1006` in the logs | [Update to the latest version](#error-client-outdated-405): `git pull`, then `docker-compose up -d --build whatsapp-bridge` |
| Terminal QR unreadable | The QR code wraps or looks distorted | Widen the terminal, use the web UI at `http://127.0.0.1:8090`, or use `make pair PHONE=...` |
| Pairing attempt timed out | A pairing code expired (codes are valid for 160 s) | `make pair-reset`, then try again |

---

## Sending Errors

### Error: "463" When Sending

**Symptom:** A send fails and the error contains `463`. The log may also show `Could not resolve LID <id>@lid to a phone JID`.

**Cause:**
1. **LID addressing.** WhatsApp now gives many one-to-one chats a LID address (`<id>@lid`), and the server refuses sends addressed directly to a LID. The bridge maps the LID back to the phone JID automatically, but only when it already knows the mapping. Mappings are learned while receiving messages, so a contact who has never messaged this device may not have one yet.
2. **Account restriction.** whatsmeow users also report `463` when WhatsApp restricts an account after sending patterns that look automated.

**Solution:**
1. Send to the phone JID instead: `<country code><number>@s.whatsapp.net` (digits only, no `+`).
2. If phone-JID sends also fail with `463`, the account is probably restricted. Stop sending, wait at least a day, and reduce volume. Enabling [anti-ban protection](#anti-ban-refused-the-send) helps prevent a repeat.

### Anti-Ban Refused the Send

**Symptom:** A send fails with one of:
- `antiban blocked send: antiban: daily warm-up limit reached`
- `antiban blocked send: antiban: health monitor paused sends (risk score too high)`

**Cause:** The optional anti-ban layer refused the send to protect the account. It's **off by default** and is enabled with `ANTIBAN_ENABLED=true`.

- **Warm-up limit:** For the first `ANTIBAN_WARMUP_DAYS` (default 7) after enabling, sends per day are capped. The cap starts at `ANTIBAN_WARMUP_START_LIMIT` (default 20) and rises each day, up to 680 on the last warm-up day. After the warm-up period there's no daily cap. Daily counts are stored in `store/antiban_warmup.json`.
- **Health pause:** Disconnects, keepalive timeouts, stream errors and failed sends raise a risk score. Sends pause when the score reaches `ANTIBAN_RISK_PAUSE_THRESHOLD` (default 70). They resume when it drops to 30. The score decays by 3 points every 5 minutes.

**Solution:** Wait. These refusals are intentional. Don't work around them by raising limits on a number you care about.

- Warm-up limit: sending resumes the next day.
- Health pause: fix whatever is raising the score (usually an unstable connection, see [Connection Errors](#connection-errors)), then let the score decay.

### Recipient Blocked by the Allowlist

**Symptom:** A send fails with `recipient ... is blocked by WHATSAPP_ALLOWLIST_JIDS safety gate`.

**Cause:** `WHATSAPP_ALLOWLIST_JIDS` is set, and the recipient isn't on the list.

**Solution:** Add the recipient (a phone number or JID, comma-separated) to `WHATSAPP_ALLOWLIST_JIDS`, then recreate the bridge with `docker-compose up -d whatsapp-bridge`. Or unset the variable to allow all recipients.

### Error: "401 Unauthorized" from the API

**Symptom:** Calls to the bridge REST API return `Unauthorized`. In the MCP server this shows up as a `BridgeError` on every send or read.

**Cause:** The `X-API-Key` header is missing or doesn't match the bridge's `API_KEY`. In Docker, both services read `API_KEY` from `.env`, so a mismatch usually means one container was started before `.env` changed.

**Solution:** Make sure `.env` contains the key, then recreate both containers so they pick it up:

```bash
docker-compose up -d --force-recreate whatsapp-bridge whatsapp-mcp
```

When running the MCP server outside Docker, export the same key as `API_KEY` (or `WHATSAPP_API_KEY`).

**Verify:** `make status` returns connection details instead of an error.

### Error: "429 Rate limit exceeded" from the API

**Symptom:** Bridge API calls return `429 Rate limit exceeded`.

**Cause:** The bridge API's own limit of **100 requests per minute per client IP** was hit. This limit comes from the bridge, not WhatsApp. It usually means a script or agent loop is polling too fast.

**Solution:** Slow the caller down (poll less often, or use [webhooks](./WEBHOOK.md) instead of polling). The window resets after a minute.

### Message Sent, but Only One Grey Tick

See [Messages Not Delivering](../README.md#messages-not-delivering) in the README. If the recipient isn't in your contacts and has never chatted with this number, also see [463](#error-463-when-sending): WhatsApp is stricter about first messages to unknown numbers.

---

## Database Errors

The bridge keeps two SQLite databases in `store/` (bind-mounted from the host):

| File | Contents | If it's lost or corrupted |
|---|---|---|
| `store/whatsapp.db` | Session and encryption keys (whatsmeow) | Device must be **re-paired** |
| `store/messages.db` | Chats, messages and metadata | Message history is lost; it's only re-sent by WhatsApp when the device is linked again |

Both databases run in WAL mode, so `-wal` and `-shm` files next to them are normal. Back up all three files together, while the bridge is stopped.

### Error: "attempt to write a readonly database"

**Symptom:** The bridge fails with `attempt to write a readonly database` or `unable to open database file`.

**Cause:** The container user can't write to `store/`. The bridge runs as the non-root `appuser` (UID/GID 1000 by default). Its entrypoint tries to `chown` the store at startup, but that can fail on some hosts, for example rootless Docker, SELinux, or filesystems that ignore ownership.

**Solution:**
- **Linux:** build with your own UID/GID so the container user matches the folder's owner. Put the numbers from `id -u` and `id -g` in `.env`, which Compose reads (`UID` is read-only in bash, so it can't be set on the command line):
  ```bash
  # .env
  UID=1001
  GID=1001
  ```
  ```bash
  docker-compose up -d --build whatsapp-bridge
  ```
- **SELinux** (Fedora, RHEL): label the bind mount by changing the volume to `./store:/app/whatsapp-bridge/store:Z`.
- Check the folder's owner and permissions with `ls -ln store/`.

### Error: "database is locked"

**Symptom:** Bridge or MCP logs show `database is locked`.

**Cause:** Another process held a write lock for longer than the 5-second busy timeout. Common culprits:
- A second bridge on the same `store/` (see [Stream Replaced](#error-stream-replaced)).
- An open `sqlite3` shell or DB browser holding a write transaction on `messages.db`.
- `store/` on a network share or synced folder (NFS, SMB, Dropbox and similar). SQLite's WAL mode needs a local filesystem.

**Solution:** Close other writers, make sure only one bridge runs, and keep `store/` on a local disk.

### Error: "database disk image is malformed"

**Symptom:** Queries or startup fail with `database disk image is malformed`.

**Cause:** The database file is corrupted, usually after a crash during a write, a full disk, or copying the file while the bridge was running.

**Solution:**

```bash
docker-compose stop whatsapp-bridge
cp -a store store.bak-$(date +%Y%m%d-%H%M)        # keep a copy before touching anything
sqlite3 store/messages.db "PRAGMA integrity_check;"
```

- **`messages.db` is corrupted:** restore it from a backup if you have one. Otherwise try `sqlite3 store/messages.db ".recover" | sqlite3 store/messages.recovered.db`, check the result, and swap it in. As a last resort, move the file aside; the bridge creates a new, empty one on start.
- **`whatsapp.db` is corrupted:** restore it from a backup, or delete it and [pair again](#device-logged-out--needs_pairing-true).

**Verify:** `PRAGMA integrity_check;` returns `ok`, and the bridge starts normally.

---

## MCP Server Errors

### Error: "messages.db not found"

**Symptom:** The MCP server refuses to start with `WhatsApp MCP: messages.db not found at <path>`.

**Cause:** The MCP server reads the bridge's `messages.db` directly, and it can't find the file. Either the bridge hasn't run yet (the file is created on its first start), or the store isn't mounted where the MCP server looks. It searches `WA_STORE_PATH`, then `/app/store` (Docker), then `whatsapp-bridge/store`, then `store/`.

**Solution:** Start the bridge first. If the path is still wrong, point the MCP server at the store explicitly with `WA_STORE_PATH=/path/to/store`.

### Error: "BridgeError" on Every Tool Call

**Symptom:** Every MCP tool call fails with `BridgeError: Failed to ...`.

**Cause:** The MCP server can't reach the bridge, or the bridge rejected the request.

**Solution:**
1. Check the bridge with `curl -s http://127.0.0.1:8180/api/health`.
2. Check that `BRIDGE_HOST` points at the bridge. In Docker it's `whatsapp-bridge`; locally, use `localhost` and the right port.
3. If the bridge is healthy, check the API key: see [API 401](#error-401-unauthorized-from-the-api).

### MCP Server Fails to Start (Missing Module)

See [MCP server fails to start](../README.md#mcp-server-fails-to-start-missing-module) in the README: run `make sync-venv`.

---

## Operational Issues

### Container Keeps Restarting

Find the reason in the last log lines before each restart:

```bash
docker-compose logs --tail=50 whatsapp-bridge
docker inspect -f 'restarts={{.RestartCount}} oom={{.State.OOMKilled}} exit={{.State.ExitCode}}' \
  $(docker-compose ps -q whatsapp-bridge)
```

| Last log line / state | Cause | Go to |
|---|---|---|
| `✗ Stream replaced ...` | Two bridges on one session | [Stream Replaced](#error-stream-replaced) |
| `WATCHDOG: disconnected for ...` | Couldn't reconnect within 3 minutes | [Connection Errors](#connection-errors) |
| `AutoReconnect: 30 consecutive failures` | Reconnect circuit breaker | [AutoReconnect](#error-autoreconnect-30-consecutive-failures-giving-up) |
| `SECURITY: API_KEY environment variable is required` | `API_KEY` missing | Set it in `.env` (see `.env.example`) |
| `Failed to initialize message store` | `store/` not writable or corrupted | [Database Errors](#database-errors) |
| `oom=true` | Hit the memory limit | [High Memory Usage](#high-memory-usage--oom-killed) |

If `docker-compose up` itself fails with `API_KEY is required - see .env.example`, no container was started: create `.env` from `.env.example` and set `API_KEY`.

### High Memory Usage / OOM Killed

**Symptom:** `docker inspect` shows `OOMKilled=true`, or the bridge restarts during the first history sync.

**Cause:** `docker-compose.yaml` limits the bridge to **256 MB**. The first history sync after pairing can be large: by default it covers up to 365 days and 5000 MB (`HISTORY_SYNC_DAYS_LIMIT`, `HISTORY_SYNC_SIZE_MB`).

**Solution:** Do either of these:
- **Before pairing**, request less history, for example `HISTORY_SYNC_DAYS_LIMIT=90` and `HISTORY_SYNC_SIZE_MB=1000`. These settings only take effect when a new device is linked.
- Raise the limit under `deploy.resources.limits.memory` for `whatsapp-bridge`, for example to `512M`.

**Verify:** `docker stats --no-stream` shows memory below the limit once the sync logs `[SYNC] ✓ Completed`.

---

## Questions?

Found an error that isn't listed here? [Open an issue](https://github.com/FelixIsaac/whatsapp-mcp-extended/issues) with the log lines, your OS and your Docker version, or send a PR adding it to this guide. Recent bridge logs are the most useful thing to include, once you have [looked through them](#before-you-post-a-log):

```bash
docker-compose logs whatsapp-bridge --tail=50
```

### Before You Post a Log

Issues are public. Read the lines first and take out anything a stranger shouldn't see.

**Lines written by v0.4.0 or earlier contain private data:**

- **Bridge:** the text and captions of messages from a history sync, with sender and chat; names of contacts, groups and files; full phone numbers and chat ids; webhook URLs and trigger words; and your `API_KEY`, in the `curl` line at startup.
- **MCP server in Docker:** everything your AI client read from WhatsApp. This log ran at debug level by default.

**Updating doesn't clean old lines.** Docker keeps a container's log until the container is made again, and `docker-compose restart` doesn't do that. This updates and starts with empty logs; your messages and the pairing stay:

```bash
git pull
docker-compose up -d --build --force-recreate
```

To check a log you saved or posted, put its text in a file and list the lines that look private:

```bash
grep -nE 'Message content:|Stored message:|chunk:|Received JSON|Using (contact|group) name:|Using existing chat name for .*: |Renamed chat .* to |auto-download: .*store/|, (Name|value)=|Webhook .* to https?://|X-API-Key: [^$]|[0-9]{10,}' saved-log.txt
```

This finds the known kinds of lines. An empty answer is a good sign but no proof, so still read the log.

**Newer lines** leave out message text, names and file names, and shorten phone numbers and chat ids to the last four digits (`…1234@s.whatsapp.net`). They still contain message ids, times, IP addresses, the host names of your webhooks and, while you pair, the QR or pairing code.

**Already posted an old log?** Editing the issue isn't enough, because anyone can open its edit history. Also [delete the old version from that history](https://docs.github.com/en/communities/moderating-comments-and-conversations/tracking-changes-in-a-comment). Copies that people already read or got by email can't be taken back, so also replace what was in it: set a new `API_KEY` in `.env` and run `docker-compose up -d --force-recreate`, and get a new URL for any webhook whose URL works like a password.
