package main

// Suggestions from chat messages. Messages from Signal (and later WhatsApp)
// are stored per chat; once a chat has been quiet for msgQuiet, a model reads
// its recent messages and suggests appointments and tasks. Nothing reaches
// the calendar until the user approves a suggestion, in the web UI or in the
// Signal notify group (signal.go).

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	netmail "net/mail"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const msgSchema = `
CREATE TABLE IF NOT EXISTS chat_messages (
	user     TEXT NOT NULL,
	source   TEXT NOT NULL,
	chat     TEXT NOT NULL,
	id       TEXT NOT NULL,
	received INTEGER NOT NULL,
	at       INTEGER NOT NULL,
	sender   TEXT NOT NULL,
	from_me  INTEGER NOT NULL,
	text     TEXT NOT NULL,
	PRIMARY KEY (user, source, chat, id)
);
CREATE TABLE IF NOT EXISTS chat_state (
	user          TEXT NOT NULL,
	source        TEXT NOT NULL,
	chat          TEXT NOT NULL,
	name          TEXT NOT NULL,
	last_received INTEGER NOT NULL,
	processed     INTEGER NOT NULL DEFAULT 0,
	attempts      INTEGER NOT NULL DEFAULT 0,
	retry_at      INTEGER NOT NULL DEFAULT 0,
	error         TEXT NOT NULL DEFAULT '',
	error_at      INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (user, source, chat)
);
CREATE TABLE IF NOT EXISTS msg_suggestions (
	user       TEXT NOT NULL,
	uid        TEXT NOT NULL,
	source     TEXT NOT NULL,
	chat       TEXT NOT NULL,
	chat_name  TEXT NOT NULL,
	kind       TEXT NOT NULL,
	title      TEXT NOT NULL,
	starts     TEXT NOT NULL,
	ends       TEXT NOT NULL,
	location   TEXT NOT NULL,
	due        TEXT NOT NULL,
	est        INTEGER NOT NULL,
	confidence REAL NOT NULL,
	quote      TEXT NOT NULL,
	replaces   TEXT NOT NULL,
	state      TEXT NOT NULL,
	object     TEXT NOT NULL DEFAULT '',
	created    INTEGER NOT NULL,
	updated    INTEGER NOT NULL,
	PRIMARY KEY (user, uid)
);
CREATE TABLE IF NOT EXISTS signal_sent (
	user TEXT NOT NULL,
	ts   INTEGER NOT NULL,
	uid  TEXT NOT NULL,
	PRIMARY KEY (user, ts)
);`

const (
	msgQuiet     = 2 * time.Minute    // a chat is read once it has been quiet this long
	msgKeep      = 7 * 24 * time.Hour // message text is deleted after this
	msgContext   = 20                 // messages the model sees, at least
	msgMaxNew    = 60                 // new messages per round, at most
	msgMaxText   = 3000               // characters per message given to the model
	msgAttempts  = 3                  // failed model calls before a chat's new messages are skipped
	msgRetryStep = 5 * time.Minute    // wait after the n-th failure: n × this
	taskDefault  = 30                 // minutes, when the model gives no estimate
	taskHorizon  = 7                  // days to place a task without a deadline in
	slotStep     = 15 * time.Minute
)

// msgConfig is nil when MSG_USER is unset: the feature is then off.
type msgConfig struct {
	user               string
	url, model, token  string
	minConfidence      float64
	hoursFrom, hoursTo time.Duration // task hours, as offsets from midnight
	client             *http.Client
	signalSocket       string        // signal-cli's JSON-RPC socket; "" = no Signal
	signal             *sourceStatus // nil without Signal
	notifyGroup        string        // Signal group for notifications and approvals; "" = none
	mailIMAP           string        // host:port of an IMAP server (Proton Mail Bridge); "" = no email
	mailUser, mailPass string
	mail               *sourceStatus // nil without email
	mailCatchingUp     atomic.Bool
	workEmail          string        // gets appointments in work hours (work.go); "" = none
	mailSMTP           string        // host:port of Bridge's SMTP, for workEmail
	work               *sourceStatus // nil without workEmail
	workRetryAt        time.Time     // only touched by workLoop
}

func loadMsgConfig() (*msgConfig, error) {
	user := os.Getenv("MSG_USER")
	if user == "" {
		return nil, nil
	}
	c := &msgConfig{
		user:   user,
		url:    strings.TrimRight(env("INFERENCE_URL", "https://inference.hetzner.com/v1"), "/"),
		model:  env("INFERENCE_MODEL", "zai-org/GLM-5.3-Flash"),
		client: &http.Client{Timeout: 90 * time.Second},
	}
	if c.signalSocket = os.Getenv("SIGNAL_SOCKET"); c.signalSocket != "" {
		c.signal = &sourceStatus{name: "Signal", since: time.Now()}
	}
	if c.notifyGroup = os.Getenv("SIGNAL_NOTIFY_GROUP"); c.notifyGroup != "" && c.signalSocket == "" {
		return nil, errors.New("SIGNAL_NOTIFY_GROUP is set but SIGNAL_SOCKET is not")
	}
	if c.mailIMAP = os.Getenv("MAIL_IMAP"); c.mailIMAP != "" {
		c.mailUser, c.mailPass = os.Getenv("MAIL_USER"), os.Getenv("MAIL_PASSWORD")
		if c.mailUser == "" || c.mailPass == "" {
			return nil, errors.New("MAIL_IMAP is set but MAIL_USER or MAIL_PASSWORD is not")
		}
		c.mail = &sourceStatus{name: "Email", since: time.Now()}
	}
	if c.workEmail = os.Getenv("WORK_EMAIL"); c.workEmail != "" {
		c.mailSMTP, c.mailUser, c.mailPass = os.Getenv("MAIL_SMTP"), os.Getenv("MAIL_USER"), os.Getenv("MAIL_PASSWORD")
		if c.mailSMTP == "" || c.mailUser == "" || c.mailPass == "" {
			return nil, errors.New("WORK_EMAIL is set but MAIL_SMTP, MAIL_USER or MAIL_PASSWORD is not")
		}
		// Both end up in mail headers.
		for _, a := range []string{c.workEmail, c.mailUser} {
			if parsed, err := netmail.ParseAddress(a); err != nil || parsed.Address != a {
				return nil, fmt.Errorf("WORK_EMAIL and MAIL_USER must be plain email addresses, %q is not", a)
			}
		}
		c.work = &sourceStatus{name: "Work email", since: time.Now()}
	}
	tokenFile := os.Getenv("INFERENCE_TOKEN_FILE")
	if tokenFile == "" {
		return nil, errors.New("MSG_USER is set but INFERENCE_TOKEN_FILE is not")
	}
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading INFERENCE_TOKEN_FILE: %w", err)
	}
	c.token = strings.TrimSpace(string(token))
	if c.minConfidence, err = strconv.ParseFloat(env("MSG_MIN_CONFIDENCE", "0.7"), 64); err != nil {
		return nil, fmt.Errorf("MSG_MIN_CONFIDENCE: %w", err)
	}
	from, to, ok := strings.Cut(env("TASK_HOURS", "09:00-21:00"), "-")
	f, err1 := time.Parse("15:04", from)
	t, err2 := time.Parse("15:04", to)
	if !ok || err1 != nil || err2 != nil || !t.After(f) {
		return nil, errors.New("TASK_HOURS must look like 09:00-21:00")
	}
	c.hoursFrom = time.Duration(f.Hour())*time.Hour + time.Duration(f.Minute())*time.Minute
	c.hoursTo = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
	return c, nil
}

// ── source status ────────────────────────────────────────────────────────────

// sourceStatus is what the web UI shows about a message source's connection.
type sourceStatus struct {
	name        string // "Signal", "Email"
	mu          sync.Mutex
	connected   bool
	since       time.Time // connected or disconnected since
	lastMessage time.Time
	err         string // code and message of the last error
	errAt       time.Time
}

func (st *sourceStatus) set(f func(st *sourceStatus)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	f(st)
}

// ok marks the source as connected, keeping the time it came up.
func (st *sourceStatus) ok() {
	st.set(func(st *sourceStatus) {
		if !st.connected {
			st.connected, st.since = true, time.Now()
		}
	})
}

func (st *sourceStatus) failed(code string, err error) {
	st.set(func(st *sourceStatus) {
		if st.connected || st.since.IsZero() {
			st.since = time.Now()
		}
		st.connected = false
		st.err, st.errAt = code+" "+err.Error(), time.Now()
	})
}

// line describes the status for the UI, and whether it is down. A source
// gets no line before its first try, nor while connected unless it had an
// error since it (re)connected: anything else would only be noise on the page.
func (st *sourceStatus) line() (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.err == "" || st.connected && st.errAt.Before(st.since) {
		return "", false
	}
	text := st.name + ": not connected since " + st.since.Format("2 Jan 15:04")
	if st.connected {
		text = st.name + ": connected since " + st.since.Format("2 Jan 15:04")
	}
	if !st.lastMessage.IsZero() {
		text += " · last message " + st.lastMessage.Format("2 Jan 15:04")
	}
	if st.err != "" {
		text += " · last error " + st.errAt.Format("2 Jan 15:04") + ": " + st.err
	}
	return text, !st.connected
}

// version changes with the connection and errors, but not with every message
// or every repeat of the same error: a re-render would throw away what the
// user is typing into a suggestion.
func (st *sourceStatus) version() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return fmt.Sprintf("%t-%d-%x", st.connected, st.since.UnixNano(), sha256.Sum256([]byte(st.err)))
}

// statuses lists the configured sources.
func (c *msgConfig) statuses() []*sourceStatus {
	var all []*sourceStatus
	for _, st := range []*sourceStatus{c.signal, c.mail, c.work} {
		if st != nil {
			all = append(all, st)
		}
	}
	return all
}

// ── storing messages ─────────────────────────────────────────────────────────

type chatMessage struct {
	Source   string // "signal", "whatsapp" or "mail"
	Chat     string // stable id of the conversation (contact or group)
	ChatName string
	ID       string // unique within the chat
	At       time.Time
	Sender   string
	FromMe   bool
	Text     string
}

// storeMessage keeps a message for the next look at its chat. A message seen
// twice (sources re-deliver) is stored once and doesn't delay the chat. The
// user's own messages only name a chat that has no name yet: Signal only
// tells the other side's name on their messages.
func (s *server) storeMessage(ctx context.Context, m chatMessage) error {
	if strings.TrimSpace(m.Text) == "" {
		return nil
	}
	user := s.msg.user
	received := time.Now().UnixNano()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO chat_messages (user, source, chat, id, received, at, sender, from_me, text) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		user, m.Source, m.Chat, m.ID, received, m.At.Unix(), m.Sender, m.FromMe, m.Text)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO chat_state (user, source, chat, name, last_received) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (user, source, chat) DO UPDATE SET name = CASE WHEN ? THEN chat_state.name ELSE excluded.name END, last_received = excluded.last_received`,
		user, m.Source, m.Chat, cmp.Or(m.ChatName, m.Chat), received, m.FromMe); err != nil {
		return err
	}
	return tx.Commit()
}

// ── reading chats ────────────────────────────────────────────────────────────

func (s *server) msgLoop() {
	for range time.Tick(30 * time.Second) {
		s.processChats(context.Background(), time.Now())
	}
}

type chatState struct {
	source, chat, name  string
	lastReceived, until int64 // until: messages received after this are new
	attempts            int
}

// processChats asks the model about every chat that has new messages and has
// been quiet for msgQuiet, one chat at a time, then cleans up.
func (s *server) processChats(ctx context.Context, now time.Time) {
	user := s.msg.user
	rows, err := s.db.QueryContext(ctx, `SELECT source, chat, name, last_received, processed, attempts FROM chat_state
		WHERE user = ? AND last_received > processed AND last_received <= ? AND retry_at <= ?`,
		user, now.Add(-msgQuiet).UnixNano(), now.Unix())
	if err != nil {
		log.Printf("E-MSG-DUE-QUERY finding chats to read: %v", err)
		return
	}
	var chats []chatState
	for rows.Next() {
		var c chatState
		if err := rows.Scan(&c.source, &c.chat, &c.name, &c.lastReceived, &c.until, &c.attempts); err != nil {
			log.Printf("E-MSG-DUE-SCAN finding chats to read: %v", err)
			continue
		}
		chats = append(chats, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		log.Printf("E-MSG-DUE-ROWS finding chats to read: %v", err)
	}
	for _, c := range chats {
		chatCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		s.processChat(chatCtx, now, c)
		cancel()
	}

	// Message text, and anything derived from it, goes after msgKeep: the
	// messages, the quotes of suggestions still open, and errors (which may
	// hold part of a model answer).
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cutoff := now.Add(-msgKeep)
	s.mu.Lock()
	_, err = s.db.ExecContext(ctx, `DELETE FROM chat_messages WHERE user = ? AND received < ?`, user, cutoff.UnixNano())
	if err == nil {
		_, err = s.db.ExecContext(ctx, `UPDATE msg_suggestions SET quote = '' WHERE user = ? AND created < ? AND quote != ''`, user, cutoff.UnixNano())
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `UPDATE chat_state SET error = '', error_at = 0 WHERE user = ? AND error != '' AND error_at < ?`, user, cutoff.Unix())
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM signal_sent WHERE user = ? AND ts < ?`, user, now.Add(-signalReplyWindow).UnixMilli())
	}
	s.mu.Unlock()
	if err != nil {
		log.Printf("E-MSG-CLEANUP deleting old message text: %v", err)
	}
	s.expireSuggestions(ctx, now)
}

type promptMessage struct {
	n                int // what the model calls it
	id, sender, text string
	at               time.Time
	fromMe, isNew    bool
}

func (s *server) processChat(ctx context.Context, now time.Time, c chatState) {
	user := s.msg.user
	label := c.source + "/" + c.name
	msgs, err := s.chatMessages(ctx, c)
	if err != nil {
		log.Printf("E-MSG-CHAT-READ reading %s: %v", label, err)
		return
	}
	// An approved entry the user deleted is final: the model no longer hears
	// of it, so it can't suggest moving it back into the calendar.
	s.mu.Lock()
	_, err = s.db.ExecContext(ctx, `UPDATE msg_suggestions SET state = 'deleted' WHERE user = ? AND source = ? AND chat = ? AND state = 'approved'
		AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.user = msg_suggestions.user AND o.cal = ? AND o.name = msg_suggestions.object)`,
		user, c.source, c.chat, uiCal)
	s.mu.Unlock()
	if err != nil {
		log.Printf("E-MSG-CHAT-DELETED marking %s's deleted entries: %v", label, err)
		return
	}
	existing, err := s.loadSuggestions(ctx, `source = ? AND chat = ? AND state IN ('open', 'approved') ORDER BY created DESC LIMIT 20`, c.source, c.chat)
	if err != nil {
		log.Printf("E-MSG-CHAT-SUGGESTIONS reading %s's suggestions: %v", label, err)
		return
	}
	newCount := 0
	for _, m := range msgs {
		if m.isNew {
			newCount++
		}
	}
	log.Printf("msg: reading %s: %d messages, %d new, %d earlier suggestions, model %s", label, len(msgs), newCount, len(existing), s.msg.model)
	if newCount == msgMaxNew {
		log.Printf("msg: %s: %d or more new messages, only the latest %d are read", label, msgMaxNew, msgMaxNew)
	}

	began := time.Now()
	items, code, err := s.askModel(ctx, buildPrompt(now, c, msgs, existing))
	if err != nil {
		s.chatFailed(ctx, now, c, code, err)
		return
	}
	log.Printf("msg: %s: model answered in %s with %d items", label, time.Since(began).Round(time.Millisecond), len(items))

	var calendar []eventInfo
	calendarRead := false
	var save []suggestion
	for _, it := range items {
		sg, code, why := s.checkItem(it, now, c, msgs, existing)
		if code != "" {
			log.Printf("%s msg: %s: dropped %q: %s", code, label, it.Title, why)
			continue
		}
		// Confirmations and reminders mention appointments the user already
		// has. Only an update of an open suggestion is left alone.
		updatesOpen := slices.ContainsFunc(existing, func(e suggestion) bool { return e.UID == sg.Replaces && e.State == "open" })
		if sg.Kind == "event" && !updatesOpen {
			if !calendarRead {
				calendarRead = true
				objs, err := s.children(ctx, resource{kind: kCal, user: user, segs: []string{user, uiCal}}, true)
				if err != nil {
					log.Printf("E-MSG-CHAT-CALENDAR msg: %s: reading the calendar, suggesting without checking it: %v", label, err)
				}
				for _, o := range objs {
					if ev := parseEvent(o.obj.data); !ev.free && !ev.flexible && len(ev.summary) >= 3 {
						ev.summary = strings.ToLower(ev.summary)
						calendar = append(calendar, ev)
					}
				}
			}
			start, allDay, _ := parseLocal(sg.Start)
			title := strings.ToLower(sg.Title)
			if len(title) >= 3 && slices.ContainsFunc(calendar, func(ev eventInfo) bool {
				return ev.allDay == allDay && ev.start.Equal(start) && (strings.Contains(ev.summary, title) || strings.Contains(title, ev.summary))
			}) {
				log.Printf("E-MSG-ITEM-EXISTS msg: %s: dropped %q at %s: already in the calendar", label, sg.Title, sg.Start)
				continue
			}
		}
		// One message can hold several items: number all but the first.
		base := sg.UID
		for n := 2; slices.ContainsFunc(save, func(o suggestion) bool { return o.UID == sg.UID }); n++ {
			sg.UID = base + "-" + strconv.Itoa(n)
		}
		save = append(save, sg)
	}

	saved, err := s.saveSuggestions(ctx, now, c, save)
	if err != nil {
		log.Printf("E-MSG-SAVE saving %s's suggestions: %v", label, err)
		return
	}
	for _, sg := range saved {
		s.announceOnSignal(ctx, sg)
	}
}

// chatMessages returns the chat's recent messages, oldest first: all new ones
// (up to msgMaxNew) and enough earlier ones to give msgContext in all.
func (s *server) chatMessages(ctx context.Context, c chatState) ([]promptMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, received, at, sender, from_me, text FROM chat_messages
		WHERE user = ? AND source = ? AND chat = ? AND received <= ? ORDER BY received DESC LIMIT ?`,
		s.msg.user, c.source, c.chat, c.lastReceived, msgMaxNew)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []promptMessage
	for rows.Next() {
		var m promptMessage
		var received, at int64
		if err := rows.Scan(&m.id, &received, &at, &m.sender, &m.fromMe, &m.text); err != nil {
			return nil, err
		}
		m.at, m.isNew = time.Unix(at, 0), received > c.until
		if !m.isNew && len(msgs) >= msgContext {
			break
		}
		msgs = append(msgs, m)
	}
	slices.Reverse(msgs)
	// Picked by when they were stored, shown by when they were sent: a mail
	// catch-up stores old mail after newer replies.
	slices.SortStableFunc(msgs, func(a, b promptMessage) int { return a.at.Compare(b.at) })
	for i := range msgs {
		msgs[i].n = i + 1
	}
	return msgs, rows.Err()
}

func (s *server) chatFailed(ctx context.Context, now time.Time, c chatState, code string, err error) {
	label := c.source + "/" + c.name
	attempts := c.attempts + 1
	text := code + " " + err.Error()
	var dbErr error
	s.mu.Lock()
	if attempts >= msgAttempts {
		log.Printf("%s msg: %s failed %d times, skipping its new messages: %v", code, label, attempts, err)
		_, dbErr = s.db.ExecContext(ctx, `UPDATE chat_state SET processed = ?, attempts = 0, retry_at = 0, error = ?, error_at = ? WHERE user = ? AND source = ? AND chat = ?`,
			c.lastReceived, text+" (gave up on these messages)", now.Unix(), s.msg.user, c.source, c.chat)
	} else {
		log.Printf("%s msg: %s failed (attempt %d of %d): %v", code, label, attempts, msgAttempts, err)
		_, dbErr = s.db.ExecContext(ctx, `UPDATE chat_state SET attempts = ?, retry_at = ?, error = ?, error_at = ? WHERE user = ? AND source = ? AND chat = ?`,
			attempts, now.Add(time.Duration(attempts)*msgRetryStep).Unix(), text, now.Unix(), s.msg.user, c.source, c.chat)
	}
	s.mu.Unlock()
	if dbErr != nil {
		log.Printf("E-MSG-FAIL-RECORD recording the failure for %s: %v", label, dbErr)
	}
}

// ── the model ────────────────────────────────────────────────────────────────

type modelItem struct {
	Kind          string  `json:"kind"`
	Title         string  `json:"title"`
	Start         string  `json:"start"`
	End           string  `json:"end"`
	Location      string  `json:"location"`
	Due           string  `json:"due"`
	EstMinutes    int     `json:"est_minutes"`
	Confidence    float64 `json:"confidence"`
	SourceMessage int     `json:"source_message"`
	Replaces      string  `json:"replaces"`
}

const systemPrompt = `You read one of the user's conversations, a chat (Signal or WhatsApp) or an email thread, and suggest calendar entries for the user. You only suggest; the user approves each one.

Suggest:
- "event": an appointment the user will attend, with a date and usually a time (doctor, meeting a friend, a party, a delivery slot).
- "task": something the user has to do, without a fixed time, maybe with a deadline ("send Anna the photos", "bring the drill back by Friday").

Only suggest what was agreed on or clearly stated. Not vague ideas ("we should meet sometime"), not plans the user isn't part of, not things already past, not questions still open.

Senders marked "(mailing list)" are shops, services, newsletters or club lists. Only suggest from them what the user bought, booked or signed up for (a ticket, an order, a reservation, an appointment) or, on a club list, what members are clearly expected at; never what is advertised.

Messages are numbered. Messages marked NEW have not been read before; older ones are only context. source_message must be the number of the NEW message the suggestion comes from (where it was agreed or confirmed).

Earlier suggestions from this chat are listed with an id. If a NEW message changes one of them (other time, place, title), give the complete changed item and set "replaces" to its id. Never repeat an earlier suggestion unchanged. Otherwise "replaces" is "".

Fields:
- title: short, in the chat's language, saying what and with whom ("Zahnarzt", "Kino mit Anna").
- start: for events, local time "YYYY-MM-DDTHH:MM", or "YYYY-MM-DD" if no time was given. "" for tasks.
- end: same format if known, else "".
- location: if mentioned, else "".
- due: for tasks, the deadline as "YYYY-MM-DD" or "YYYY-MM-DDTHH:MM", else "".
- est_minutes: for tasks, how long it will take; 0 for events.
- confidence: 0 to 1, how sure you are the user wants this in their calendar.

Resolve relative dates ("Thursday", "morgen", "next week") against the current date given. Answer with JSON only: {"items": [...]}, or {"items": []} if there is nothing.`

var responseFormat = json.RawMessage(`{"type": "json_schema", "json_schema": {"name": "suggestions", "strict": true, "schema": {
	"type": "object", "additionalProperties": false, "required": ["items"],
	"properties": {"items": {"type": "array", "items": {
		"type": "object", "additionalProperties": false,
		"required": ["kind", "title", "start", "end", "location", "due", "est_minutes", "confidence", "source_message", "replaces"],
		"properties": {
			"kind": {"type": "string", "enum": ["event", "task"]},
			"title": {"type": "string"},
			"start": {"type": "string"},
			"end": {"type": "string"},
			"location": {"type": "string"},
			"due": {"type": "string"},
			"est_minutes": {"type": "integer"},
			"confidence": {"type": "number"},
			"source_message": {"type": "integer"},
			"replaces": {"type": "string"}
		}}}}}}}`)

func buildPrompt(now time.Time, c chatState, msgs []promptMessage, existing []suggestion) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Now: %s\n", now.Format("Monday 2006-01-02 15:04 (MST)"))
	fmt.Fprintf(&b, "Chat: %q on %s\n\n", c.name, sourceName(c.source))
	if len(existing) > 0 {
		b.WriteString("Earlier suggestions from this chat:\n")
		for _, sg := range existing {
			when := sg.Start
			if sg.Kind == "task" {
				when = "due " + cmp.Or(sg.Due, "-")
			}
			fmt.Fprintf(&b, "- id %s: %s %q, %s (%s)\n", sg.UID, sg.Kind, sg.Title, when, sg.State)
		}
		b.WriteString("\n")
	}
	b.WriteString("Messages, oldest first:\n")
	for _, m := range msgs {
		sender := m.sender
		if m.fromMe {
			sender = "me (the user)"
		}
		mark := ""
		if m.isNew {
			mark = " NEW"
		}
		fmt.Fprintf(&b, "[%d]%s %s %s: %s\n", m.n, mark, m.at.Format("Mon 2006-01-02 15:04"), sender, truncate(m.text, msgMaxText))
	}
	return b.String()
}

// askModel sends one chat to the model. The answer is parsed here; whether
// its items make sense is checkItem's job.
func (s *server) askModel(ctx context.Context, prompt string) ([]modelItem, string, error) {
	body, err := json.Marshal(map[string]any{
		"model": s.msg.model,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": prompt},
		},
		"response_format":  responseFormat,
		"reasoning_effort": "low",
		"temperature":      0.2,
	})
	if err != nil {
		return nil, "E-MSG-LLM-ENCODE", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.msg.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, "E-MSG-LLM-REQUEST", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.msg.token)
	resp, err := s.msg.client.Do(req)
	if err != nil {
		return nil, "E-MSG-LLM-UNREACHABLE", fmt.Errorf("the model API could not be reached: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "E-MSG-LLM-READ", err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "E-MSG-LLM-HTTP", fmt.Errorf("the model API answered %s: %s", resp.Status, truncate(strings.TrimSpace(string(raw)), 300))
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &completion); err != nil || len(completion.Choices) == 0 {
		return nil, "E-MSG-LLM-RESPONSE", fmt.Errorf("unexpected answer from the model API: %s", truncate(string(raw), 300))
	}
	content := strings.TrimSpace(completion.Choices[0].Message.Content)
	log.Printf("msg: model answer (finish %s): %s", completion.Choices[0].FinishReason, truncate(content, 2000))
	// Models without enforced JSON like to wrap it in a code fence.
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	var answer struct {
		Items *[]modelItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(content), &answer); err != nil || answer.Items == nil {
		return nil, "E-MSG-LLM-JSON", fmt.Errorf("the model's answer is not the expected JSON: %s", truncate(content, 300))
	}
	return *answer.Items, "", nil
}

// ── suggestions ──────────────────────────────────────────────────────────────

type suggestion struct {
	UID, Source, Chat, ChatName string
	Kind                        string // event or task
	Title, Start, End, Location string // Start/End: "2006-01-02T15:04", or a date for all-day events
	Due                         string // tasks: a date or date-time, or ""
	Est                         int    // tasks: minutes
	Confidence                  float64
	Quote, Replaces, State      string
	Object                      string // approved: the calendar object
	updated                     bool   // saveSuggestions changed an open one instead of adding
}

const (
	layoutMinute = "2006-01-02T15:04"
	layoutDay    = "2006-01-02"
)

// parseLocal reads a model time: a date-time or just a date, in local time.
func parseLocal(s string) (t time.Time, allDay, ok bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{layoutMinute, "2006-01-02T15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, false, true
		}
	}
	if t, err := time.ParseInLocation(layoutDay, s, time.Local); err == nil {
		return t, true, true
	}
	return time.Time{}, false, false
}

// checkItem turns a model item into a suggestion, or says (code, reason) why
// it is dropped. It trusts nothing: the model may invent message numbers,
// ids, dates and kinds.
func (s *server) checkItem(it modelItem, now time.Time, c chatState, msgs []promptMessage, existing []suggestion) (suggestion, string, string) {
	if it.SourceMessage < 1 || it.SourceMessage > len(msgs) || !msgs[it.SourceMessage-1].isNew {
		return suggestion{}, "E-MSG-ITEM-SOURCE", fmt.Sprintf("source message %d is not one of the new messages", it.SourceMessage)
	}
	if it.Confidence < s.msg.minConfidence {
		return suggestion{}, "E-MSG-ITEM-CONFIDENCE", fmt.Sprintf("confidence %.2f is below %.2f", it.Confidence, s.msg.minConfidence)
	}
	title := truncate(strings.Join(strings.Fields(it.Title), " "), 200)
	if title == "" {
		return suggestion{}, "E-MSG-ITEM-TITLE", "no title"
	}
	src := msgs[it.SourceMessage-1]
	sum := sha256.Sum256([]byte(s.msg.user + "\x00" + c.source + "\x00" + c.chat + "\x00" + src.id))
	sg := suggestion{UID: hex.EncodeToString(sum[:10]), Source: c.source, Chat: c.chat, ChatName: c.name, Kind: it.Kind,
		Title: title, Location: truncate(strings.TrimSpace(it.Location), 200), Confidence: it.Confidence,
		Quote: truncate(src.text, 500), State: "open"}
	if i := slices.IndexFunc(existing, func(e suggestion) bool { return e.UID == it.Replaces }); i >= 0 {
		sg.Replaces = existing[i].UID
	}
	today := now.Format(layoutDay)

	switch it.Kind {
	case "event":
		start, allDay, ok := parseLocal(it.Start)
		if !ok {
			return suggestion{}, "E-MSG-ITEM-START", fmt.Sprintf("start %q is not a date or time", it.Start)
		}
		if (allDay && start.Format(layoutDay) < today) || (!allDay && start.Before(now)) {
			return suggestion{}, "E-MSG-ITEM-PAST", fmt.Sprintf("start %s is in the past", it.Start)
		}
		layout := layoutMinute
		if allDay {
			layout = layoutDay
		}
		sg.Start = start.Format(layout)
		// A broken end only loses the end, not the appointment.
		if end, endAllDay, ok := parseLocal(it.End); ok && endAllDay == allDay && !end.Before(start) && (allDay || end.After(start)) {
			sg.End = end.Format(layout)
		}
	case "task":
		if it.Due != "" {
			due, allDay, ok := parseLocal(it.Due)
			if !ok {
				return suggestion{}, "E-MSG-ITEM-DUE", fmt.Sprintf("due %q is not a date or time", it.Due)
			}
			if due.Format(layoutDay) < today {
				return suggestion{}, "E-MSG-ITEM-DUE-PAST", fmt.Sprintf("due %s is in the past", it.Due)
			}
			sg.Due = due.Format(layoutMinute)
			if allDay {
				sg.Due = due.Format(layoutDay)
			}
		}
		sg.Est = it.EstMinutes
		if sg.Est <= 0 {
			sg.Est = taskDefault
		}
		sg.Est = min(max(sg.Est, 5), 8*60)
	default:
		return suggestion{}, "E-MSG-ITEM-KIND", fmt.Sprintf("kind %q is neither event nor task", it.Kind)
	}
	return sg, "", ""
}

// saveSuggestions stores the round's suggestions and marks the chat's new
// messages read, in one transaction: a crash or retry can't duplicate them.
// A suggestion that replaces an open one changes it in place; one that
// replaces an approved one is new, and moves that entry when approved.
func (s *server) saveSuggestions(ctx context.Context, now time.Time, c chatState, list []suggestion) ([]suggestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var saved []suggestion
	for _, sg := range list {
		if sg.Replaces != "" {
			res, err := tx.ExecContext(ctx, `UPDATE msg_suggestions SET kind = ?, title = ?, starts = ?, ends = ?, location = ?, due = ?, est = ?, confidence = ?, quote = ?, updated = ?
				WHERE user = ? AND uid = ? AND state = 'open'`,
				sg.Kind, sg.Title, sg.Start, sg.End, sg.Location, sg.Due, sg.Est, sg.Confidence, sg.Quote, now.UnixNano(), s.msg.user, sg.Replaces)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				sg.UID, sg.Replaces, sg.updated = sg.Replaces, "", true
				saved = append(saved, sg)
				continue
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO msg_suggestions (user, uid, source, chat, chat_name, kind, title, starts, ends, location, due, est, confidence, quote, replaces, state, created, updated)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?) ON CONFLICT DO NOTHING`,
			s.msg.user, sg.UID, sg.Source, sg.Chat, sg.ChatName, sg.Kind, sg.Title, sg.Start, sg.End, sg.Location, sg.Due, sg.Est, sg.Confidence, sg.Quote, sg.Replaces, now.UnixNano(), now.UnixNano())
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			saved = append(saved, sg)
		} else {
			log.Printf("E-MSG-SAVE-EXISTS msg: suggestion %s %q already exists, kept the old one", sg.UID, sg.Title)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_state SET processed = ?, attempts = 0, retry_at = 0, error = '', error_at = 0 WHERE user = ? AND source = ? AND chat = ?`,
		c.lastReceived, s.msg.user, c.source, c.chat); err != nil {
		return nil, err
	}
	return saved, tx.Commit()
}

// expireSuggestions drops open suggestions whose time has passed.
func (s *server) expireSuggestions(ctx context.Context, now time.Time) {
	open, err := s.loadSuggestions(ctx, `state = 'open'`)
	if err != nil {
		log.Printf("E-MSG-EXPIRE-READ reading open suggestions: %v", err)
		return
	}
	for _, sg := range open {
		t, allDay, _ := parseLocal(cmp.Or(sg.Start, sg.Due))
		if t.IsZero() || (allDay && t.Format(layoutDay) >= now.Format(layoutDay)) || (!allDay && t.After(now)) {
			continue
		}
		log.Printf("msg: suggestion %s %q expired", sg.UID, sg.Title)
		s.mu.Lock()
		_, err := s.db.ExecContext(ctx, `UPDATE msg_suggestions SET state = 'expired', quote = '', updated = ? WHERE user = ? AND uid = ? AND state = 'open'`,
			now.UnixNano(), s.msg.user, sg.UID)
		s.mu.Unlock()
		if err != nil {
			log.Printf("E-MSG-EXPIRE-WRITE expiring suggestion %s: %v", sg.UID, err)
		}
	}
}

func (s *server) loadSuggestions(ctx context.Context, where string, args ...any) ([]suggestion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT uid, source, chat, chat_name, kind, title, starts, ends, location, due, est, confidence, quote, replaces, state, object
		FROM msg_suggestions WHERE user = ? AND `+where, append([]any{s.msg.user}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []suggestion
	for rows.Next() {
		var sg suggestion
		if err := rows.Scan(&sg.UID, &sg.Source, &sg.Chat, &sg.ChatName, &sg.Kind, &sg.Title, &sg.Start, &sg.End, &sg.Location,
			&sg.Due, &sg.Est, &sg.Confidence, &sg.Quote, &sg.Replaces, &sg.State, &sg.Object); err != nil {
			return nil, err
		}
		out = append(out, sg)
	}
	return out, rows.Err()
}

// when describes a suggestion's time for a notification.
func (sg suggestion) when() string {
	if sg.Kind == "task" {
		if sg.Due == "" {
			return "Task"
		}
		due, allDay, _ := parseLocal(sg.Due)
		if allDay {
			return "Task, due " + due.Format("Mon 2 Jan")
		}
		return "Task, due " + due.Format("Mon 2 Jan 15:04")
	}
	start, allDay, _ := parseLocal(sg.Start)
	if allDay {
		return start.Format("Mon 2 Jan")
	}
	return start.Format("Mon 2 Jan 15:04")
}

// eventTimes gives an event suggestion's date, start and end as the form
// shows them; start and end are "" for all-day events.
func (sg suggestion) eventTimes() (date, start, end string) {
	t, allDay, _ := parseLocal(sg.Start)
	date = t.Format(layoutDay)
	if allDay {
		return date, "", ""
	}
	// The form has one date: an end on another day falls back to an hour.
	if e, _, ok := parseLocal(sg.End); ok && e.Format(layoutDay) == date {
		end = e.Format("15:04")
	}
	return date, t.Format("15:04"), end
}

func sourceName(source string) string {
	switch source {
	case "signal":
		return "Signal"
	case "whatsapp":
		return "WhatsApp"
	case "mail":
		return "Email"
	}
	return source
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// ── placing tasks ────────────────────────────────────────────────────────────

type interval struct{ from, to time.Time }

// placeTask finds the first free slot of est within task hours, from now
// until the deadline (or taskHorizon days without one). If there is none it
// returns the latest start that still meets the deadline, and fits = false.
func placeTask(busy []interval, now, due time.Time, dueHasTime bool, est, hoursFrom, hoursTo time.Duration) (time.Time, bool) {
	// Wall-clock time of day, so DST days don't shift task hours.
	clock := func(day time.Time, offset time.Duration) time.Time {
		y, m, d := day.Date()
		return time.Date(y, m, d, 0, int(offset/time.Minute), 0, 0, day.Location())
	}
	roundUp := func(t time.Time) time.Time {
		day := clock(t, 0)
		return day.Add((t.Sub(day) + slotStep - 1).Truncate(slotStep))
	}
	earliest := roundUp(now)
	lastDay := clock(now, 0).AddDate(0, 0, taskHorizon)
	limit := clock(lastDay, hoursTo)
	if !due.IsZero() {
		lastDay = clock(due, 0)
		limit = clock(lastDay, hoursTo)
		if dueHasTime && due.Before(limit) {
			limit = due
		}
	}
	for day := clock(now, 0); !day.After(lastDay); day = day.AddDate(0, 0, 1) {
		end := clock(day, hoursTo)
		if limit.Before(end) {
			end = limit
		}
		t := earliest
		if open := clock(day, hoursFrom); t.Before(open) {
			t = open
		}
		for !t.Add(est).After(end) {
			i := slices.IndexFunc(busy, func(b interval) bool { return b.from.Before(t.Add(est)) && b.to.After(t) })
			if i < 0 {
				return t, true
			}
			t = roundUp(busy[i].to)
		}
	}
	// Too late or too full: as late as the deadline allows, but never past.
	if t := limit.Add(-est); t.After(earliest) {
		return t, false
	}
	return earliest, false
}

// busyTimes lists the timed events of the UI calendar. All-day events don't
// block time, and repeating ones are only counted on their first day, as
// recurrences aren't expanded anywhere in the server.
func (s *server) busyTimes(ctx context.Context, user string) ([]interval, error) {
	res := resource{kind: kCal, user: user, segs: []string{user, uiCal}}
	objs, err := s.children(ctx, res, true)
	if err != nil {
		return nil, err
	}
	var busy []interval
	for _, o := range objs {
		ev := parseEvent(o.obj.data)
		if ev.start.IsZero() || ev.allDay {
			continue
		}
		busy = append(busy, interval{ev.start, ev.ends()})
	}
	return busy, nil
}

// ── web UI ───────────────────────────────────────────────────────────────────

type suggestionView struct {
	UID, Kind, Title, Context, Quote, Note string
	Date, Start, End                       string // form values
	Update                                 bool
}

type sourceLine struct {
	Text string
	Down bool // the source is not connected
}

type suggestionsView struct {
	Enabled bool
	Items   []suggestionView
	Errors  []string
	Sources []sourceLine
	PollURL string
	OOB     bool
}

// loadSuggestionsView renders the open suggestions; tasks get the slot they
// would be placed in, each after the ones before it, so two tasks never
// propose the same time.
func (s *server) loadSuggestionsView(ctx context.Context, user string, now time.Time) (suggestionsView, error) {
	if s.msg == nil || user != s.msg.user {
		return suggestionsView{}, nil
	}
	v := suggestionsView{Enabled: true}
	version, err := s.suggestionsVersion(ctx)
	if err != nil {
		return v, err
	}
	v.PollURL = "/~/suggestions?v=" + version
	for _, st := range s.msg.statuses() {
		text, down := st.line()
		if text == "" {
			continue
		}
		v.Sources = append(v.Sources, sourceLine{text, down})
	}
	open, err := s.loadSuggestions(ctx, `state = 'open' ORDER BY created`)
	if err != nil {
		return v, err
	}
	var busy []interval
	if slices.ContainsFunc(open, func(sg suggestion) bool { return sg.Kind == "task" }) {
		if busy, err = s.busyTimes(ctx, user); err != nil {
			return v, err
		}
	}
	for _, sg := range open {
		view := suggestionView{UID: sg.UID, Kind: sg.Kind, Title: sg.Title, Quote: sg.Quote, Update: sg.Replaces != "",
			Context: sourceName(sg.Source) + " · " + sg.ChatName}
		if sg.Location != "" {
			view.Context += " · " + sg.Location
		}
		if sg.Kind == "event" {
			view.Date, view.Start, view.End = sg.eventTimes()
		} else {
			due, allDay, _ := parseLocal(sg.Due)
			est := time.Duration(sg.Est) * time.Minute
			at, fits := placeTask(busy, now, due, !allDay, est, s.msg.hoursFrom, s.msg.hoursTo)
			busy = append(busy, interval{at, at.Add(est)})
			view.Date, view.Start, view.End = at.Format(layoutDay), at.Format("15:04"), at.Add(est).Format("15:04")
			view.Note = fmt.Sprintf("Task, about %d min", sg.Est)
			if sg.Due != "" {
				view.Note += ", " + strings.TrimPrefix(sg.when(), "Task, ")
			}
			if !fits {
				view.Note += ". No free slot before the deadline, so it's placed at the deadline"
			}
		}
		if formInKernzeit(view.Date, view.Start, view.End) {
			view.Note = strings.TrimPrefix(view.Note+". ", ". ") + kernzeitNote
		}
		if sg.Replaces != "" {
			view.Note = strings.TrimPrefix(view.Note+". ", ". ") + s.replacedNote(ctx, user, sg.Replaces)
		}
		v.Items = append(v.Items, view)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT source, name, error, error_at FROM chat_state WHERE user = ? AND error != '' ORDER BY error_at DESC LIMIT 5`, user)
	if err != nil {
		return v, err
	}
	defer rows.Close()
	for rows.Next() {
		var source, name, msg string
		var at int64
		if err := rows.Scan(&source, &name, &msg, &at); err != nil {
			return v, err
		}
		v.Errors = append(v.Errors, fmt.Sprintf("%s · %s, %s: %s", sourceName(source), name, time.Unix(at, 0).Format("2 Jan 15:04"), msg))
	}
	return v, rows.Err()
}

// suggestionsVersion changes whenever the card would look different (apart
// from task slots moving with the calendar), so polls can answer 204.
func (s *server) suggestionsVersion(ctx context.Context) (string, error) {
	var count, updated, failing, errorAt int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(max(updated), 0) FROM msg_suggestions WHERE user = ? AND state = 'open'`, s.msg.user).Scan(&count, &updated)
	if err != nil {
		return "", err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(max(error_at), 0) FROM chat_state WHERE user = ? AND error != ''`, s.msg.user).Scan(&failing, &errorAt); err != nil {
		return "", err
	}
	version := fmt.Sprintf("%d-%d-%d-%d", count, updated, failing, errorAt)
	for _, st := range s.msg.statuses() {
		version += "-" + st.version()
	}
	return version, nil
}

func (s *server) renderSuggestions(w http.ResponseWriter, ctx context.Context, user, code string, extra ...string) {
	v, err := s.loadSuggestionsView(ctx, user, time.Now())
	if err != nil {
		uiError(w, http.StatusInternalServerError, code, err)
		return
	}
	render(w, "suggestions", v, extra...)
}

func (s *server) uiSuggestionsPoll(w http.ResponseWriter, r *http.Request, user string) {
	if s.msg == nil || user != s.msg.user {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	version, err := s.suggestionsVersion(r.Context())
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-MSG-UI-POLL", err)
		return
	}
	if r.FormValue("v") == version {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.renderSuggestions(w, r.Context(), user, "E-MSG-UI-POLL-LIST")
}

// uiApprove writes the suggestion, with the times from the form (the user may
// have changed them), into the calendar.
func (s *server) uiApprove(w http.ResponseWriter, r *http.Request, user string) {
	if s.msg == nil || user != s.msg.user {
		uiError(w, http.StatusNotFound, "E-MSG-UI-APPROVE-OFF", errors.New("suggestions from messages are not set up for this user"))
		return
	}
	ctx := r.Context()
	uid := r.FormValue("uid")
	found, err := s.loadSuggestions(ctx, `uid = ? AND state = 'open'`, uid)
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-MSG-UI-APPROVE-READ", err)
		return
	}
	if len(found) == 0 {
		uiError(w, http.StatusNotFound, "E-MSG-UI-APPROVE-GONE", errors.New("this suggestion was already approved, rejected or has expired; reload the page"))
		return
	}
	sg := found[0]
	summary := strings.TrimSpace(r.FormValue("summary"))
	if summary == "" {
		uiError(w, http.StatusUnprocessableEntity, "E-MSG-UI-APPROVE-SUMMARY", errors.New("the entry needs a title"))
		return
	}
	dtstart, dtend, status, code, err := formTimes(r)
	if err != nil {
		uiError(w, status, code, err)
		return
	}

	object, code, err := s.approve(ctx, user, sg, summary, dtstart, dtend)
	if err != nil {
		status := http.StatusInternalServerError
		if code == "E-MSG-UI-APPROVE-RACE" {
			status = http.StatusConflict
		}
		uiError(w, status, code, err)
		return
	}
	log.Printf("ui %s: approved suggestion %s %q as %s", user, sg.UID, summary, object)
	s.renderAfterDecision(w, ctx, user, pageViewOf(r.Header.Get("HX-Current-URL"), defaultMode(r)))
}

// approve writes the suggestion into the calendar, or, for one that moves an
// approved entry still there, retimes that entry: the user may have added
// alarms or notes to it since. It returns the object written.
func (s *server) approve(ctx context.Context, user string, sg suggestion, summary, dtstart, dtend string) (string, string, error) {
	now := time.Now()
	object := sg.UID + ".ics"
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//caldav-server//messages//EN\r\nBEGIN:VEVENT\r\n")
	b.WriteString("UID:" + sg.UID + "\r\n")
	b.WriteString("DTSTAMP:" + now.UTC().Format("20060102T150405Z") + "\r\n")
	b.WriteString(dtstart + "\r\n" + dtend + "\r\n")
	b.WriteString(foldLine("SUMMARY:" + escapeText(summary)))
	if sg.Location != "" {
		b.WriteString(foldLine("LOCATION:" + escapeText(sg.Location)))
	}
	b.WriteString(foldLine("DESCRIPTION:" + escapeText("Suggested from "+sourceName(sg.Source)+" ("+sg.ChatName+")")))
	if sg.Kind == "task" {
		// The coach may move this one; other events are fixed appointments.
		b.WriteString("X-COACH-FLEXIBLE:TRUE\r\n")
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	data := []byte(b.String())

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "E-MSG-UI-APPROVE-BEGIN", err
	}
	defer tx.Rollback()
	// Only missing if deleted over CalDAV a moment ago; it comes back on the next request.
	var ctag int64
	if err := tx.QueryRowContext(ctx, `SELECT ctag FROM calendars WHERE user = ? AND name = ?`, user, uiCal).Scan(&ctag); err != nil {
		return "", "E-MSG-UI-APPROVE-CAL", fmt.Errorf("the calendar is missing, reload the page: %w", err)
	}
	if sg.Replaces != "" {
		var oldObject string
		var oldData []byte
		err := tx.QueryRowContext(ctx, `SELECT o.name, o.data FROM msg_suggestions m JOIN objects o ON o.user = m.user AND o.cal = ? AND o.name = m.object
			WHERE m.user = ? AND m.uid = ? AND m.state = 'approved'`, uiCal, user, sg.Replaces).Scan(&oldObject, &oldData)
		switch {
		case err == nil:
			object, data = oldObject, retimeEvent(oldData, dtstart, dtend, summary, sg.Kind == "task")
		case errors.Is(err, sql.ErrNoRows):
			log.Printf("msg: the entry suggestion %s moves is gone, adding it as new", sg.Replaces)
		default:
			return "", "E-MSG-UI-APPROVE-OLD", err
		}
	}
	res, err := tx.ExecContext(ctx, `UPDATE msg_suggestions SET state = 'approved', object = ?, quote = '', updated = ? WHERE user = ? AND uid = ? AND state = 'open'`,
		object, now.UnixNano(), user, sg.UID)
	if err != nil {
		return "", "E-MSG-UI-APPROVE-STATE", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", "E-MSG-UI-APPROVE-RACE", errors.New("this suggestion was just decided elsewhere; reload the page")
	}
	if sg.Replaces != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE msg_suggestions SET state = 'replaced', updated = ? WHERE user = ? AND uid = ? AND state = 'approved'`,
			now.UnixNano(), user, sg.Replaces); err != nil {
			return "", "E-MSG-UI-APPROVE-REPLACED", err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO objects (user, cal, name, etag, modified, data) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user, cal, name) DO UPDATE SET etag = excluded.etag, modified = excluded.modified, data = excluded.data`,
		user, uiCal, object, etagOf(data), now.Unix(), data); err != nil {
		return "", "E-MSG-UI-APPROVE-WRITE", err
	}
	if err := bumpCtag(ctx, tx, user, uiCal); err != nil {
		return "", "E-MSG-UI-APPROVE-CTAG", err
	}
	if err := tx.Commit(); err != nil {
		return "", "E-MSG-UI-APPROVE-COMMIT", err
	}
	return object, "", nil
}

func (s *server) uiReject(w http.ResponseWriter, r *http.Request, user string) {
	if s.msg == nil || user != s.msg.user {
		uiError(w, http.StatusNotFound, "E-MSG-UI-REJECT-OFF", errors.New("suggestions from messages are not set up for this user"))
		return
	}
	if _, err := s.reject(r.Context(), user, r.FormValue("uid")); err != nil {
		uiError(w, http.StatusInternalServerError, "E-MSG-UI-REJECT", err)
		return
	}
	log.Printf("ui %s: rejected suggestion %s", user, r.FormValue("uid"))
	s.renderAfterDecision(w, r.Context(), user, pageViewOf(r.Header.Get("HX-Current-URL"), defaultMode(r)))
}

// reject drops an open suggestion; false if it wasn't open (any more).
func (s *server) reject(ctx context.Context, user, uid string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `UPDATE msg_suggestions SET state = 'rejected', quote = '', updated = ? WHERE user = ? AND uid = ? AND state = 'open'`,
		time.Now().UnixNano(), user, uid)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// renderAfterDecision answers with the suggestions card, plus the event list
// out of band so an approved entry shows at once, in the view the page shows.
func (s *server) renderAfterDecision(w http.ResponseWriter, ctx context.Context, user string, view uiView) {
	events, err := s.loadEvents(ctx, user, view)
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-MSG-UI-EVENTS", err)
		return
	}
	events.OOB = true
	var b bytes.Buffer
	if err := uiTemplates.ExecuteTemplate(&b, "events", events); err != nil {
		uiError(w, http.StatusInternalServerError, "E-MSG-UI-EVENTS-TEMPLATE", err)
		return
	}
	s.renderSuggestions(w, ctx, user, "E-MSG-UI-LIST", b.String(), clearError)
}

var _ = template.Must(uiTemplates.Parse(`
{{define "suggestions"}}{{if .Enabled}}<section id="suggestions" class="suggestions" hx-get="{{.PollURL}}" hx-trigger="every 30s" hx-swap="outerHTML"{{if .OOB}} hx-swap-oob="true"{{end}}>
{{if .Items}}<h2>Suggested from your messages</h2>
{{range .Items}}<form class="suggestion card" autocomplete="off" hx-post="/~/suggestions/approve" hx-target="#suggestions" hx-swap="outerHTML">
<input type="hidden" name="uid" value="{{.UID}}">
<p class="context">{{if .Update}}<strong>Change:</strong> {{end}}{{.Context}}{{if .Quote}} — “{{.Quote}}”{{end}}</p>
{{if .Note}}<p class="hint">{{.Note}}</p>{{end}}
<div class="fields">
<label class="title">Title<input name="summary" required value="{{.Title}}"></label>
<label class="date">Date<input name="date" type="date" required value="{{.Date}}"></label>
<label>Start<input name="start" type="time" value="{{.Start}}"></label>
<label>End<input name="end" type="time" value="{{.End}}"></label>
</div>
<div class="actions"><button type="button" class="secondary" hx-post="/~/suggestions/reject?uid={{.UID}}" hx-target="#suggestions" hx-swap="outerHTML">Reject</button><button class="primary">Approve</button></div>
</form>{{end}}{{end}}
{{range .Errors}}<p class="msg-error">{{.}}</p>{{end}}
{{range .Sources}}<p class="msg-status{{if .Down}} msg-error{{end}}">{{.Text}}</p>{{end}}
</section>{{end}}{{end}}
`))

// retimeEvent sets the times and title of the first VEVENT in data and keeps
// everything else (alarms, notes, other properties) as it is.
func retimeEvent(data []byte, dtstart, dtend, summary string, flexible bool) []byte {
	unfolded := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(string(data))
	var b strings.Builder
	depth, done := 0, false // depth inside the first VEVENT: 1 = its own properties
	for _, line := range strings.Split(strings.TrimRight(unfolded, "\r\n"), "\n") {
		line = strings.TrimRight(line, "\r")
		name, _, _ := strings.Cut(line, ":")
		name, _, _ = strings.Cut(strings.ToUpper(name), ";")
		switch {
		case done:
		case depth == 0 && strings.EqualFold(line, "BEGIN:VEVENT"):
			depth = 1
		case depth == 1 && strings.EqualFold(line, "END:VEVENT"):
			b.WriteString(dtstart + "\r\n" + dtend + "\r\n" + foldLine("SUMMARY:"+escapeText(summary)))
			if flexible {
				b.WriteString("X-COACH-FLEXIBLE:TRUE\r\n")
			}
			depth, done = 0, true
		case depth >= 1 && name == "BEGIN":
			depth++
		case depth > 1 && name == "END":
			depth--
		case depth == 1 && (name == "DTSTART" || name == "DTEND" || name == "DURATION" || name == "SUMMARY" || name == "X-COACH-FLEXIBLE"):
			continue
		}
		b.WriteString(foldLine(line))
	}
	return []byte(b.String())
}

// replacedNote says what a "Change:" suggestion changes: the entry's time now.
func (s *server) replacedNote(ctx context.Context, user, uid string) string {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT o.data FROM msg_suggestions m JOIN objects o ON o.user = m.user AND o.cal = ? AND o.name = m.object
		WHERE m.user = ? AND m.uid = ? AND m.state = 'approved'`, uiCal, user, uid).Scan(&data)
	if err != nil {
		return "The entry it changes is gone; approving adds a new one"
	}
	ev := parseEvent(data)
	clock, detail := ev.times()
	return "Moves “" + ev.summary + "” from " + strings.TrimSpace(ev.start.Format("Mon 2 Jan")+" "+clock+" "+detail)
}
