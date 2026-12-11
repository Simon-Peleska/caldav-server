package main

// Signal messages come from a signal-cli daemon linked to the user's account
// (`signal-cli daemon --socket`). It speaks JSON-RPC, one object per line, and
// sends every received message to each connection as a "receive"
// notification. This side only listens; it never sends.

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// signalStatus is what the web UI shows about the connection.
type signalStatus struct {
	mu          sync.Mutex
	connected   bool
	since       time.Time // connected or disconnected since
	lastMessage time.Time
	err         string // code and message of the last error
	errAt       time.Time
}

func (st *signalStatus) set(f func(st *signalStatus)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	f(st)
}

func (st *signalStatus) failed(code string, err error) {
	st.set(func(st *signalStatus) {
		if st.connected || st.since.IsZero() {
			st.since = time.Now()
		}
		st.connected = false
		st.err, st.errAt = code+" "+err.Error(), time.Now()
	})
}

// line describes the status for the UI, and whether it is a problem.
func (st *signalStatus) line() (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	text := "Signal: not connected since " + st.since.Format("2 Jan 15:04")
	if st.connected {
		text = "Signal: connected since " + st.since.Format("2 Jan 15:04")
	}
	if !st.lastMessage.IsZero() {
		text += " · last message " + st.lastMessage.Format("2 Jan 15:04")
	}
	if st.err != "" {
		text += " · last error " + st.errAt.Format("2 Jan 15:04") + ": " + st.err
	}
	return text, !st.connected
}

// version changes with the connection and errors, but not with every message:
// a re-render would throw away what the user is typing into a suggestion.
func (st *signalStatus) version() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return fmt.Sprintf("%t-%d-%d", st.connected, st.since.UnixNano(), st.errAt.UnixNano())
}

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
	s.msg.signal.set(func(st *signalStatus) { st.connected, st.since = true, time.Now() })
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
		s.msg.signal.set(func(st *signalStatus) { st.err, st.errAt = "E-SIGNAL-RECEIVE "+err.Error(), time.Now() })
		return
	}
	if note.Params.Envelope == nil {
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
	s.msg.signal.set(func(st *signalStatus) { st.lastMessage = time.Now() })
	if err := s.storeMessage(ctx, m); err != nil {
		log.Printf("E-SIGNAL-STORE signal: storing a message from %s: %v", m.ChatName, err)
		s.msg.signal.set(func(st *signalStatus) { st.err, st.errAt = "E-SIGNAL-STORE "+err.Error(), time.Now() })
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
