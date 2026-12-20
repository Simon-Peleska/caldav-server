# Architecture

One HTTP handler, one Turso database file. `main.go` is the CalDAV server, `ui.go` the web UI, `alarms.go` event alarms, `messages.go` suggestions from chat messages.

## Web UI

Server-rendered `html/template` pages at the root, next to CalDAV's `/<user>/` paths: `GET /` and the paths whose first segment is in `uiRoots` (`events`, `event`, `months`, `suggestions`, `api`, …) are the UI, everything else is CalDAV, and those segments are refused as user names. So one process serves both host names, `caldav.` for calendar apps and `cal.` for the browser, without knowing about them. The UI used to be under `/~/`; those URLs answer 308 to the same path without it (installed home-screen apps start at `/~/`). Pages are made interactive with htmx 4, which is vendored and embedded (`htmx-4.0.1.min.js`). Same auth as CalDAV: the proxy's `X-Remote-User`. It shows only the default `calendar` (`uiCal`); other calendars stay CalDAV-only, since one is all the UI needs.

- Forms post with htmx; the handler writes the event (same transaction + `bumpCtag` as PUT) and returns the re-rendered `#events` section.
- Live updates without websockets: `#events` polls every 10 s with the ctag it was rendered from. The server answers 204 (htmx doesn't swap) if the ctag is unchanged, so an idle tab costs one point lookup per 10 s.
- Errors: `uiError` logs the code and returns it with `HX-Retarget: #error`, so htmx shows it in the error box whatever element made the request. Add, edit and delete responses clear the box with an out-of-band swap; polls don't, so a background sync can't wipe an error the user is reading.
- CSRF: basic-auth credentials ride along on cross-site requests, so every UI request goes through `http.CrossOriginProtection` (Sec-Fetch-Site / Origin).
- Event dialog (`eventform.go`): one `<dialog id="event">` whose body is loaded by `GET /event` (empty for "New event", prefilled with `?name=`, or starting at `?at=2006-01-02T15:04` / all day on `?at=2006-01-02`, which a double click on the grid sends; the script works out the half hour from where the click hit the column). It posts to `POST /events` (add) or `PUT /events?name=` (edit) and closes when the response is not an error. Edits carry the etag the form was rendered from and fail with 409 if a client changed the event since. `rewriteEvent` replaces only the properties the form owns (DTSTAMP, LAST-MODIFIED, DTSTART, DTEND, DURATION, SUMMARY, LOCATION, RRULE, EXDATE, and Apple's map pin when the location changes) in the first VEVENT and keeps every other line, so alarms, notes, VTIMEZONEs and overrides survive. Times are edited in the event's own zone: floating stays floating, a TZID stays that TZID, UTC stays UTC (in the server's zone a weekly rule's weekdays could differ from the ones it repeats on). An RRULE the form can't show (e.g. BYDAY=2TU) is offered as "Custom: …" and kept verbatim unless the user picks another repeat, except that its UNTIL is converted when the event switches between all-day and timed. EXDATEs and overrides' RECURRENCE-IDs keep their dates but take the start's new time of day and type, so a moved start time still skips them; moving the start by days isn't followed, since with BYDAY rules the occurrences don't move with it. Tasks (VTODO) can't be opened in the dialog. Visibility of the time, repeat and weekday fields is pure CSS (`:has`), no script.
- Event display parses only SUMMARY / DTSTART / DTEND / DUE of the first VEVENT or VTODO (the dialog also reads LOCATION and RRULE). Times are shown as written in the event, with their TZID, since the server doesn't know the viewer's zone. The list doesn't expand recurrences: a repeating event is listed once, never counted as past, under its first date if that is still ahead, otherwise in a "Repeating" group after the dated events. `DURATION` counts as the end when there is no DTEND, and completed tasks are listed like open ones. Events added in the UI use floating local times (or all-day dates).
- Views: day, week, month and list, chosen by `view` and `date` in the page URL (`uiView`, `grid.go`). A page URL without `view` gets the day on phones (User-Agent contains `Mobi`) and the week everywhere else (`defaultMode`); every link and every request the section makes names its view, so only that first load depends on the device. A section request without `view` (a tab opened before the views existed) gets the list. The section carries the view into every request it makes (poll, dialog, add, edit, delete); approving a suggestion has its own URL, so it reads the page's view from htmx's `HX-Current-URL`. Moving between days, weeks or months is a plain link that loads the page, which keeps the dialog's URLs right without any client state.
- Sidebar (`sidebar.go`): an `<aside>` left of the page with mini months. The page renders twelve, from three months before the shown date; when the column is scrolled within two screen heights of either end, the script fetches six more from `GET /months?from=2006-01` (carrying the view, so day links and the "shown" marks match the page) and inserts them. When they go on top, the old first month is put back where it was on screen. That is not done by adding the inserted height, because `scroll-snap-type: y mandatory` (every stop lands on a month heading) may already have kept the snapped month in place, and adding the height would move it twice. `overflow-anchor: none` keeps Chrome's own scroll anchoring out of it. Open/closed is a class on `<body>`, set by an inline script before the first paint from `localStorage`, which only wide screens with a mouse (`hover: hover`) write and read: on a phone every page load starts closed, even held sideways (below 40rem it is an overlay). A click outside the sidebar closes it; below 40rem that click does nothing else, and on wider screens a double-click starting with it is ignored, because the page widens under the second click. A failed fetch stops loading at that end until the next page load (`E-UI-MONTHS-FETCH` when the request fails, `E-UI-MONTHS-STATUS` for an error page without our code). It is outside `#events`, so polls don't touch it.
- Layout: every view takes the full window width; the list flows its days into as many columns as fit (CSS `columns`). The grids also take the full height (`pageView.Grid`). The day view is the week grid with one column. The 24 hours stretch to fill the box, at least 3rem each, so a tall window shows no empty space below 24:00. The week scrolls inside its own box with the day heads and the all-day row sticky, opening at 07:00 and keeping its scroll position across polls. The view switcher sits in the page header, outside `#events`, since it only changes with a page load and polls needn't re-render it. Below 40rem (phones) the header's wrappers become `display: contents` so its pieces sit in one two-row grid; the month drops times to fit seven columns; inputs get 16px so iOS doesn't zoom; below 23rem "New event" shrinks to a "+". The event dialog is a `<dialog>`; while it is open the error box moves into it, since the page's box would be hidden behind the backdrop.
- The grids, unlike the list, expand repeating events (`occurrences`): a work week that shows only the series' first day is useless in a grid. Only the common RRULE shapes are followed (FREQ with INTERVAL, COUNT, UNTIL, BYDAY for weekly rules, BYMONTH/BYMONTHDAY when they repeat the start date, WKST when it can't change the result), plus EXDATE; anything else shows just the first start, like the list. Without COUNT, daily and weekly series jump to the view instead of stepping from their start, so an old series costs no more than a new one. All-day occurrences last whole days, not hours, so DST changes don't spill them into the next day. Times are converted to the server's zone, events past midnight are split into one piece per day, and overlapping events share the column's width (`layOut`). Month cells show three entries and "+N more"; it and the day number link to that day.
- Grid cost (`BenchmarkMonthGridSeries`): a month with 100 daily or weekday series since 2015 lays out in 2.5 ms, 3500 entries, mostly time formatting and sorting the entries; expanding the series is 10 %.
- "Past" is decided at render time, and polls only re-render when the ctag changes, so an event that ends while the tab is open stays in the upcoming list until the next change or reload. Good enough for a simple UI.
- Cost (`bench_test.go`, 2000 events): unchanged poll 0.014 ms; full page 23 ms, mostly reading event rows from Turso, then templating (the day-grouped markup put it up from 17 ms) and ICS parsing. The UI write handlers release `server.mu` before re-rendering, so CalDAV writes don't wait on that.

## Event alarms (`alarms.go`)

- `alarmLoop` runs `notifyDue` every 30 s. It reads every event in all calendars of `MSG_USER` (not only the one the UI shows), computes alarm times from VALARM `TRIGGER`s (relative, `RELATED=END`, absolute) or the start (09:00 for all-day events), and posts those that fell due in the last 10 min to the Signal notify group. Without a notify group it does nothing. `alarms_sent` remembers what was sent so a restart doesn't repeat, and is cleaned after 48 h. An alarm is marked before it is sent; if the send certainly didn't happen (signal-cli unreachable, group missing, request refused) the mark is dropped and the next tick tries again, until the 10 min are over. If signal-cli may have posted it (no answer to the `send` call, or an answer we don't understand; `errMaybeSent`) the mark stays: a lost alarm beats one repeated every 30 s. Recurrences are not expanded.
- There was Web Push before the Signal group: VAPID, a device list, a service worker. It went because iOS kept dropping subscriptions and Signal reaches the phone anyway. `alarmSchema` drops its tables. The manifest and icon stay so the page still works as a home-screen app.
- Cost (`bench_test.go`, 2000 events): one alarm scan is ~9 ms every 30 s, mostly reading and parsing the events, the same as a page render.

## Messages (`messages.go`)

What it must do is in `SPECIFICATION.md`. Built: storing messages, the model, suggestions, approval, Signal (`signal.go`) and email (`mail.go`). Not built yet: WhatsApp (`whatsapp.go` via whatsmeow), which only has to call `storeMessage`. It lives in the server so approval can write straight into `objects` and pushes reuse `sendToUser`; a separate program would need its own CalDAV client and a way through the proxy's auth. One user per server (`MSG_USER`); the feature is off when it's unset.

```
 signal-cli daemon --socket ─JSON lines─▶ signal.go ─┐
 IMAP (Proton Mail Bridge) ─every min─▶ mail.go ┤
 whatsmeow (in-process)  ─────────▶ whatsapp.go ┤   (not built)
                                              ▼ storeMessage
                               chat_messages (7 days)
                                              │ msgLoop, every 30 s:
                                              │ chats quiet > 2 min with new messages
                                              ▼
                         Inference API (json_schema) ──▶ checkItem in Go
                                              │
                                              ▼
                     msg_suggestions ──poll──▶ web UI: edit / Approve / Reject
                                              │ approve
                                              ▼
                                   VEVENT in `calendar`
```

### Signal (`signal.go`)

- signal-cli runs as its own daemon, linked to the user's account as a device; the server connects to its Unix socket (`SIGNAL_SOCKET`) and reads JSON-RPC lines. With `--receive-mode on-start` the daemon receives all the time and sends every message to each connection as a `receive` notification, so reading needs no method calls. A Unix socket rather than `--http`: a localhost port would let every local process read and send the user's messages; the socket's group decides who can.
- The daemon is the one process using the account, so other users of the same link (on server-1, `daily-check-notify` sends through the same socket) don't fight over signal-cli's lock.
- `signalMessage` maps an envelope to a `chatMessage`: incoming `dataMessage`, `editMessage` (stored as a new message, "(edited) …"), and `syncMessage.sentMessage` (what the user sent from the phone, `from_me`). Chat = `group:<groupId>` or the other side's UUID; message id = sender UUID + Signal timestamp, so a re-delivery is a duplicate. Envelopes without text (receipts, typing, reactions, pictures alone) are skipped; attachments aren't downloaded.
- Chat names: groups by group name; one-to-one chats by the other side's profile name, which only their own messages carry. The user's messages therefore only name a chat that has no name yet (with the number), never rename one; for groups that means a rename shows once someone else writes.
- `signalLoop` reconnects after 1 s, doubling to 1 min (reset after a connection that lasted a minute). Its status (connected since, last message, last error with code `E-SIGNAL-…`) is in memory and shown under the suggestions, only while it is down or has had an error since it last connected. Connection changes and errors are part of the poll version so the page follows them; the last-message time is not, as a re-render on every chat message would wipe a suggestion the user is editing.
- Notify group (`SIGNAL_NOTIFY_GROUP`): `signalCall` opens a short-lived connection per JSON-RPC call (`listGroups`, then `send` with `notifySelf`, since the group is the user's own and the phone would stay silent for messages from its own account) and waits for the answer with its `id`, skipping the `receive` lines every connection gets. The group is looked up by name on every send rather than cached: sends are rare, and a renamed or re-created group just works. `signal_sent` maps the timestamp of each posted suggestion to its uid; reactions (`reaction.targetSentTimestamp`) and quote replies (`quote.id`) name that timestamp. Rows go after 30 days.
- Replies arrive on the read loop as `syncMessage.sentMessage` with the group's name in `groupInfo`. `handleSignalLine` hands them to `handleReply` on a goroutine, because answering means another socket round trip that must not stall the read loop. Approving without the form takes the times the web page would propose (event times, or `placeTask` for tasks) and goes through the same `approve` as the web UI. Alarms: `notifyDue` treats `MSG_USER` as having a device when the group is set, and posts each alarm after the push.
- Messages that arrive while the server is down are missed: the daemon has already taken them from Signal. `--receive-mode manual` would keep them queued, but then nothing keeps the linked device alive while the server is down, and the deploy-time gap is seconds.

### Email (`mail.go`)

- Plain IMAP polling, once a minute: log in, look at INBOX and Sent, log out. Proton Mail has no IMAP of its own; Proton Mail Bridge decrypts and serves it on loopback. IDLE would be faster, but an appointment by email isn't urgent, and polling has no connection state to babysit. A 5-minute deadline on the connection keeps a hanging server from stopping the loop.
- Read-only: `SELECT` with read-only and `BODY.PEEK[]`, so nothing is marked as read. Only the first 256 KB of each message are fetched (the text comes before attachments; caldav runs with 128 MB of memory).
- `mail_state` holds, per mailbox, UIDVALIDITY and the next UID to read. The first look, or a changed UIDVALIDITY, only notes UIDNEXT. A new UID doesn't mean new mail (mail moved back from the archive, or still coming in from Bridge's first sync), so mail dated more than 7 days back is skipped too. At most the 50 newest per check, so after a long downtime it catches up on those only. A storage error leaves the state alone so the next check retries; a message that can't be parsed is skipped (`E-MAIL-PARSE`) so it can't block the folder.
- `mailMessage`: chat = the thread's root Message-ID (first `References` entry, else `In-Reply-To`, else its own), so a thread from both folders is one chat; id = Message-ID, so a mail in both Inbox and Sent is stored once. Chat name = subject without `Re:`/`Fwd:`/`AW:`/`WG:`. Text = the first text/plain part, else the HTML one with tags stripped; quoted lines (`>`) and everything after an "… wrote:" / "… schrieb …:" / "Original Message" line are cut, since the quoted messages are in the chat already. Mail with `List-Unsubscribe` (newsletters, shops) gets `(mailing list)` after the sender's name, so the stored text and the suggestion's quote stay clean, and the prompt allows only bought, booked or signed-up items from it: ticket shops send their order confirmations through the same list as their ads (a Vivaticket concert ticket was lost while such mail was skipped). It costs a model call per mail, about 2 per day.
- `msgMaxText` (characters per message in the prompt) went from 1000 to 3000 for email; it is shared, but chat messages are rarely that long, so Signal prompts barely grow.
- The status line works like Signal's (`sourceStatus`, shared): connected after a successful login, errors `E-MAIL-CONNECT`, `-LOGIN`, `-SELECT`, `-STATE`, `-FETCH`, `-PARSE`, `-STORE`.
- Catch-up (`POST /api/mail/catch-up?days=N`, at most 92): a second connection, next to the loop's, runs `UID SEARCH SENTSINCE` on both folders, fetches the hits in batches of 50 through the same `fetchMail`, and stores all of them at the end, sorted by date: the model sees a chat in the order it was stored (`received`), so a reply from Sent must not come before the mail it answers, and storing it all at once keeps a thread from reaching the model in two halves. A folder that fails (`E-MAIL-CATCHUP-…`) is skipped like in the minute check, and errors go to the status line prefixed "catch-up:". It leaves `mail_state` alone; the dedup in `storeMessage` makes overlapping with the loop harmless, and only one catch-up runs at a time (`E-MAIL-CATCHUP-RUNNING`). Running it again after 7 days stores the mails again (their text is gone by then) and costs model calls, but no new suggestions. It runs in the background with one 30-minute deadline for the whole run; the log tells the progress. The stored messages get `received` = now, so they are processed and kept 7 days like new ones; suggestions in the past are dropped as always.

### Work email (`work.go`)

- `workLoop` scans `MSG_USER`'s `calendar` every 30 s instead of hooking the write paths, so CalDAV clients, the web UI and approvals are all covered with one piece of code. A scan is one query over the calendar; fine at a personal calendar's size. Other calendars are left out: they may be shared or subscribed ones that aren't the user's absences.
- An event is mailed if it is timed, not repeating (the server doesn't expand RRULE, and the "Arbeit" series itself must not go out), not a placed task (`X-COACH-FLEXIBLE`: a private to-do the coach moves around), not free or cancelled, not over, and overlaps 09:00–17:00 on a workday (`touchesWorkday`).
- `work_mail` remembers, per object, a hash of title, place and times plus the iTIP `SEQUENCE` sent. A changed hash sends a `METHOD:REQUEST` with the next sequence; a sent row whose event is gone, out of work hours or moved into the past sends a `METHOD:CANCEL` and keeps the row with an empty hash, so an entry that comes back continues the sequence (work calendars ignore a lower one). Rows go a year after their end. The UID is a hash of user and object (not the event's own UID, which the work side has no business seeing and which could clash), so the work calendar updates the same entry.
- The mail is `multipart/mixed(multipart/alternative(text, text/calendar; method=…), invite.ics)`: Outlook only takes the calendar part as an invitation when it is an alternative to the text. Plain `net/smtp` with STARTTLS to Bridge; its certificate is self-signed, so verification is skipped for loopback hosts only, like IMAP.
- Every failure (`E-WORK-SMTP-…`, `E-WORK-EVENTS-…`/`E-WORK-SENT-…` for the database) stops the pass, shows in the "Work email" status line, and pauses sending for 5 minutes; the next pass retries what wasn't sent, soonest first. A pass without errors marks it connected again.
- `holiday` computes Austria's holidays (fixed dates plus Easter Monday, Ascension, Whit Monday, Corpus Christi from `easter`), and `workday` adds weekends and bridge days. The "Arbeit" series in the calendar has the same days as EXDATEs, generated once; the two have to agree.
- `mailMessage` skips all mail from the user to `WORK_EMAIL` (our invitations, back through Sent) and `method=REPLY` mail from it (the work calendar's answers), so they don't reach the model. It can't look for the calendar part in the user's own mail: Proton's Sent copy is flat, with the `.ics` as an attachment and no `method`. Real invitations from work are still read.

### Data

- **`chat_messages`:** the raw messages, keyed by (user, source, chat, id); deleted 7 days after they came in. `received` (ns, server clock) orders them and decides what is new; `at` is the sender's time, shown to the model.
- **`chat_state`:** per chat, `last_received` and `processed` (the `received` up to which the model has seen messages), plus retry state and the last error. In the database, not in timers, so a restart loses nothing.
- **`msg_suggestions`:**
  - `uid` = hash of user + source + chat + source message id (`-2`, `-3` for further items from one message), so a retry can't duplicate.
  - `starts`/`ends` (`2006-01-02T15:04`, or a date for all-day), `due`, `est` (minutes) for tasks.
  - `state`: open, approved, rejected, expired, replaced, or deleted (approved, but the user deleted the entry; noticed before the chat's next round). Decided rows stay, without `quote`, so a rejected suggestion never comes back, and a deleted entry is never offered to the model to move.
  - `replaces`: the uid of an approved suggestion this one moves. `object` is the calendar object an approved one wrote.

A hidden calendar for open suggestions was considered and rejected: CalDAV clients list every calendar, so it would have to be filtered out of PROPFIND, and a table is simpler.

### Extraction

- **One chat at a time** in `msgLoop`, next to `alarmLoop`; `processChats(ctx, now)` takes the time so tests drive it. The prompt numbers the messages 1..n (all new ones, at most 60, plus older ones up to 20 in all), marks new ones `NEW`, and lists the chat's open and approved suggestions with their uids, so changes update rather than duplicate.
- **Model:** OpenAI-compatible chat completions, `INFERENCE_URL` (default `https://inference.hetzner.com/v1`), `INFERENCE_MODEL` (default `zai-org/GLM-5.3-Flash`), token from `INFERENCE_TOKEN_FILE`, `reasoning_effort: low`, temperature 0.2. `response_format: json_schema` (strict) is requested, but the answer is checked in Go anyway, since Hetzner doesn't say which models enforce it; code fences are stripped. The answer is logged, the prompt (message text) is not.
- **Checks (`checkItem`):** `source_message` is one of the new messages; confidence ≥ `MSG_MIN_CONFIDENCE` (default 0.7); a title; times parse and aren't past; kind is event or task. A bad end only loses the end. An unknown `replaces` is cleared. Each drop is logged with an `E-MSG-ITEM-…` code. After that, an event (unless it updates an open suggestion) is dropped if `calendar` already has a busy, non-placed one at the same start whose title contains the suggested one's, or the other way round, ignoring case, both at least 3 bytes (`E-MSG-ITEM-EXISTS`): confirmations and reminders mention appointments the user already has. The calendar is read once per round, only when there is an event to check; if that fails (`E-MSG-CHAT-CALENDAR`, log only) the suggestions go through unchecked rather than losing the model's answer.
- **Saving:** all suggestions of a round and the chat's new `processed` go in one transaction. A `replaces` pointing at an open suggestion updates it in place; one pointing at an approved suggestion becomes a new open one.
- **Failures:** the chat is retried after 5, then 10 min; after 3 failures its new messages are skipped. The last error is kept per chat and shown in the UI until the chat next succeeds.
- **Cleanup** every tick: messages older than 7 days are deleted, and so are the quotes of suggestions created before then and chat errors older than that (an error can quote the model's answer). Open suggestions whose time (or deadline) has passed become `expired`.
- Each chat gets 3 minutes, cleanup its own minute, so one slow backlog can't starve the rest.
- Cancellations ("dentist is off") aren't handled yet: the model has no way to say "remove".

### Suggestions in the UI

- A card above the events lists open suggestions as editable forms (title, date, start, end), with chat, location and the source message. It polls `/suggestions?v=…` every 30 s; the version is count + newest change + newest error, so an idle poll is 204.
- Tasks are shown at the slot `placeTask` proposes when the card is rendered: first fit on 15-minute steps from now, inside `TASK_HOURS` (default `09:00-21:00`), before the deadline or within 7 days, against the timed events in `calendar` (all-day events don't block; repeating ones only on their first date). Open tasks are placed one after another so two never get the same slot. If nothing fits, the latest slot that meets the deadline is proposed with a note.
- Approve writes what the form says (so the user's edits win) as a VEVENT with floating local times, in the same transaction as the state change, then returns the card plus `#events` out of band. The UID is the suggestion's uid; `DESCRIPTION` names the chat; tasks get `X-COACH-FLEXIBLE:TRUE`. Approving a move changes only DTSTART/DTEND/DURATION/SUMMARY of the existing entry (`retimeEvent`), so alarms and notes added in a calendar app survive, and marks the old suggestion `replaced`; the card says what it moves from. If the entry is gone by then, it is added as new.
- Known limits: the card re-renders whole on every decision and poll, so half-typed edits in another suggestion are lost; deciding resets the event list's "past" toggle; multi-day suggestions become one-day entries (the form has one date).

## Coach (`coach.go`, build step 1 done)

What it must do is in `SPECIFICATION.md`. The design rests on one split:

- **Following the plan is deterministic Go:** recording signals, what's now, when to nudge, laying out flexible items, re-timing after an overrun. It needs no network and answers in milliseconds.
- **Choosing between options is the Hetzner model** (the same `askModel` client as for messages, `json_schema` answers checked in Go). Go builds the options that are actually possible; the model picks one and gives a one-line reason. It never computes times, so a small, fast model is enough.

When the model is down, the day still runs on fixed rules, just less cleverly.

```
 iOS Shortcuts automations ─▶ POST /api/signal {type, place?, tag?, at?}
 Action Button / Siri ──────▶ POST /api/done | skip | more
 /now page, Signal replies ─────────┐
                                      ▼
                       ┌────────── engine (Go) ──────────┐
                       │ signals · plan_items · chores   │──▶ Signal notify group
                       │ schedule() · tick every 30 s    │──▶ calendar (flexible entries
                       └──────┬──────────────────────────┘     rewritten in place)
                              │ decision points (left work, arrived home, …)
                              ▼
               Hetzner model: pick one of the options Go built
               (timeout, fixed-rule fallback, checked before writing)
```

### Signals

- **`POST /api/signal {type, place?, tag?, at?}`**, called by Shortcuts automations (same proxy basic auth). Types:
  - `left` / `arrived` with `place` (`home`, `work`);
  - `woke` (Sleep wake-up, alarm stopped);
  - `tag` with the NFC tag's name (e.g. `washer`): starts or finishes the chore bound to it;
  - `night` (charger connected / Sleep Focus), `workout-start` / `workout-end`.
- **Idempotent:** iOS automations fire late, twice or never. A second identical signal within 10 min is ignored, and a stale `at` is honored rather than replaced by now.
- **Missing signals:** the user can always confirm by hand; `/now` shows "Did you leave?" when a leave-by time passes without `left`.
- Every signal is stored (`signals` table) and logged before anything acts on it, so a wrong decision can be traced to what came in.
- Built so far: `left`/`arrived` with `home`/`work`, and `left work`. That finds the `COACH_WORK_TITLE` entry that started that day before the leaving time and sets its end, all in one transaction under `s.mu`. A repeating entry gets a RECURRENCE-ID override VEVENT in the same object (replacing an earlier override for that day), so the series and other days stay as they are. `parseEvent` reads those overrides and `buildGrid` shows them in place of the occurrence they replace.

### Decision points

| Signal | Go does | Model chooses |
|---|---|---|
| `left work` | Sets the work entry's end to `at` (see below); gathers the evening: next fixed item, sunset, weather, days since groceries, last time outside | groceries, park or home, with a reason |
| `arrived home` | Computes the block: at most 60 min, less if a fixed item comes sooner; lists open flexible tasks and due chores, oldest first (by when they came in or became due) | which of them go into the block |
| `woke` | Starts the morning routine at `at` | nothing |

- The answer is a JSON object with the option's id and a reason; an id Go didn't offer is a failure (`E-COACH-LLM-…`), and the fixed rule picks instead. The message says that it did, with the code.
- A leave-work recommendation is only a message: the user goes where they like. Whatever they actually do shows up in the next signal (`arrived home` at 19:30 gets a shorter house block).
- **Work's end:** work is fixed, but setting its end to when the user actually left records what happened rather than moving an appointment, so it needs no approval. Work is a weekly RRULE, so this writes an override for that day (a `RECURRENCE-ID` instance), not the series. The search goes by where occurrences are now (moved overrides count at their new time, cancelled ones not at all). An existing override for the day only gets a new DTEND; a new one is a copy of the series' VEVENT without its rule, since overrides inherit nothing (alarms, notes). A failed attempt drops its signal, so the retry isn't a repeat.

### What may move

- **Flexible** = `X-COACH-FLEXIBLE:TRUE` on the VEVENT (placed tasks already have it; the event dialog gets a checkbox for appointments). The scheduler rewrites these in place (`retimeEvent`, so alarms and notes survive) and tells the user afterwards with an undo link.
- **Everything else is fixed.** A needed move of a fixed entry becomes a suggestion (the existing `suggestions` flow: Signal 👍 / 👎 or Approve in the UI), with kind `move`.

### Data (new tables)

- **`signals(user, at, type, place, received)`:** every signal as it came in (built; `tag` comes with NFC tags, and `place` becomes optional with the other types).
- **`plan_items(user, id, day, title, kind, state, start, est, dur, chore, reason, done_at)`:** the day's flexible items that aren't calendar entries (routine steps, house-block tasks). `state`: pending, active, done, skipped. `est` is the estimate; `dur` what it took.
- **`chores(user, name, every, est, tag, follow_up, follow_after, last_done)`:** interval chores. Due at `last_done + every`; doing one sets `last_done` to when it was actually done. `tag` binds an NFC tag; `follow_up` + `follow_after` ("hang up laundry", 2 h) are queued when it starts.
- **`routines(user, name, steps)`:** steps is a JSON array of `{title, est, optional}`.
- **`durations(user, title, minutes, at)`:** each finished item adds a row. An estimate is the 75th percentile of the last 20, so it leans long.
- **`plan_log(user, at, actor, change, reason, undo)`:** every change by the engine, the model or the user, with a one-line reason and the inverse operation. Drives "why did this change?" and undo.

Appointments stay ordinary events in the user's calendars, so iOS Calendar, email invites and CalDAV keep working. The engine reads them as fixed items (it already parses them for alarms), except those marked flexible.

### The scheduler

`schedule(user, now)` is one plain function that runs after every signal and change.

1. **Gather:** fixed items from the calendars, flexible calendar entries, pending `plan_items`, due chores, the active item.
2. **For each fixed item with a place different from the current one**, insert a trip (learned travel time, else a default), a buffer (`max(5 min, 15 % of the trip)`) and a "get ready to leave" step. The trip's start is the leave-by time.
3. **Lay out flexible items oldest first** (when they came in or became due; priorities may come later), from `max(now, active item's planned end)`, into the gaps before each leave-by. An item that doesn't fit moves to the next gap; an optional one that fits nowhere today is skipped, logged with "no time".
4. **Write the new times** in one transaction and log what moved.

A greedy fill, not an optimizer: a day has about 20 items, and a predictable plan beats an optimal one the user can't follow.

### The one current item

- **Choosing it:** the earliest pending item whose start ≤ now; with none, "free until HH:MM".
- **Next item:** only after the active one is confirmed (a signal, done, skipped, +5 min). Each activation sends one message: "Now: shower (15 min)".
- **Overrun (`tick`, every 30 s, next to `alarmLoop`):** at the planned end, if no signal confirmed it, "Done with shower?". Inside the house block, a nudge every 5 min until it's confirmed. Outside it, that one question is all: no repeats, and `schedule` moves the item on if it stays unconfirmed. If a leave-by is at risk, the message says what gets dropped.
- **`/now`:** one card with title, time left and three big buttons. The day and the calendar are links below it.

### Outputs

- **Messages:** through the Signal notify group (`notifyOnSignal`): one per activation, nudge, decision and automatic change, each with its reason and a link to `/now` (and undo where it applies). Replies "done", "skip", "undo" act on the latest one.
- **Calendar:** flexible entries are rewritten in place; routine steps and house-block items are not calendar entries (they would flood the calendar), only shown on `/now` and in the day view.

### External data

- **Weather and sunset:** Open-Meteo (no key), cached for an hour, fetched only for decision points.
- **Travel:** learned from `left` → `arrived` pairs; a fixed default before that.

### Build order

1. **Signals (built):** `POST /api/signal`, the `signals` table, and `left work` setting the work entry's end (with RECURRENCE-ID overrides shown in the grid). Useful on day one, and it proves the Shortcuts automations.
2. **Done / Skip** for flexible entries (web UI, Signal reply), and missed flexible entries moving to the next free slot.
3. **Interval chores** and the `arrived home` house block.
4. **The `left work` recommendation** with the Hetzner model, weather and daylight.
5. `/now`, `tick` and nudges; routines and `woke`; NFC tags and follow-ups; learned durations and travel times.
6. **Chat** through the Signal group.

## Storage

`DATA_DIR/caldav.db`, opened through `database/sql` with the `turso.tech/database/tursogo` driver (no CGO; it loads a Rust library via purego).

- `calendars(user, name, ctag)` — `ctag` is bumped (to `max(ctag+1, now_ns)`) in the same transaction as every change to the calendar's objects, so clients polling `getctag` see changes with a single point lookup. Nanoseconds so that a deleted and recreated calendar never reuses an old ctag.
- `objects(user, cal, name, etag, modified, data)` — `etag` (a hash of the data) is computed once on PUT and stored, so listings never hash event bodies.

Reads run concurrently over a pool of 8 connections. Writes are serialised by `server.mu`, which also makes If-Match / If-None-Match checks race-free.

## Performance

Measured over HTTP on loopback with a small load generator, 2000 events (~700 B each) in one calendar; old = one `.ics` file per event. `go test -bench .` (`bench_test.go`) covers the same read paths without the network.

| operation                           | old      | Turso    |
|-------------------------------------|----------|----------|
| PROPFIND depth 0 `getctag` (poll)   | 0.35 ms  | 0.02 ms  |
| PROPFIND depth 1 `getetag`          | 16 ms    | 8 ms     |
| calendar-query with data            | 19.5 ms  | 12.8 ms  |
| multiget 100 with data              | 1.1 ms   | 2.6 ms   |
| GET                                 | 0.010 ms | 0.019 ms |
| PUT                                 | 0.05 ms  | 0.7 ms   |

- Event bodies are only read from the database when `calendar-data` is asked for, so etag polls never touch them.
- Responses are built in one `bytes.Buffer`; calendar data is XML-escaped into it directly, without building a struct tree for `encoding/xml`.
- PUT is slower because the database fsyncs on commit; the old server renamed files without fsync and could lose writes on a crash.
- Every query costs ~15 µs of driver overhead (see GOTCHAS), which is what makes GET and multiget slower than reading a file. `ensureDefaultCalendar` therefore caches users in memory instead of querying on every request.
- Multiget does one point lookup per href: a single `name IN (...)` query was tried and was slower, because Turso seeks only on `(user, cal)` and scans the whole calendar.
