# Specification

## What it is

A calendar that tells its user, at any moment, the **one thing to do right now**, and keeps that answer right as the day changes. It is built for someone with ADHD: planning, re-planning, estimating and remembering are the system's job, not the user's.

It has two parts:

- **Calendar:** CalDAV for calendar apps, plus a web UI. Built.
- **Coach:** the planning layer, which is being built (signals and leaving work so far). It turns the calendar into a live plan, driven by signals from the iPhone.

## Built

- CalDAV server with a default calendar per user, behind a reverse proxy that authenticates (`X-Remote-User`).
- Web UI at the root of its own host name (CalDAV clients use another) that lists, adds, edits and deletes events, with day, week, month and list views; it opens on the day on phones and on the week elsewhere.
- A sidebar on the left, closed by default, shows a scrolling column of small months (with week numbers) that goes on in both directions. Picking a day opens the current view on that day; today and the days the view shows are marked. Scrolling always stops on a month heading, and a click outside the sidebar closes it. On a computer it stays open across page loads until closed; on a phone it covers the page and closes again.
- Double-clicking a free spot in the day or week grid opens the add dialog starting at that half hour (one hour long); double-clicking the all-day row or a month cell opens it as an all-day event on that day.
- Clicking or tapping an event opens a dialog to edit or delete it. The dialog has title, location, an all-day checkbox, start and end (an end date for multi-day events) and a repeat: daily, weekly (on chosen weekdays), monthly or yearly, every N, ending never, on a date or after N times. Edits change the whole series and keep everything the dialog doesn't show (alarms, notes, attendees, custom repeat rules).
- iOS automations report leaving and arriving at home and work. Leaving work makes that day's work entry end at the real leaving time (only that day, not the series) and says so in Signal. Days where one occurrence of a repeating event was changed or cancelled show the change in the grid.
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
  - Only messages from the moment of linking on are seen. Signal misses those that arrive while the server is down (restarts take seconds); email catches up on the last 50 per folder. Older email can be read once on request (`POST /api/mail/catch-up?days=14`), to start with what came before email was set up; earlier Signal messages can't, since Signal doesn't give a linked device its history.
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

The plan runs itself from what actually happens. The iPhone reports events without the user doing anything; the server records them, fixes the calendar to match, and decides what comes next. The user is told what changed and why, and only has to act where no sensor can see what they did.

### The one rule

- **One thing to do now:**
  - At any time there is exactly one current item: a task, a trip, an appointment, or explicit free time / rest.
  - The "now" screen shows only that item, how long it has, and how to say it's done.
  - Everything else (the day's plan, the calendar) is one tap away, never in the way.

### Signals drive the plan

- **Plans start from real events, not the clock.** Waking up, leaving or arriving somewhere, and finishing a task each start or shift the plan. Waking at 07:40 instead of 07:00 moves the whole morning, not just its first item.
- **Places:** home and work for now. Anywhere else depends on the user's mood, so it is offered, not planned.
- **Leaving work:**
  - The work entry's end is set to the real time (that is recording what happened, not moving an appointment).
  - The AI looks at the evening (appointments, weather, daylight, when groceries were last bought, when the user was last outside) and recommends what to do now: groceries, the park, or straight home. The recommendation is a message with a one-line reason; the user is free to ignore it.
- **Arriving home:** a block of house tasks is laid out, filled from open flexible tasks and due chores in the order they came in (became due), oldest first. Smarter priorities may come later. It is **at most one hour**, and shorter if the next fixed item (an evening appointment, dinner, bedtime) comes sooner. What doesn't fit moves to another day.
- Leaving work earlier than planned is always fine; it is never treated as unfinished.
- **Wake-up** starts the morning routine. **Routines** are named, ordered lists of steps with typical durations (make tea, breakfast, shower, get dressed, pack bag, leave).
- **Automatic checks first:** every task start or finish a signal can show is taken from the signal: location, NFC tags at the place of a chore (washing machine, dishwasher), the alarm, the charger at night, a workout. Only what no signal can see (hoovering, calling someone) needs the user to confirm.
- **Long-running chores** are split into start and finish. "Washer started" (an NFC tap) schedules "hang up laundry" for when the cycle ends.

### What may move

- **Flexible entries** (tasks, chores, and appointments marked flexible) are moved by the server on its own. The user is told afterwards, with the reason, and can undo.
- **Fixed entries** (work, doctor's, anything involving other people, everything not marked flexible) are never moved without approval. The server suggests the move the same way it suggests entries from messages (👍 / 👎 in the Signal group, or Approve in the web UI).
- **Overflow:** when not everything fits, the newest flexible items move to later first; optional ones are dropped. The leave-by time for a fixed appointment is protected above everything flexible.
- Each appointment with a location gets a "leave by" time: travel time + tolerance + a short "get ready to leave" step.

### Recurring chores

- Chores repeat by interval, not at fixed times: "groceries every 4 days", "hoover weekly", "laundry every 3 days". Each is due a set time after it was last done, and becomes a flexible task the planner places (usually into the house block).
- Doing a chore early or late moves its next due date, since the interval counts from when it was actually done.

### Done before next

- A task stays current until it is confirmed, by a signal or by the user: Done, Skip, or "more time".
- **At its planned end:** if no signal confirmed it, the user is asked whether it's done.
- **Pushiness:** inside the after-work chore hour the server may nudge as often as it takes. Outside it, never pushy: one message per item, no repeated nudges; an unconfirmed item simply moves on later, and the rest of the plan shifts.
- **Leave-by at risk:** if an overrun threatens a leave-by time, the user is told plainly what gets dropped ("Skip breakfast at home, leave in 10 min").
- **Confirming is effortless:** one tap on the now screen, the iPhone Action Button, "Hey Siri, done", or a reply in the Signal group.
- **Learned durations:** actual durations are recorded, and future estimates use them (leaning long rather than short).

### Chat (later)

- A chat with the server, through the Signal group, for anything: "too tired, skip hoovering", "dentist moved to Thursday 3 pm", "I need to call mom this week". Not specific to any one feature.

### Reliability

- **The AI chooses, it doesn't compute.** The server works out what is possible (free time, opening hours, daylight, deadlines); the AI (Hetzner Inference, the same as for messages) only picks between those options and gives a reason. Its answer is checked before anything is written.
- **No AI in the hot path:** the "now" item, notifications, signals and re-timing work when the AI is slow or down. When an AI decision fails, a simple default applies, and the user is told with an error code.
- **No silent failures:**
  - Every signal, decision, change and notification is logged.
  - Failures carry a stable code shown in the UI and in the message.
