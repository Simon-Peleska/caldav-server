package main

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSignalCLI listens like `signal-cli daemon --socket`, sends lines to the
// first client and hangs up.
func fakeSignalCLI(t *testing.T, s *server, lines ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signal.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		for _, line := range lines {
			fmt.Fprintln(conn, line)
		}
	}()
	s.msg.signalSocket = path
	s.msg.signal = &sourceStatus{name: "Signal", since: time.Now()}
}

func receive(envelope string) string {
	return `{"jsonrpc":"2.0","method":"receive","params":{"envelope":` + envelope + `,"account":"+43660999"}}`
}

func fromAnna(ts int64, data string) string {
	return receive(fmt.Sprintf(`{"source":"+43660111","sourceNumber":"+43660111","sourceUuid":"uuid-anna","sourceName":"Anna","sourceDevice":1,"timestamp":%d,%s}`, ts, data))
}

func fromMyPhone(ts int64, sent string) string {
	return receive(fmt.Sprintf(`{"source":"+43660999","sourceNumber":"+43660999","sourceUuid":"uuid-me","sourceName":"Me","sourceDevice":1,"timestamp":%d,"syncMessage":{"sentMessage":%s}}`, ts, sent))
}

func readSignalUntilClosed(t *testing.T, s *server) {
	t.Helper()
	code, err := s.readSignal(context.Background())
	if code != "E-SIGNAL-CLOSED" {
		t.Fatalf("readSignal ended with %s %v, want E-SIGNAL-CLOSED", code, err)
	}
	s.msg.signal.failed(code, err)
}

func TestSignalMessagesReachTheModel(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	t0 := time.Now().Add(-time.Minute).UnixMilli()
	fakeSignalCLI(t, s,
		fromAnna(t0, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":"Zahnarzt morgen 15 Uhr?","expiresInSeconds":0,"viewOnce":false,"mentions":[],"attachments":[]}`, t0)),
		fromMyPhone(t0+1000, fmt.Sprintf(`{"destination":"+43660111","destinationNumber":"+43660111","destinationUuid":"uuid-anna","timestamp":%d,"message":"ja passt","expiresInSeconds":0,"viewOnce":false}`, t0+1000)),
		fromAnna(t0+2000, fmt.Sprintf(`"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"Zahnarzt morgen 16 Uhr?"}}`, t0, t0+2000)),
		fromAnna(t0+3000, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":"Grillen am Samstag","groupInfo":{"groupId":"Z3JvdXA=","groupName":"Familie","revision":3,"type":"DELIVER"}}`, t0+3000)),
		fromMyPhone(t0+4000, fmt.Sprintf(`{"timestamp":%d,"message":"bin dabei","groupInfo":{"groupId":"Z3JvdXA=","groupName":"Familie","revision":3,"type":"DELIVER"}}`, t0+4000)),
		// Nothing to read: a receipt, a reaction, a picture without text.
		fromAnna(t0+5000, fmt.Sprintf(`"receiptMessage":{"when":%d,"isDelivery":true,"isRead":false,"isViewed":false,"timestamps":[%d]}`, t0, t0)),
		fromAnna(t0+6000, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":null,"reaction":{"emoji":"👍","targetSentTimestamp":%d}}`, t0+6000, t0)),
		fromAnna(t0+7000, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"attachments":[{"contentType":"image/jpeg"}]}`, t0+7000)),
		`{"jsonrpc":"2.0","method":"receive","params":{"error":{"code":-1,"message":"ProtocolUntrustedIdentityException"},"account":"+43660999"}}`,
		`not json`,
		// signal-cli re-delivers after a restart.
		fromAnna(t0, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":"Zahnarzt morgen 15 Uhr?"}`, t0)),
	)
	readSignalUntilClosed(t, s)

	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM chat_messages WHERE user = 'alice'`).Scan(&n)
	if n != 5 {
		t.Errorf("%d messages stored, want 5", n)
	}
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	calls := model.calls()
	if len(calls) != 2 {
		t.Fatalf("model called %d times, want 2 (Anna, Familie)", len(calls))
	}
	prompts := strings.Join(calls, "\n----\n")
	for _, want := range []string{
		`Chat: "Anna" on Signal`, "Anna: Zahnarzt morgen 15 Uhr?", "me (the user): ja passt", "Anna: (edited) Zahnarzt morgen 16 Uhr?",
		`Chat: "Familie" on Signal`, "Anna: Grillen am Samstag", "me (the user): bin dabei",
	} {
		if !strings.Contains(prompts, want) {
			t.Errorf("prompts lack %q:\n%s", want, prompts)
		}
	}
	if strings.Count(prompts, "15 Uhr") != 1 {
		t.Errorf("re-delivered message is in the prompt twice:\n%s", prompts)
	}

	page := do(t, ts, "alice", "GET", "/~/", "").body
	for _, want := range []string{"Signal: not connected since", "last message", "E-SIGNAL-CLOSED"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(do(t, ts, "bob", "GET", "/~/", "").body, "Signal:") {
		t.Error("another user sees alice's Signal status")
	}
}

func TestSignalReceiveErrorsAreShown(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	s.msg.signal = &sourceStatus{name: "Signal", connected: true, since: time.Now()}
	s.handleSignalLine(context.Background(), []byte(`{"jsonrpc":"2.0","method":"receive","params":{"error":{"code":-1,"message":"ProtocolUntrustedIdentityException"},"account":"+43660999"}}`))
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, "Signal: connected since") || !strings.Contains(page, "E-SIGNAL-RECEIVE signal-cli could not receive a message") {
		t.Errorf("page doesn't show the receive error:\n%s", page)
	}
}

// A re-render would throw away a half-edited suggestion, so chatter alone must
// not make the page poll in a new card.
func TestSignalMessagesKeepThePollVersion(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	s.msg.signal = &sourceStatus{name: "Signal", connected: true, since: time.Now()}
	before, _ := s.suggestionsVersion(context.Background())
	t0 := time.Now().UnixMilli()
	s.handleSignalLine(context.Background(), []byte(fromAnna(t0, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":"hallo"}`, t0))))
	if after, _ := s.suggestionsVersion(context.Background()); after != before {
		t.Errorf("poll version changed from %s to %s on a chat message", before, after)
	}
}

func TestSignalChatNamesComeFromTheOtherSide(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	t0 := time.Now().UnixMilli()
	toAnna := func(ts int64) string {
		return fromMyPhone(ts, fmt.Sprintf(`{"destinationNumber":"+43660111","destinationUuid":"uuid-anna","timestamp":%d,"message":"hi %d"}`, ts, ts))
	}
	name := func() string {
		var name string
		if err := s.db.QueryRow(`SELECT name FROM chat_state WHERE user = 'alice' AND chat = 'uuid-anna'`).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}

	fakeSignalCLI(t, s, toAnna(t0))
	readSignalUntilClosed(t, s)
	if got := name(); got != "+43660111" {
		t.Errorf("chat the user started is named %q, want the number", got)
	}
	fakeSignalCLI(t, s, fromAnna(t0+1, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":"hallo"}`, t0+1)), toAnna(t0+2))
	readSignalUntilClosed(t, s)
	if got := name(); got != "Anna" {
		t.Errorf("chat is named %q after Anna wrote and the user answered, want Anna", got)
	}
}

func TestSignalUnreachable(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	s.msg.signalSocket = filepath.Join(t.TempDir(), "missing.sock")
	s.msg.signal = &sourceStatus{name: "Signal", since: time.Now()}
	before, _ := s.suggestionsVersion(context.Background())
	code, err := s.readSignal(context.Background())
	if code != "E-SIGNAL-CONNECT" {
		t.Fatalf("got %s %v, want E-SIGNAL-CONNECT", code, err)
	}
	s.msg.signal.failed(code, err)
	if after, _ := s.suggestionsVersion(context.Background()); after == before {
		t.Error("the poll version doesn't change with the Signal status, so the page wouldn't update")
	}
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, `msg-status msg-error`) || !strings.Contains(page, "E-SIGNAL-CONNECT signal-cli is not reachable") {
		t.Errorf("page doesn't show the connection error:\n%s", page)
	}
}
