package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// fakeDaemon answers listGroups and send like signal-cli, on any number of
// connections, and hands every sent message to the test.
type fakeDaemon struct {
	sent   chan signalSend
	ts     atomic.Int64
	groups []map[string]any // what listGroups answers; change it only between sends
}

type signalSend struct {
	ts         int64
	groupID    string
	text       string
	notifySelf bool
}

const kalenderID = "a2FsZW5kZXI="

func fakeSignalDaemon(t *testing.T, s *server) *fakeDaemon {
	t.Helper()
	path := filepath.Join(t.TempDir(), "signal.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f := &fakeDaemon{sent: make(chan signalSend, 20), groups: []map[string]any{
		{"id": "ZmFtaWxpZQ==", "name": "Familie", "isMember": true}, {"id": kalenderID, "name": "Kalender", "isMember": true}}}
	f.ts.Store(time.Now().UnixMilli())
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				// Every connection gets the received messages too.
				fmt.Fprintln(conn, fromAnna(1, `"dataMessage":{"timestamp":1,"message":"noise"}`))
				lines := bufio.NewScanner(conn)
				for lines.Scan() {
					var req struct {
						ID     string `json:"id"`
						Method string `json:"method"`
						Params struct {
							GroupID    string `json:"groupId"`
							Message    string `json:"message"`
							NotifySelf bool   `json:"notifySelf"`
						} `json:"params"`
					}
					if err := json.Unmarshal(lines.Bytes(), &req); err != nil {
						t.Errorf("fake signal-cli got %q: %v", lines.Text(), err)
						return
					}
					var result any
					switch req.Method {
					case "listGroups":
						result = f.groups
					case "send":
						ts := f.ts.Add(1000)
						f.sent <- signalSend{ts, req.Params.GroupID, req.Params.Message, req.Params.NotifySelf}
						result = map[string]any{"timestamp": ts, "results": []any{}}
					}
					b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
					fmt.Fprintln(conn, string(b))
				}
			}()
		}
	}()
	s.msg.signalSocket = path
	s.msg.signal = &sourceStatus{name: "Signal", connected: true, since: time.Now()}
	s.msg.notifyGroup = "Kalender"
	return f
}

func (f *fakeDaemon) next(t *testing.T) signalSend {
	t.Helper()
	select {
	case m := <-f.sent:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was sent to Signal")
		return signalSend{}
	}
}

func (f *fakeDaemon) expectNothing(t *testing.T) {
	t.Helper()
	select {
	case m := <-f.sent:
		t.Fatalf("unexpected message to Signal: %q", m.text)
	default:
	}
}

// inKalender is what signal-cli reports for something the user did in the
// Kalender group on their phone.
func inKalender(ts int64, fields string) string {
	return fromMyPhone(ts, fmt.Sprintf(`{"timestamp":%d,%s,"groupInfo":{"groupId":"%s","groupName":"Kalender","revision":1,"type":"DELIVER"}}`, ts, fields, kalenderID))
}

func TestSignalNotifyGroupApprovals(t *testing.T) {
	s, _, model := newMsgTestServer(t)
	f := fakeSignalDaemon(t, s)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1)
	reply := func(line string) string {
		t.Helper()
		s.handleSignalLine(ctx, []byte(line))
		return f.next(t).text
	}

	store(t, s, "anna", "1", "Anna", "Zahnarzt morgen um 15 Uhr, und bringst du Kuchen mit?", false)
	model.answer(items(item("event", "Zahnarzt", tomorrow.Format("2006-01-02")+"T15:00", "", 1, ""),
		item("task", "Fotos an Anna schicken", "", "", 1, ""), item("task", "Kuchen backen", "", "", 1, "")))
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	event, photos, cake := f.next(t), f.next(t), f.next(t)
	if event.groupID != kalenderID || !event.notifySelf {
		t.Errorf("sent to group %q with notifySelf %t, want the Kalender group and true", event.groupID, event.notifySelf)
	}
	for _, want := range []string{"📅 Suggested: Zahnarzt\n", tomorrow.Format("Mon 2 Jan") + " 15:00 · Signal, Anna", "“Zahnarzt morgen um 15 Uhr", "👍 adds it, 👎 drops it"} {
		if !strings.Contains(event.text, want) {
			t.Errorf("announcement lacks %q:\n%s", want, event.text)
		}
	}
	if !strings.HasPrefix(photos.text, "📅 Suggested: Fotos an Anna schicken\nTask · ") || !strings.HasPrefix(cake.text, "📅 Suggested: Kuchen backen") {
		t.Errorf("task announcements:\n%s\n%s", photos.text, cake.text)
	}
	open := suggestionsIn(t, s, `state = 'open' ORDER BY created, uid`)
	uidOf := func(title string) string {
		for _, sg := range open {
			if sg.Title == title {
				return sg.UID
			}
		}
		t.Fatalf("no suggestion %q", title)
		return ""
	}

	got := reply(inKalender(f.ts.Load()+1, fmt.Sprintf(`"message":null,"reaction":{"emoji":"👍","targetAuthorNumber":"+43660999","targetSentTimestamp":%d,"isRemove":false}`, event.ts)))
	if want := "✅ Added: Zahnarzt, " + tomorrow.Format("Mon 2 Jan") + " 15:00"; got != want {
		t.Errorf("answer to 👍 is %q, want %q", got, want)
	}
	if data := calendarObject(t, s, uidOf("Zahnarzt")+".ics"); !strings.Contains(data, "DTSTART:"+tomorrow.Format("20060102")+"T150000") || !strings.Contains(data, "SUMMARY:Zahnarzt") {
		t.Errorf("approved event:\n%s", data)
	}

	got = reply(inKalender(f.ts.Load()+1, fmt.Sprintf(`"message":"Ja!","quote":{"id":%d,"author":"+43660999","text":"📅 Suggested: Fotos an Anna schicken"}`, photos.ts)))
	if !strings.HasPrefix(got, "✅ Added: Fotos an Anna schicken, ") {
		t.Errorf("answer to ja is %q", got)
	}
	if data := calendarObject(t, s, uidOf("Fotos an Anna schicken")+".ics"); !strings.Contains(data, "X-COACH-FLEXIBLE:TRUE") {
		t.Errorf("an approved task isn't flexible:\n%s", data)
	}

	got = reply(inKalender(f.ts.Load()+1, fmt.Sprintf(`"message":"Nein.","quote":{"id":%d}`, cake.ts)))
	if got != "❌ Dropped: Kuchen backen" {
		t.Errorf("answer to nein is %q", got)
	}
	states := map[string]string{}
	for _, sg := range suggestionsIn(t, s, `1 = 1`) {
		states[sg.Title] = sg.State
	}
	if states["Zahnarzt"] != "approved" || states["Fotos an Anna schicken"] != "approved" || states["Kuchen backen"] != "rejected" {
		t.Errorf("states after answering: %v", states)
	}

	// Answering again, answering something else, or just chatting.
	if got := reply(inKalender(f.ts.Load()+1, fmt.Sprintf(`"message":null,"reaction":{"emoji":"👎","targetSentTimestamp":%d,"isRemove":false}`, event.ts))); got != "E-SIGNAL-REPLY-DECIDED “Zahnarzt” is already approved." {
		t.Errorf("answer to a second reaction is %q", got)
	}
	if got := reply(inKalender(f.ts.Load()+1, `"message":"ja","quote":{"id":42}`)); !strings.HasPrefix(got, "E-SIGNAL-REPLY-UNKNOWN ") {
		t.Errorf("answer to a reply to an unknown message is %q", got)
	}
	if got := reply(inKalender(f.ts.Load()+1, fmt.Sprintf(`"message":"vielleicht","quote":{"id":%d}`, cake.ts))); !strings.HasPrefix(got, "Reply with ja or nein") {
		t.Errorf("answer to an unclear reply is %q", got)
	}
	if got := reply(inKalender(f.ts.Load()+1, `"message":"hallo"`)); !strings.HasPrefix(got, "React 👍 or 👎") {
		t.Errorf("answer to plain text is %q", got)
	}

	// Reacting to an alarm, taking a reaction back, and other members' messages stay unanswered.
	for _, data := range []string{
		`{"timestamp":1,"reaction":{"emoji":"👍","targetSentTimestamp":42,"isRemove":false}}`,
		fmt.Sprintf(`{"timestamp":1,"reaction":{"emoji":"👍","targetSentTimestamp":%d,"isRemove":true}}`, cake.ts),
		fmt.Sprintf(`{"timestamp":1,"reaction":{"emoji":"🎉","targetSentTimestamp":%d,"isRemove":false}}`, cake.ts),
	} {
		var d signalData
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			t.Fatal(err)
		}
		s.handleReply(&d)
	}
	t0 := time.Now().UnixMilli()
	group := fmt.Sprintf(`"groupInfo":{"groupId":"%s","groupName":"Kalender"}`, kalenderID)
	for _, line := range []string{
		fromAnna(t0, fmt.Sprintf(`"dataMessage":{"timestamp":%d,"message":"ja",%s}`, t0, group)),
		fromAnna(t0+1, fmt.Sprintf(`"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"Zahnarzt morgen 9 Uhr",%s}}`, t0, t0+1, group)),
		fromMyPhone(t0+2, fmt.Sprintf(`{"timestamp":%d,"editMessage":{"targetSentTimestamp":%d,"dataMessage":{"timestamp":%d,"message":"Kino morgen 20 Uhr",%s}}}`, t0+2, t0, t0+2, group)),
	} {
		s.handleSignalLine(ctx, []byte(line))
	}
	// A deletion or sticker has no text; it gets no help message (synchronous, so expectNothing sees a reply).
	var deletion signalData
	if err := json.Unmarshal([]byte(`{"timestamp":1,"remoteDelete":{"timestamp":5}}`), &deletion); err != nil {
		t.Fatal(err)
	}
	s.handleReply(&deletion)
	f.expectNothing(t)
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM chat_messages WHERE chat = ?`, "group:"+kalenderID).Scan(&n)
	if n != 0 {
		t.Errorf("%d messages from the Kalender group were stored for suggestions", n)
	}
}

func TestSignalNotifyGroupAlarms(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	f := fakeSignalDaemon(t, s)
	for user, summary := range map[string]string{"alice": "Dentist", "bob": "Bob's"} {
		data := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:x\r\nSUMMARY:" + summary + "\r\nDTSTART:20990304T100000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		expectStatus(t, "put", do(t, ts, user, "PUT", "/"+user+"/calendar/x.ics", data), http.StatusCreated)
	}
	s.notifyDue(context.Background(), time.Date(2099, 3, 4, 10, 0, 30, 0, time.Local))
	if got := f.next(t).text; got != "⏰ Dentist\nToday · 10:00" {
		t.Errorf("alarm on Signal is %q", got)
	}
	f.expectNothing(t)
}

func TestSignalNotifyGroupNeedsSocket(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSG_USER", "alice")
	t.Setenv("INFERENCE_TOKEN_FILE", tokenFile)
	t.Setenv("SIGNAL_SOCKET", "")
	t.Setenv("SIGNAL_NOTIFY_GROUP", "Kalender")
	if _, err := loadMsgConfig(); err == nil || !strings.Contains(err.Error(), "SIGNAL_NOTIFY_GROUP") {
		t.Errorf("config without a socket: %v", err)
	}
}

func TestSignalNotifyGroupMissing(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	f := fakeSignalDaemon(t, s)
	s.msg.notifyGroup = "Kalendar"
	if got := s.notifyOnSignal(context.Background(), "test", "hallo"); got != 0 {
		t.Errorf("sent to a group the account isn't in (%d)", got)
	}
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, `E-SIGNAL-NOGROUP the linked Signal account is not in a group called &#34;Kalendar&#34;`) {
		t.Errorf("page doesn't show the missing group:\n%s", page)
	}
	s.msg.notifyGroup = "Familie"
	f.groups = append(f.groups, map[string]any{"id": "Zm9yZWlnbg==", "name": "Familie", "isMember": true})
	s.notifyOnSignal(context.Background(), "test", "hallo")
	if page := do(t, ts, "alice", "GET", "/~/", "").body; !strings.Contains(page, "E-SIGNAL-GROUP-AMBIGUOUS") {
		t.Errorf("page doesn't show the second group of the same name:\n%s", page)
	}
	f.expectNothing(t)
	s.msg.signalSocket = filepath.Join(t.TempDir(), "gone.sock")
	s.notifyOnSignal(context.Background(), "test", "hallo")
	if page := do(t, ts, "alice", "GET", "/~/", "").body; !strings.Contains(page, "E-SIGNAL-SEND-CONNECT signal-cli is not reachable") {
		t.Errorf("page doesn't show the unreachable daemon:\n%s", page)
	}
}

func TestSignalWarnsAboutKernzeit(t *testing.T) {
	s, _, model := newMsgTestServer(t)
	f := fakeSignalDaemon(t, s)
	ctx := context.Background()
	day := nextWorkday(time.Now())
	store(t, s, "anna", "1", "Anna", "Elternsprechtag um 11?", false)
	model.answer(items(item("event", "Elternsprechtag", day.Format("2006-01-02")+"T11:00", "", 1, "")))
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	event := f.next(t)
	if !strings.Contains(event.text, "⚠️ "+kernzeitNote) {
		t.Errorf("announcement lacks the Kernzeit warning:\n%s", event.text)
	}
	s.handleSignalLine(ctx, []byte(inKalender(f.ts.Load()+1, fmt.Sprintf(`"message":null,"reaction":{"emoji":"👍","targetSentTimestamp":%d,"isRemove":false}`, event.ts))))
	if got := f.next(t).text; !strings.HasPrefix(got, "✅ Added: Elternsprechtag") || !strings.Contains(got, "⚠️ "+kernzeitNote) {
		t.Errorf("answer to 👍 is %q", got)
	}
}
