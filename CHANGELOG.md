# Changelog

## Unreleased

- The web UI moved from `/~/` to the root (`/`, `/events`, …); old `/~/` links no longer work (re-add home-screen apps, Shortcuts must call `/api/signal`). CalDAV stays at `/<user>/`, so calendar apps can use their own host name (`caldav.…`) and the browser `cal.…`. `/api/signal` and `/api/mail/catch-up` lost the `/~` too. User names `events`, `event`, `months`, `suggestions` and `api` are refused.
- `POST /api/signal` for iOS Shortcuts automations (left/arrived, home/work). Leaving work sets that day's "Arbeit" to end at the leaving time, as a single changed occurrence of the series, and says so in the Signal group. Signals are stored; repeats within 10 minutes are ignored. Errors carry `E-COACH-…` codes.
- The day, week and month grids show single changed or cancelled occurrences of a repeating event (RECURRENCE-ID) at their new time instead of the original one.
- Sidebar with a mini calendar: ☰ opens a column of months (with week numbers) that loads more as you scroll either way. Clicking a day opens the current view there; today and the shown days are marked. Scrolling stops on a month heading, and days are separate circles. A click beside it closes it; the scrollbar is hidden. Closed by default; on a computer it remembers being open, on a phone it covers the page.
- The web UI no longer lists healthy Signal and email connections; a line only appears while a source is down or has had an error since it last connected.
- Phone layout: the header takes two rows (view tabs and "New event", then Today/‹/› and the title), the month fits the screen with titles only, the event dialog's and suggestions' date and time fields no longer overflow on iOS, and tapping a field no longer zooms the page. The dialog no longer focuses the title on touch screens, so the keyboard doesn't pop up and scroll the heading away.
- Double-clicking a free spot in the day or week grid opens the add dialog at that half hour; in the all-day row or a month cell it opens an all-day event on that day.
- Event dialog in the web UI: clicking or tapping an event (or Enter on it) opens it for editing or deleting; "New event" uses the same dialog. Location field, all-day checkbox, end date for multi-day events, and repeats (daily, weekly on chosen days, monthly, yearly; every N; until a date or N times). Edits keep alarms, notes and repeat rules the dialog can't show, and refuse with E-UI-EDIT-CONFLICT if a client changed the event meanwhile. The list's ✕ delete button is gone.
- Day, week and month views in the web UI, next to the list: an hour grid for the day and the week (overlaps side by side, a line for now), a month of day cells with "+N more", Today/‹/› to move. They show repeating events on every day they fall on, e.g. the work schedule. Phones open on the day, everything else on the week; the list is one of the tabs and flows into columns on wide screens. The grids fill the window; the add form opens as a popup ("New event");
- Suggestions from chat messages: an AI model (Hetzner Inference API by default) reads a chat once it has been quiet for 2 minutes and suggests appointments and tasks. They wait in the web UI, editable, until approved or rejected; approved tasks get a free slot and are marked flexible (`X-COACH-FLEXIBLE:TRUE`). Message text is deleted after 7 days. Errors carry `E-MSG-…` codes.
- Signal as the first source: the server reads a signal-cli daemon's socket (`SIGNAL_SOCKET`), including group chats and what the user sends from the phone. The web UI shows the connection, the last message and the last error (`E-SIGNAL-…`). WhatsApp comes next.
- Signal notify group (`SIGNAL_NOTIFY_GROUP`, e.g. `Kalender`): new suggestions and event alarms are posted there; 👍 or "ja" approves a suggestion, 👎 or "nein" rejects it, and the server confirms or answers with an error code.
- Email as a source: Inbox and Sent of an IMAP server (`MAIL_IMAP`, e.g. Proton Mail Bridge), checked every minute without marking anything read; one chat per thread, quotes left out; from newsletters and shop mail only bought or booked items are suggested. Status and errors (`E-MAIL-…`) are shown like Signal's.
- `POST /~/api/mail/catch-up?days=N` reads the email of the last N days once, for a start with mail from before email was set up (N from 1 to 92).
- Work email (`WORK_EMAIL`, `MAIL_SMTP`): appointments overlapping work hours (Mon–Fri 09–17, Austrian holidays, 24 Dec and bridge days off) are mailed to the work address as calendar invitations with an `.ics` file; moves send updates, deletions cancellations. Suggestions in the Kernzeit (10–14) are flagged on the page and in Signal. Errors: `E-WORK-…`.
- Web Push is gone, including `POST /~/api/notify`: alarms and suggestions go only to the Signal notify group, and only for `MSG_USER`.
- No suggestions for events already in the calendar (same start, overlapping title), and none from mail the user sends to the work address (Proton's Sent copies of the work invitations had come back as suggestions).


- Web UI at `/~/` (server-rendered, htmx 4): list (grouped by day), add and delete the events of the default calendar; refreshes within 10 s when a CalDAV client changes the calendar. Errors carry `E-UI-…` codes.
- Storage moved from one `.ics` file per event to a local Turso database (`DATA_DIR/caldav.db`).
- Faster ctag polls (~15×) and calendar listings (~2×); event data is only loaded when requested.
- Writes are now durable (fsync on commit).
- Storage errors carry stable codes (`E-DB-…`) in both the log line and the HTTP response.
