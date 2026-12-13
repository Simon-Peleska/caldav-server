# caldav-server

A very small CalDAV server. Calendars and events live in a local [Turso](https://github.com/tursodatabase/turso) database (SQLite-compatible, in-process).

- Build: `go build` (or `nix build`)
- Run: `ADDR=127.0.0.1:5232 DATA_DIR=./data ./caldav`
- Test: `go test -race ./...` (~1.5 s); hot-path benchmarks: `go test -run x -bench . ./...`
- Data: `DATA_DIR/caldav.db` (plus its `-wal` file). A calendar named `calendar` is created per user.
- The Turso driver extracts its native library into `$TURSO_GO_CACHE_DIR` (default: the user cache dir, e.g. `~/.cache/turso-go`). That directory must be writable — set `TURSO_GO_CACHE_DIR` for services without a home directory.
- Auth: none built in. Run it on loopback behind a reverse proxy that does auth and sets `X-Remote-User`.
- Web UI: open the server root in a browser (it redirects to `/~/`). Lists, adds and deletes the events of the `calendar` calendar (other calendars are CalDAV-only); the list refreshes within 10 s when a client changes the calendar.
- Suggestions from chat messages (one user per server): an AI model reads Signal chats and email threads and suggests appointments and tasks; approved ones go into `calendar`. WhatsApp is not built yet. Settings:
  - `MSG_USER`: the user whose chats are read; unset turns the feature off.
  - `SIGNAL_SOCKET`: the JSON-RPC socket of a signal-cli daemon linked to the user's Signal account, e.g. `signal-cli -a +43… daemon --socket /run/signal-cli/socket --ignore-attachments --ignore-stories`. Link it once with `signal-cli link -n caldav` (scan the QR with Signal → Settings → Linked devices). Whoever else uses the account (sending notifications, say) has to go through the same daemon, as signal-cli allows one process per account. The socket's permissions are the access control: anyone who can open it can read and send messages.
  - `SIGNAL_NOTIFY_GROUP` (needs `SIGNAL_SOCKET`): name of a Signal group the linked account is in, e.g. `Kalender`. Every new suggestion and every event alarm of `MSG_USER` is posted there, and nowhere else: without it the server sends no alarms; react 👍 to a suggestion (or reply to it with "ja") to add it with its proposed time, 👎 (or "nein") to drop it. Only the user's own reactions and replies count, not other members'. The group's messages are not read for suggestions.
  - `MAIL_IMAP` (`host:port`), `MAIL_USER`, `MAIL_PASSWORD`: an IMAP server with STARTTLS whose Inbox and Sent are checked every minute. For Proton Mail that is Proton Mail Bridge (`protonmail-bridge --noninteractive`, IMAP on `127.0.0.1:1143`); user and password are the ones Bridge's `info` shows, not the Proton ones. The certificate is only checked for non-loopback hosts, since Bridge's is self-signed. Only mail arriving after the first check is read; to start with the mail of the last days, call `curl -u user:pass -X POST 'https://host/~/api/mail/catch-up?days=14'` once (answers 202 right away; the log shows how it went).
  - `WORK_EMAIL`, `MAIL_SMTP` (`host:port`, for Bridge `127.0.0.1:1025`; also needs `MAIL_USER` and `MAIL_PASSWORD`): every timed, non-repeating appointment in `MSG_USER`'s `calendar` (not tasks the server placed, nor free or cancelled ones) that overlaps work hours (Mon–Fri 09:00–17:00, except Austrian public holidays, 24 December and bridge days) is mailed to `WORK_EMAIL` as a calendar invitation with an `.ics` attachment, from `MAIL_USER`. Moving it sends an update, deleting it or moving it out of work hours a cancellation. Suggestions inside the Kernzeit (10:00–14:00) say so on the page and in Signal.
  - `INFERENCE_TOKEN_FILE`: file holding the API token (required with `MSG_USER`).
  - `INFERENCE_URL` (default `https://inference.hetzner.com/v1`, any OpenAI-compatible API), `INFERENCE_MODEL` (default `zai-org/GLM-5.3-Flash`; `Aleph-Alpha/Kolibri-1` is made for German).
  - `MSG_MIN_CONFIDENCE` (default `0.7`), `TASK_HOURS` (default `09:00-21:00`, where tasks get placed).
- Not implemented: sync-collection, time-range filtering (all objects are returned), PROPPATCH (refused).
