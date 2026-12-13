# Changelog

## Unreleased

- Suggestions from chat messages: an AI model (Hetzner Inference API by default) reads a chat once it has been quiet for 2 minutes and suggests appointments and tasks. They wait in the web UI, editable, until approved or rejected; approved tasks get a free slot and are marked flexible (`X-COACH-FLEXIBLE:TRUE`). Message text is deleted after 7 days. Errors carry `E-MSG-…` codes.
- Signal as the first source: the server reads a signal-cli daemon's socket (`SIGNAL_SOCKET`), including group chats and what the user sends from the phone. The web UI shows the connection, the last message and the last error (`E-SIGNAL-…`). WhatsApp comes next.
- Signal notify group (`SIGNAL_NOTIFY_GROUP`, e.g. `Kalender`): new suggestions and event alarms are posted there; 👍 or "ja" approves a suggestion, 👎 or "nein" rejects it, and the server confirms or answers with an error code.
- Email as a source: Inbox and Sent of an IMAP server (`MAIL_IMAP`, e.g. Proton Mail Bridge), checked every minute without marking anything read; one chat per thread, quotes left out; from newsletters and shop mail only bought or booked items are suggested. Status and errors (`E-MAIL-…`) are shown like Signal's.
- `POST /~/api/mail/catch-up?days=N` reads the email of the last N days once, for a start with mail from before email was set up (N from 1 to 92).
- Work email (`WORK_EMAIL`, `MAIL_SMTP`): appointments overlapping work hours (Mon–Fri 09–17, Austrian holidays, 24 Dec and bridge days off) are mailed to the work address as calendar invitations with an `.ics` file; moves send updates, deletions cancellations. Suggestions in the Kernzeit (10–14) are flagged on the page and in Signal. Errors: `E-WORK-…`.
- No suggestions for events already in the calendar (same start, overlapping title), and none from mail the user sends to the work address (Proton's Sent copies of the work invitations had come back as suggestions).

- Web Push notifications for event alarms, per device, including iPhone/iPad home-screen apps. Each device shows when it last got a notification, whether it was shown, or the error (`E-PUSH-…`); test buttons send to one or all devices.
- `POST /~/api/notify` sends a notification (title, body, url) to all devices of the authenticated user and reports the per-device result.

- Web UI at `/~/` (server-rendered, htmx 4): list (grouped by day), add and delete the events of the default calendar; refreshes within 10 s when a CalDAV client changes the calendar. Errors carry `E-UI-…` codes.
- Storage moved from one `.ics` file per event to a local Turso database (`DATA_DIR/caldav.db`).
- Faster ctag polls (~15×) and calendar listings (~2×); event data is only loaded when requested.
- Writes are now durable (fsync on commit).
- Storage errors carry stable codes (`E-DB-…`) in both the log line and the HTTP response.
