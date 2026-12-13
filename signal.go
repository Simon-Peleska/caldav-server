package main

// Signal messages come from a signal-cli daemon linked to the user's account
// (`signal-cli daemon --socket`). It speaks JSON-RPC, one object per line, and
// sends every received message to each connection as a "receive"
// notification.
//
// With SIGNAL_NOTIFY_GROUP set, the server also writes into that group, on
// its own short connections: every new suggestion and every alarm. The user
// approves a suggestion there by reacting 👍 to it (or replying "ja"), and
// drops it with 👎 (or "nein").

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

func (s *server) signalLoop() {
	wait := time.Second
	for {
		began := time.Now()
		code, err := s.readSignal(context.Background())
		s.msg.signal.failed(code, err)
		if time.Since(began) > time.Minute {
			wait = time.Second
		}
		log.Printf("%s signal: %v; reconnecting in %s", code, err, wait)
		time.Sleep(wait)
		wait = min(wait*2, time.Minute)
	}
}

// readSignal connects to signal-cli and stores what it receives until the
// connection ends; the error says why it ended.
func (s *server) readSignal(ctx context.Context) (string, error) {
	path := s.msg.signalSocket
	conn, err := net.Dial("unix", path)
	if err != nil {
		return "E-SIGNAL-CONNECT", fmt.Errorf("signal-cli is not reachable at %s: %w", path, err)
	}
	defer conn.Close()
	log.Printf("signal: connected to %s", path)
	s.msg.signal.set(func(st *sourceStatus) { st.connected, st.since = true, time.Now() })
	r := bufio.NewReaderSize(conn, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return "E-SIGNAL-CLOSED", fmt.Errorf("signal-cli closed the connection: %w", err)
		}
		s.handleSignalLine(ctx, line)
	}
}

type signalData struct {
	Timestamp int64   `json:"timestamp"`
	Message   *string `json:"message"`
	GroupInfo *struct {
		GroupID   string `json:"groupId"`
		GroupName string `json:"groupName"`
	} `json:"groupInfo"`
	Reaction *struct {
		Emoji               string `json:"emoji"`
		TargetSentTimestamp int64  `json:"targetSentTimestamp"`
		IsRemove            bool   `json:"isRemove"`
	} `json:"reaction"`
	Quote *struct {
		ID int64 `json:"id"` // the quoted message's timestamp
	} `json:"quote"`
}

type signalEdit struct {
	DataMessage *signalData `json:"dataMessage"`
}

type signalEnvelope struct {
	SourceNumber string      `json:"sourceNumber"`
	SourceUUID   string      `json:"sourceUuid"`
	SourceName   string      `json:"sourceName"`
	DataMessage  *signalData `json:"dataMessage"`
	EditMessage  *signalEdit `json:"editMessage"`
	SyncMessage  *struct {
		// What the user sent from another device; the message fields sit
		// next to the destination ones.
		SentMessage *struct {
			DestinationNumber string      `json:"destinationNumber"`
			DestinationUUID   string      `json:"destinationUuid"`
			EditMessage       *signalEdit `json:"editMessage"`
			signalData
		} `json:"sentMessage"`
	} `json:"syncMessage"`
}

func (s *server) handleSignalLine(ctx context.Context, line []byte) {
	var note struct {
		Method string `json:"method"`
		Params struct {
			Envelope *signalEnvelope `json:"envelope"`
			Error    json.RawMessage `json:"error"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &note); err != nil {
		log.Printf("E-SIGNAL-JSON signal: unreadable line from signal-cli (%d bytes, not logged as it may hold message text): %v", len(line), err)
		return
	}
	if note.Method != "receive" {
		log.Printf("signal: ignoring %s", truncate(string(line), 300))
		return
	}
	if note.Params.Error != nil {
		err := fmt.Errorf("signal-cli could not receive a message: %s", truncate(string(note.Params.Error), 300))
		log.Printf("E-SIGNAL-RECEIVE signal: %v", err)
		s.msg.signal.set(func(st *sourceStatus) { st.err, st.errAt = "E-SIGNAL-RECEIVE "+err.Error(), time.Now() })
		return
	}
	if note.Params.Envelope == nil {
		return
	}
	if data, fromMe, inGroup := notifyGroupMessage(*note.Params.Envelope, s.msg.notifyGroup); inGroup {
		if !fromMe || data == nil {
			log.Printf("signal: ignoring an edit or someone else's message in %q", s.msg.notifyGroup)
			return
		}
		// Answering means sending, and signal-cli may wait to hand this
		// connection its next line until the send is done: don't block it.
		go s.handleReply(data)
		return
	}
	m, ok := signalMessage(*note.Params.Envelope)
	if !ok {
		return
	}
	if m.Chat == "" || m.Chat == "group:" {
		log.Printf("E-SIGNAL-NOCHAT signal: a message without sender or group id, skipped")
		return
	}
	s.msg.signal.set(func(st *sourceStatus) { st.lastMessage = time.Now() })
	if err := s.storeMessage(ctx, m); err != nil {
		log.Printf("E-SIGNAL-STORE signal: storing a message from %s: %v", m.ChatName, err)
		s.msg.signal.set(func(st *sourceStatus) { st.err, st.errAt = "E-SIGNAL-STORE "+err.Error(), time.Now() })
		return
	}
	log.Printf("signal: message in %s (%d chars)", m.ChatName, len(m.Text))
}

// signalMessage turns an envelope into a chat message. Envelopes without text
// (receipts, typing, reactions, attachments only) give false.
func signalMessage(env signalEnvelope) (chatMessage, bool) {
	m := chatMessage{Source: "signal", Sender: cmp.Or(env.SourceName, env.SourceNumber, env.SourceUUID)}
	data, edited := env.DataMessage, false
	if env.EditMessage != nil {
		data, edited = env.EditMessage.DataMessage, true
	}
	sent := env.SyncMessage
	if sent != nil && sent.SentMessage != nil {
		data, m.FromMe = &sent.SentMessage.signalData, true
		if sent.SentMessage.EditMessage != nil {
			data, edited = sent.SentMessage.EditMessage.DataMessage, true
		}
	}
	if data == nil || data.Message == nil || strings.TrimSpace(*data.Message) == "" {
		return m, false
	}
	m.Text, m.At = *data.Message, time.UnixMilli(data.Timestamp)
	if edited {
		m.Text = "(edited) " + m.Text
	}
	m.ID = cmp.Or(env.SourceUUID, env.SourceNumber) + ":" + strconv.FormatInt(data.Timestamp, 10)
	switch {
	case data.GroupInfo != nil:
		m.Chat, m.ChatName = "group:"+data.GroupInfo.GroupID, cmp.Or(data.GroupInfo.GroupName, "Signal group")
	case m.FromMe:
		to := sent.SentMessage
		m.Chat, m.ChatName = cmp.Or(to.DestinationUUID, to.DestinationNumber), cmp.Or(to.DestinationNumber, "unknown contact")
	default:
		m.Chat, m.ChatName = cmp.Or(env.SourceUUID, env.SourceNumber), m.Sender
	}
	return m, true
}

// ── notify group ─────────────────────────────────────────────────────────────

// signalReplyWindow is how long a suggestion can be answered on Signal.
const signalReplyWindow = 30 * 24 * time.Hour

var signalCallID atomic.Int64

// signalCall sends one JSON-RPC request to signal-cli on its own connection
// and returns the result. The connection also gets every received message;
// they are skipped.
func (s *server) signalCall(ctx context.Context, method string, params any) (json.RawMessage, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", s.msg.signalSocket)
	if err != nil {
		return nil, "E-SIGNAL-SEND-CONNECT", fmt.Errorf("signal-cli is not reachable at %s: %w", s.msg.signalSocket, err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	id := method + "-" + strconv.FormatInt(signalCallID.Add(1), 10)
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, "E-SIGNAL-SEND-ENCODE", err
	}
	if _, err := conn.Write(append(req, '\n')); err != nil {
		return nil, "E-SIGNAL-SEND-WRITE", fmt.Errorf("writing to signal-cli: %w", err)
	}
	r := bufio.NewReaderSize(conn, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, "E-SIGNAL-SEND-ANSWER", fmt.Errorf("signal-cli didn't answer %s: %w", method, err)
		}
		var answer struct {
			ID     any             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(line, &answer) != nil || answer.ID != id {
			continue
		}
		if answer.Error != nil {
			return nil, "E-SIGNAL-SEND-REFUSED", fmt.Errorf("signal-cli refused %s: %s", method, truncate(string(answer.Error), 300))
		}
		return answer.Result, "", nil
	}
}

// errMaybeSent marks a failed send that signal-cli may have posted anyway:
// the request went out, but the answer went missing or made no sense.
var errMaybeSent = errors.New("signal-cli may have posted it")

// sendToGroup writes text into the notify group and returns the message's
// timestamp, which reactions and replies to it refer to.
func (s *server) sendToGroup(ctx context.Context, text string) (int64, string, error) {
	raw, code, err := s.signalCall(ctx, "listGroups", map[string]any{})
	if err != nil {
		return 0, code, err
	}
	type group struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		IsMember bool   `json:"isMember"`
	}
	var groups []group
	if err := json.Unmarshal(raw, &groups); err != nil {
		return 0, "E-SIGNAL-GROUPS", fmt.Errorf("unexpected group list from signal-cli: %s", truncate(string(raw), 300))
	}
	i := slices.IndexFunc(groups, func(g group) bool { return g.Name == s.msg.notifyGroup && g.IsMember })
	if i < 0 {
		return 0, "E-SIGNAL-NOGROUP", fmt.Errorf("the linked Signal account is not in a group called %q", s.msg.notifyGroup)
	}
	// Anyone can add the user to a group of the same name; it must not get the quotes.
	if slices.ContainsFunc(groups[i+1:], func(g group) bool { return g.Name == s.msg.notifyGroup && g.IsMember }) {
		return 0, "E-SIGNAL-GROUP-AMBIGUOUS", fmt.Errorf("the linked Signal account is in more than one group called %q; leave or rename the others", s.msg.notifyGroup)
	}
	// notifySelf: the group is the user's own, so the phone would stay silent otherwise.
	raw, code, err = s.signalCall(ctx, "send", map[string]any{"groupId": groups[i].ID, "message": text, "notifySelf": true})
	if code == "E-SIGNAL-SEND-ANSWER" {
		return 0, code, fmt.Errorf("%w: %w", errMaybeSent, err)
	}
	if err != nil {
		return 0, code, err
	}
	var sent struct {
		Timestamp int64 `json:"timestamp"`
	}
	if json.Unmarshal(raw, &sent) != nil || sent.Timestamp == 0 {
		return 0, "E-SIGNAL-SEND-RESULT", fmt.Errorf("%w: unexpected send result from signal-cli: %s", errMaybeSent, truncate(string(raw), 300))
	}
	return sent.Timestamp, "", nil
}

// notifyOnSignal is sendToGroup for callers that only log a failure; it
// returns 0 then (and when there is no notify group).
func (s *server) notifyOnSignal(ctx context.Context, what, text string) int64 {
	if s.msg == nil || s.msg.notifyGroup == "" {
		return 0
	}
	ts, code, err := s.sendToGroup(ctx, text)
	if err != nil {
		log.Printf("%s signal: sending %s to %q: %v", code, what, s.msg.notifyGroup, err)
		s.msg.signal.set(func(st *sourceStatus) { st.err, st.errAt = code+" "+err.Error(), time.Now() })
		return 0
	}
	log.Printf("signal: sent %s to %q (%d)", what, s.msg.notifyGroup, ts)
	return ts
}

// announceOnSignal posts a new or changed suggestion and remembers which
// message it was, for the answer.
func (s *server) announceOnSignal(ctx context.Context, sg suggestion) {
	if s.msg.notifyGroup == "" {
		return
	}
	head := "📅 Suggested: "
	if sg.updated {
		head = "📅 Suggestion changed: "
	}
	text := head + sg.Title + "\n" + sg.when() + " · " + sourceName(sg.Source) + ", " + truncate(sg.ChatName, 80)
	if sg.Location != "" {
		text += " · " + sg.Location
	}
	if sg.Kind == "event" && formInKernzeit(sg.eventTimes()) {
		text += "\n⚠️ " + kernzeitNote
	}
	if sg.Replaces != "" {
		text += "\n" + s.replacedNote(ctx, s.msg.user, sg.Replaces)
	}
	if sg.Quote != "" {
		text += "\n“" + truncate(sg.Quote, 300) + "”"
	}
	text += "\n👍 adds it, 👎 drops it"
	ts := s.notifyOnSignal(ctx, "suggestion "+sg.UID, text)
	if ts == 0 {
		return
	}
	// Only the latest announcement of a changed suggestion can be answered: an
	// older one shows the old time.
	s.mu.Lock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM signal_sent WHERE user = ? AND uid = ?`, s.msg.user, sg.UID)
	if err == nil {
		_, err = s.db.ExecContext(ctx, `INSERT INTO signal_sent (user, ts, uid) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, s.msg.user, ts, sg.UID)
	}
	s.mu.Unlock()
	if err != nil {
		log.Printf("E-SIGNAL-SENT-STORE signal: remembering the message for suggestion %s: %v", sg.UID, err)
	}
}

// notifyGroupMessage says whether the envelope belongs to the notify group,
// whether the user wrote it (from their phone), and its data; edits are in
// the group too, but give no data.
func notifyGroupMessage(env signalEnvelope, group string) (data *signalData, fromMe, inGroup bool) {
	if group == "" {
		return nil, false, false
	}
	in := func(d *signalData) bool { return d != nil && d.GroupInfo != nil && d.GroupInfo.GroupName == group }
	if env.EditMessage != nil && in(env.EditMessage.DataMessage) {
		return nil, false, true
	}
	if env.SyncMessage != nil && env.SyncMessage.SentMessage != nil {
		sent := env.SyncMessage.SentMessage
		if sent.EditMessage != nil && in(sent.EditMessage.DataMessage) {
			return nil, true, true
		}
		return &sent.signalData, true, in(&sent.signalData)
	}
	return env.DataMessage, false, in(env.DataMessage)
}

// handleReply approves or drops the suggestion the user reacted or replied
// to in the notify group, and says what it did.
func (s *server) handleReply(data *signalData) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	user := s.msg.user
	var target int64
	var approve bool
	switch {
	case data.Reaction != nil:
		if data.Reaction.IsRemove {
			return
		}
		target = data.Reaction.TargetSentTimestamp
		switch {
		case strings.HasPrefix(data.Reaction.Emoji, "👍"):
			approve = true
		case strings.HasPrefix(data.Reaction.Emoji, "👎"):
		default:
			log.Printf("signal: ignoring reaction %s in %q", data.Reaction.Emoji, s.msg.notifyGroup)
			return
		}
	case data.Quote != nil && data.Message != nil:
		target = data.Quote.ID
		word := strings.ToLower(strings.TrimRight(strings.TrimSpace(*data.Message), ".!"))
		switch word {
		case "ja", "yes", "ok", "okay", "passt", "👍":
			approve = true
		case "nein", "no", "nö", "👎":
		default:
			s.notifyOnSignal(ctx, "help", "Reply with ja or nein, or react 👍 or 👎.")
			return
		}
	case data.Message != nil && strings.TrimSpace(*data.Message) != "":
		s.notifyOnSignal(ctx, "help", "React 👍 or 👎 to a suggestion to add or drop it.")
		return
	default:
		log.Printf("signal: ignoring a message without text in %q (a deletion, sticker or group change)", s.msg.notifyGroup)
		return
	}

	var uid string
	err := s.db.QueryRowContext(ctx, `SELECT uid FROM signal_sent WHERE user = ? AND ts = ?`, user, target).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		// Reacting to an alarm or to an answer is fine; a reply is a question.
		log.Printf("E-SIGNAL-REPLY-UNKNOWN signal: answer to message %d, which is no suggestion", target)
		if data.Reaction == nil {
			s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-UNKNOWN That message is no suggestion, or too old to answer.")
		}
		return
	}
	if err != nil {
		log.Printf("E-SIGNAL-REPLY-LOOKUP signal: finding the suggestion of message %d: %v", target, err)
		s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-LOOKUP Something went wrong, try it on the web page.")
		return
	}
	found, err := s.loadSuggestions(ctx, `uid = ?`, uid)
	if err == nil && len(found) == 0 {
		err = errors.New("it is gone from the database")
	}
	if err != nil {
		log.Printf("E-SIGNAL-REPLY-READ signal: reading suggestion %s: %v", uid, err)
		s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-READ Something went wrong, try it on the web page.")
		return
	}
	sg := found[0]
	if sg.State != "open" {
		log.Printf("E-SIGNAL-REPLY-DECIDED signal: suggestion %s %q is already %s", uid, sg.Title, sg.State)
		s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-DECIDED “"+sg.Title+"” is already "+sg.State+".")
		return
	}

	if !approve {
		rejected, err := s.reject(ctx, user, uid)
		if err != nil {
			log.Printf("E-SIGNAL-REPLY-REJECT signal: dropping suggestion %s: %v", uid, err)
			s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-REJECT Dropping “"+sg.Title+"” failed, try it on the web page.")
			return
		}
		if !rejected {
			log.Printf("E-SIGNAL-REPLY-RACE signal: suggestion %s %q was decided while dropping it", uid, sg.Title)
			s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-RACE “"+sg.Title+"” was just decided otherwise; check the web page.")
			return
		}
		log.Printf("signal: rejected suggestion %s %q", uid, sg.Title)
		s.notifyOnSignal(ctx, "confirmation", "❌ Dropped: "+sg.Title)
		return
	}

	// Without a form the times are what the web page would propose.
	var date, start, end string
	fits := true
	if sg.Kind == "event" {
		date, start, end = sg.eventTimes()
	} else {
		busy, err := s.busyTimes(ctx, user)
		if err != nil {
			log.Printf("E-SIGNAL-REPLY-BUSY signal: reading the calendar to place %s: %v", uid, err)
			s.notifyOnSignal(ctx, "error", "E-SIGNAL-REPLY-BUSY Adding “"+sg.Title+"” failed, try it on the web page.")
			return
		}
		due, allDay, _ := parseLocal(sg.Due)
		est := time.Duration(sg.Est) * time.Minute
		var at time.Time
		at, fits = placeTask(busy, time.Now(), due, !allDay, est, s.msg.hoursFrom, s.msg.hoursTo)
		date, start, end = at.Format(layoutDay), at.Format("15:04"), at.Add(est).Format("15:04")
	}
	dtstart, dtend, code, err := entryTimes(date, start, end)
	if err == nil {
		_, code, err = s.approve(ctx, user, sg, sg.Title, dtstart, dtend)
	}
	if err != nil {
		log.Printf("%s signal: approving suggestion %s: %v", code, uid, err)
		answer := code + " Adding “" + sg.Title + "” failed, try it on the web page."
		if code == "E-MSG-UI-APPROVE-RACE" {
			answer = code + " “" + sg.Title + "” was just decided otherwise; check the web page."
		}
		s.notifyOnSignal(ctx, "error", answer)
		return
	}
	day, _ := time.ParseInLocation(layoutDay, date, time.Local)
	when := day.Format("Mon 2 Jan")
	if start != "" {
		when += " " + start
	}
	if end != "" {
		when += "–" + end
	}
	log.Printf("signal: approved suggestion %s %q", uid, sg.Title)
	if !fits {
		when += " (no free slot before the deadline, so at the deadline)"
	}
	if formInKernzeit(date, start, end) {
		when += "\n⚠️ " + kernzeitNote
	}
	s.notifyOnSignal(ctx, "confirmation", "✅ Added: "+sg.Title+", "+when)
}
