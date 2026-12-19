# go-textnow-api

Standalone, zero-dependency Go REST API and client for TextNow web-messenger SMS (outbound + inbound text only, no voice/calls).

Compiles to a single native binary (`textnow-api.exe`) with no browser or external packages required.

## Structure

```
go-textnow-api/
├── go.mod
├── cmd/textnow-api/main.go        # CLI entrypoint, config/cookie loader, graceful HTTP server
├── internal/auth/login.go         # Interactive browser sign-in (Chrome/Edge/Brave + CDP)
├── internal/auth/ws.go            # Zero-dependency RFC 6455 WebSocket client for localhost CDP
├── internal/textnow/client.go     # Thread-safe TextNow SMS client
├── internal/textnow/client_test.go
├── internal/watcher/watcher.go    # Continuous background inbound SMS scanner + SSE/webhook broadcaster
└── internal/server/server.go      # net/http JSON REST API + SSE stream
```

## Quick Start (Sign In & Run)

```powershell
cd go-textnow-api
go build -o textnow-api.exe ./cmd/textnow-api
.\textnow-api.exe
```

If no saved session cookie is found, `textnow-api.exe` automatically pops open a fresh Chrome/Edge/Brave window to `https://www.textnow.com/login`. Sign in normally — as soon as TextNow authenticates you, it saves `textnow-auth-cookie.txt`, closes the browser window, and starts the API server.

You can also sign in explicitly at any time (e.g. to switch accounts or refresh an expired session):

```powershell
# Sign in and save textnow-auth-cookie.txt
.\textnow-api.exe login

# Sign in and immediately start the API server
.\textnow-api.exe -login
```

*(Override the browser binary with `-browser <path>` or `TEXTNOW_BROWSER`.)*

### Configuration

Listen address resolution:
1. `-addr 127.0.0.1:8737`
2. `HOST` / `PORT` environment variables
3. `server-config.json` (`{ "host": "127.0.0.1", "port": 8737 }`)
4. Default: `127.0.0.1:8737`

Cookie resolution:
1. `TEXTNOW_COOKIE` environment variable
2. `server-config.json` (`{ "cookie": "..." }` or `{ "cookieFile": "..." }`)
3. `-cookie-file <path>` flag or `TEXTNOW_COOKIE_FILE` environment variable
4. `textnow-auth-cookie.txt` (or `textnow-cookie.txt`) in the current directory, executable directory, or parent folder (`..\textnow-auth-cookie.txt`)

## Continuous Inbound Scanner

By default, `textnow-api.exe` scans non-stop every **5 seconds** for new incoming SMS (`message_direction: 1`) and:
- Logs each incoming message live to the console (`[INBOUND SMS] id=... from=... msg="..."`)
- Streams them in real time over **SSE** at `GET /events`
- Keeps the latest 100 inbound messages at `GET /incoming`
- Optionally forwards each incoming message as a JSON `POST` to `-webhook <url>` (or `TEXTNOW_WEBHOOK_URL`)

Change the interval with `-poll-interval 3s` (or `POLL_INTERVAL=3s`, or `-poll-interval 0` to disable).

## Endpoints

```
GET  /                                          -> API help
GET  /health                                    -> { "ok": true, "username": "..." }
GET  /contacts?page_size=50&start=              -> contacts
GET  /groups                                    -> conversation groups
GET  /history?contact=+15551234567&size=30      -> conversation history
GET  /inbox?since=0                             -> poll new messages (direction=future)
GET  /incoming                                  -> recent inbound SMS captured by background scanner
GET  /events                                    -> live Server-Sent Events (SSE) stream of incoming SMS
POST /send   {"to":"+15551234567","message":"hi","fromName":"Me"}
POST /read   {"contact":"+15551234567","latestMessageId":12345678900}
```
