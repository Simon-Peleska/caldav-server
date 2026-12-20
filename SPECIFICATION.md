# Specification

## What it is

A calendar that tells its user, at any moment, the **one thing to do right now**, and keeps that answer right as the day changes. It is built for someone with ADHD: planning, re-planning, estimating and remembering are the system's job, not the user's.

It has two parts:

- **Calendar:** CalDAV for calendar apps, plus a web UI. Built.
- **Coach:** the planning layer, which is planned. It turns the calendar into a live plan, mostly driven by Claude.

## Built

- CalDAV server with a default calendar per user, behind a reverse proxy that authenticates (`X-Remote-User`).
- Web UI under `/~/` that lists, adds, edits and deletes events, with day, week, month and list views; it opens on the day on phones and on the week elsewhere.
- A sidebar on the left, closed by default, shows a scrolling column of small months (with week numbers) that goes on in both directions. Picking a day opens the current view on that day; today and the days the view shows are marked. Scrolling always stops on a month heading, and a click outside the sidebar closes it. On a computer it stays open across page loads until closed; on a phone it covers the page and closes again.
- Double-clicking a free spot in the day or week grid opens the add dialog starting at that half hour (one hour long); double-clicking the all-day row or a month cell opens it as an all-day event on that day.
- Clicking or tapping an event opens a dialog to edit or delete it. The dialog has title, location, an all-day checkbox, start and end (an end date for multi-day events) and a repeat: daily, weekly (on chosen weekdays), monthly or yearly, every N, ending never, on a date or after N times. Edits change the whole series and keep everything the dialog doesn't show (alarms, notes, attendees, custom repeat rules).
- Event alarms of the messages user are posted to the Signal notify group (see below); there is no other alarm channel.
- **Work hours:** the user works Mon–Fri about 09:00–17:00; days off are Austrian public holidays, 24 December, and bridge days (the Monday before a Tuesday holiday, the Friday after a Thursday one). The Kernzeit, 10:00–14:00, the user has to be at work.
  - Every appointment that overlaps work hours is mailed to the work address as a calendar invitation with an `.ics` file, so colleagues see the user is away. Changes send an update, deletions a cancellation. The address is a secret (kept in Proton Pass, copied to the server once).
  - Suggestions inside the Kernzeit are flagged, on the page and in Signal, before the user approves them.

## Messages (partly built)

Appointments and tasks hidden in Signal and WhatsApp chats and in email become calendar entries, after the user approves them. Built: suggestions, approval, task placement, Signal and email. Not built yet: WhatsApp.

- **Reading:** Signal and WhatsApp, as a linked device, and email (Proton Mail through Proton Mail Bridge, or any IMAP server), read-only: never writes into the chats it reads, never marks mail as read.
  - All chats, group chats included.
  - Messages the user sends count too ("ok, Thursday 3pm" is often the user's own reply): from the phone, and for email the Sent folder.
  - Email: Inbox and Sent; each email thread is one chat. From newsletters and shop mail (with `List-Unsubscribe`) only what the user bought, booked or signed up for is suggested, not ads. Quoted earlier messages are cut off, attachments aren't read.
  - Only messages from the moment of linking on are seen. Signal misses those that arrive while the server is down (restarts take seconds); email catches up on the last 50 per folder. Older email can be read once on request (`POST /~/api/mail/catch-up?days=14`), to start with what came before email was set up; earlier Signal messages can't, since Signal doesn't give a linked device its history.
  - Signal can share its link with other tools on the same machine (the server's daily-check sends its reports through it).
- **Suggestions:** a chat is looked at once it has been quiet for about 2 minutes. An AI model reads its recent messages and suggests appointments and tasks, each with the message it came from.
  - Suggestions are **not in any calendar** until approved.
  - Optionally each suggestion is posted in a Signal group of the user's (e.g. "Kalender"), with the source message. Reacting 👍 (or replying "ja") approves it with the proposed time, 👎 (or "nein") rejects it; the server answers what it did ("✅ Added: Zahnarzt, Thu 10 Dec 15:00") or why it couldn't, with an error code. Only the user's own answers count. Event alarms are posted there too.
  - The web UI lists open suggestions with the source message. Title and time can be changed before approving. Approve or Reject.
  - Suggestions are never repeated: rejecting one, or deleting the approved entry later, is final for that message.
  - A later message that changes something ("let's do 4 instead") updates the open suggestion, or, if it was already approved, becomes a new suggestion to move the entry.
  - Suggestions whose time has passed disappear.
- **Approved entries go into the main `calendar`:**
  - Appointments at the time from the chat.
  - Tasks become events with a concrete time. The suggestion proposes the first free gap that fits, inside task hours (default 09:00–21:00), before the deadline (without one: within 7 days); the user can change it before approving. If nothing fits, it proposes the deadline and says so.
  - Task entries are marked as flexible, so the coach can move them later instead of treating them as fixed appointments.
- **Privacy:** message text is stored only to give the AI context, and deleted after 7 days, as is the quoted message on a suggestion still open by then. The server log keeps the AI's answers (titles, times, places) under the system's log retention, for debugging. The AI runs on the Hetzner Inference API (EU, no storage of prompts or answers); the model is configurable.
- **No silent failures:** when Signal/WhatsApp/email are down or have had an error since they last connected, the web UI says so: since when, when the last message came in, and the last error with its code (`E-SIGNAL-…`, `E-MAIL-…`). A healthy connection shows nothing.

## Coach (planned)

### The one rule

- **One thing to do now:**
  - At any time there is exactly one current item: a task, a trip, an appointment, or explicit free time / rest.
  - The "now" screen shows only that item, how long it has, and how to say it's done.
  - Everything else (the day's plan, the calendar) is one tap away, never in the way.

### Planning from the actual moment

- **Plans start from real events, not the clock.**
  - Waking up, leaving or arriving somewhere, and finishing a task each start or shift the plan.
  - Example: waking at 07:40 instead of 07:00 moves the whole morning routine, not just its first item.
- **Routines:** named, ordered lists of steps with typical durations. For example, the morning is make tea, breakfast, shower, get dressed, pack bag, leave. A signal (woke up) starts a routine, which is then laid out from that moment.
- **Fixed appointments:**
  - Work and doctor's appointments are hard constraints.
  - Everything flexible is laid out around them.
  - Each appointment with a location gets a "leave by" time: travel time + tolerance + a short "get ready to leave" step.
- **Overflow:** when not everything fits, optional items are dropped or moved to later, lowest priority first. The leave-by time for a fixed appointment is protected above everything flexible.
- **Context-aware decisions** are made at the moments they matter. Example, on leaving work:
  - Is there time for 30 more minutes in the park, given the weather, whether the user was already there this morning, and the evening's appointments?
  - How much time is left for everyday chores tonight (start the washer, hang up the laundry, hoover)?
- **Long-running chores** are split into start and finish. "Start the washer" schedules "hang up laundry" for when the cycle ends.

### Done before next

- A task stays current until the user confirms it: Done, Skip, or "more time".
- **At its planned end:** the user is asked once whether it's done. If not, they're nudged again a few minutes later, and the rest of the plan shifts.
- **Leave-by at risk:** if an overrun threatens a leave-by time, the user is told plainly what gets dropped ("Skip breakfast at home, leave in 10 min").
- **Signals count as confirmation:**
  - Leaving home confirms "leave for work".
  - Arriving at work ends the trip.
- **Confirming is effortless:** one tap on the now screen, the iPhone Action Button, or "Hey Siri, done".
- **Learned durations:** actual durations are recorded, and future estimates use them (leaning long rather than short).

### Changing the plan by talking

- **Brain dump:** the user tells a Claude session anything, in any order, and the plan changes accordingly. Examples:
  - "Dentist moved to Thursday 3 pm."
  - "Too tired, skip hoovering."
  - "I need to call mom this week."
- **Shared email:** sharing an email with Claude adds the appointment in it, with time, place and travel.
- **Explanations:** every change Claude makes is shown with a one-line reason, and can be undone.

### Inputs (from the iPhone, without the user thinking about it)

- **Wake-up:** the Sleep "wake up" / alarm-stopped automation.
- **Locations:** arrive at / leave home, work, the park, and other saved places.
- **Done:** Action Button or Siri shortcut.
- **Messages:** brain dumps and shared emails go through the Claude app.

### Reliability

- **No Claude in the hot path:** the "now" item, notifications and re-timing work even when Claude is slow, down, or out of quota.
  - Claude improves the plan; it is not needed to follow it.
  - When a Claude decision fails, a simple default applies, and the user is told (with an error code).
- **No silent failures:**
  - Every input, decision and notification is logged.
  - Failures carry a stable code shown in the UI.
