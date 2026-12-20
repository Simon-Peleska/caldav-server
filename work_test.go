package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeMail struct{ from, to, raw string }

// fakeSMTP is an SMTP server with STARTTLS and a self-signed certificate on
// loopback, like Proton Mail Bridge's. A mail is in mails before its DATA is
// answered, so it is there once the sender returns.
type fakeSMTP struct {
	mails       chan fakeMail
	rejectLogin atomic.Bool
	sessions    atomic.Int32
}

func newFakeSMTP(t *testing.T, s *server) *fakeSMTP {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"127.0.0.1"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f := &fakeSMTP{mails: make(chan fakeMail, 20)}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go f.serve(conn, cert)
		}
	}()
	s.msg.workEmail, s.msg.mailSMTP, s.msg.mailUser, s.msg.mailPass = "me@work.example", l.Addr().String(), "me@proton.me", "bridge-pass"
	s.msg.work = &sourceStatus{name: "Work email", since: time.Now(), connected: true}
	return f
}

func (f *fakeSMTP) serve(conn net.Conn, cert tls.Certificate) {
	f.sessions.Add(1)
	defer func() { conn.Close() }()
	r := bufio.NewReader(conn)
	say := func(line string) { io.WriteString(conn, line+"\r\n") }
	say("220 fake ESMTP")
	secure := false
	var m fakeMail
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			if secure {
				say("250-fake")
				say("250 AUTH PLAIN")
			} else {
				say("250-fake")
				say("250 STARTTLS")
			}
		case "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
			conn, r, secure = tc, bufio.NewReader(tc), true
		case "AUTH":
			creds, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(arg, "PLAIN "))
			if !secure || f.rejectLogin.Load() || string(creds) != "\x00me@proton.me\x00bridge-pass" {
				say("535 authentication failed")
				continue
			}
			say("235 ok")
		case "MAIL":
			m = fakeMail{from: strings.Trim(strings.TrimPrefix(arg, "FROM:"), "<>")}
			say("250 ok")
		case "RCPT":
			m.to = strings.Trim(strings.TrimPrefix(arg, "TO:"), "<>")
			say("250 ok")
		case "DATA":
			say("354 go ahead")
			var raw strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				raw.WriteString(strings.TrimPrefix(l, "."))
			}
			m.raw = raw.String()
			f.mails <- m
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("502 unknown")
		}
	}
}

// next returns the parts of the next mail: its subject, the text, the
// calendar part and the attachment, decoded.
func (f *fakeSMTP) next(t *testing.T) (subject, text, calendar, attachment string) {
	t.Helper()
	var m fakeMail
	select {
	case m = <-f.mails:
	default:
		t.Fatal("no mail was sent")
	}
	if m.from != "me@proton.me" || m.to != "me@work.example" {
		t.Fatalf("mail from %q to %q", m.from, m.to)
	}
	msg, err := netmail.ReadMessage(strings.NewReader(m.raw))
	if err != nil {
		t.Fatal(err)
	}
	subject, _ = new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	// mixed(alternative(text, calendar), attachment), as Outlook wants it.
	mixed := multipart.NewReader(msg.Body, params["boundary"])
	first, err := mixed.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ = mime.ParseMediaType(first.Header.Get("Content-Type"))
	alternative := multipart.NewReader(first, params["boundary"])
	decode := func(r *multipart.Reader, wantType string) (string, *multipart.Part) {
		t.Helper()
		p, err := r.NextPart()
		if err != nil || !strings.HasPrefix(p.Header.Get("Content-Type"), wantType) {
			t.Fatalf("expected a %s part, got %v (%v)", wantType, p, err)
		}
		data, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
		return string(data), p
	}
	text, _ = decode(alternative, "text/plain")
	calendar, _ = decode(alternative, "text/calendar")
	attachment, p := decode(mixed, "application/ics")
	if p.FileName() != "invite.ics" {
		t.Fatalf("attachment named %q", p.FileName())
	}
	return subject, text, calendar, attachment
}

func (f *fakeSMTP) expectNothing(t *testing.T) {
	t.Helper()
	select {
	case m := <-f.mails:
		t.Fatalf("unexpected mail:\n%s", m.raw)
	default:
	}
}

// nextWorkday is the first workday after now.
func nextWorkday(now time.Time) time.Time {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, 1)
	for !workday(day) {
		day = day.AddDate(0, 0, 1)
	}
	return day
}

func putTimed(t *testing.T, ts *httptest.Server, name, summary string, start, end time.Time, extra ...string) {
	t.Helper()
	path := "/alice/calendar/" + name + ".ics"
	if cal, file, ok := strings.Cut(name, "/"); ok {
		path, name = "/alice/"+cal+"/"+file+".ics", file
	}
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + name + "\r\nSUMMARY:" + summary +
		"\r\nLOCATION:Praxis\\, Wien\r\nDTSTART:" + start.Format("20060102T150405") + "\r\nDTEND:" + end.Format("20060102T150405") + "\r\n"
	for _, line := range extra {
		body += line + "\r\n"
	}
	body += "END:VEVENT\r\nEND:VCALENDAR\r\n"
	got := do(t, ts, "alice", "PUT", path, body)
	if got.status != http.StatusCreated && got.status != http.StatusNoContent {
		t.Fatalf("PUT %s: %d %s", name, got.status, got.body)
	}
}

func TestWorkHoursAppointmentsAreMailed(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	smtp := newFakeSMTP(t, s)
	now := time.Now()
	day := nextWorkday(now)
	at := func(hour, minute int) time.Time {
		return day.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
	}
	saturday := day
	for saturday.Weekday() != time.Saturday {
		saturday = saturday.AddDate(0, 0, 1)
	}

	putTimed(t, ts, "dentist", "Zahnarzt", at(15, 0), at(16, 0))
	putTimed(t, ts, "meeting", "Elternabend", at(11, 0), at(12, 0)) // in Kernzeit: mailed as well
	putTimed(t, ts, "dinner", "Abendessen", at(19, 0), at(21, 0))
	putTimed(t, ts, "weekend", "Flohmarkt", saturday.Add(10*time.Hour), saturday.Add(12*time.Hour))
	putTimed(t, ts, "past", "Gestern", now.Add(-26*time.Hour), now.Add(-25*time.Hour))
	putTimed(t, ts, "task", "Steuererklärung", at(9, 0), at(10, 0), "X-COACH-FLEXIBLE:TRUE")
	putTimed(t, ts, "free", "Webinar nebenbei", at(13, 0), at(14, 0), "TRANSP:TRANSPARENT")
	putTimed(t, ts, "called-off", "Abgesagt", at(13, 0), at(14, 0), "STATUS:CANCELLED")
	expectStatus(t, "other calendar", do(t, ts, "alice", "MKCALENDAR", "/alice/partner/", ""), http.StatusCreated)
	putTimed(t, ts, "partner/meeting", "Partners Meeting", at(10, 0), at(11, 0))
	expectStatus(t, "series", do(t, ts, "alice", "PUT", "/alice/calendar/work.ics",
		"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:work\r\nSUMMARY:Arbeit\r\nDTSTART:"+at(9, 0).Format("20060102T150405")+
			"\r\nDTEND:"+at(17, 0).Format("20060102T150405")+"\r\nRRULE:FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"), http.StatusCreated)

	s.mailWorkEvents(context.Background(), now)
	subject, text, calendar, attachment := smtp.next(t)
	if !strings.HasPrefix(subject, "Away: Elternabend, ") {
		t.Fatalf("the soonest comes first; subject %q", subject)
	}
	subject, text, calendar, attachment = smtp.next(t)
	wantWhen := at(15, 0).Format("Mon 2 Jan") + " 15:00–16:00"
	if subject != "Away: Zahnarzt, "+wantWhen || !strings.Contains(text, wantWhen) || !strings.Contains(text, "Praxis, Wien") {
		t.Fatalf("subject %q, text %q", subject, text)
	}
	for _, want := range []string{"METHOD:REQUEST", "SEQUENCE:0", "SUMMARY:Zahnarzt", `LOCATION:Praxis\, Wien`, "STATUS:CONFIRMED",
		"DTSTART:" + at(15, 0).UTC().Format("20060102T150405Z"), "DTEND:" + at(16, 0).UTC().Format("20060102T150405Z"),
		"ORGANIZER:mailto:me@proton.me", "mailto:me@work.example"} {
		if !strings.Contains(calendar, want) {
			t.Fatalf("calendar part lacks %q:\n%s", want, calendar)
		}
	}
	if attachment != calendar {
		t.Fatalf("the attachment differs from the calendar part:\n%s", attachment)
	}
	smtp.expectNothing(t)
	if line, _ := s.msg.work.line(); line != "" || s.msg.work.lastMessage.IsZero() {
		t.Fatalf("status %q, last message %v", line, s.msg.work.lastMessage)
	}

	s.mailWorkEvents(context.Background(), now)
	smtp.expectNothing(t)

	putTimed(t, ts, "dentist", "Zahnarzt", at(16, 0), at(17, 0))
	s.mailWorkEvents(context.Background(), now)
	subject, _, calendar, _ = smtp.next(t)
	if !strings.Contains(subject, "16:00–17:00") || !strings.Contains(calendar, "SEQUENCE:1") || !strings.Contains(calendar, "METHOD:REQUEST") {
		t.Fatalf("moved: subject %q\n%s", subject, calendar)
	}
	smtp.expectNothing(t)

	// Moved out of work hours counts as gone.
	putTimed(t, ts, "meeting", "Elternabend", at(18, 0), at(19, 0))
	expectStatus(t, "delete", do(t, ts, "alice", "DELETE", "/alice/calendar/dentist.ics", ""), http.StatusNoContent)
	s.mailWorkEvents(context.Background(), now)
	wantSequence := map[string]string{"Zahnarzt": "SEQUENCE:2", "Elternabend": "SEQUENCE:1"}
	for range 2 {
		subject, _, calendar, _ = smtp.next(t)
		title := strings.TrimPrefix(subject, "Cancelled: ")
		title, _, _ = strings.Cut(title, ",")
		want, ok := wantSequence[title]
		if !ok || !strings.Contains(calendar, want) || !strings.Contains(calendar, "METHOD:CANCEL") || !strings.Contains(calendar, "STATUS:CANCELLED") {
			t.Fatalf("cancellation: subject %q\n%s", subject, calendar)
		}
		delete(wantSequence, title)
	}
	s.mailWorkEvents(context.Background(), now)
	smtp.expectNothing(t)

	// Back in work hours: work calendars ignore a SEQUENCE lower than the
	// cancellation's.
	putTimed(t, ts, "meeting", "Elternabend", at(11, 0), at(12, 0))
	s.mailWorkEvents(context.Background(), now)
	if subject, _, calendar, _ = smtp.next(t); !strings.HasPrefix(subject, "Away: Elternabend") || !strings.Contains(calendar, "SEQUENCE:2") || !strings.Contains(calendar, "METHOD:REQUEST") {
		t.Fatalf("back: subject %q\n%s", subject, calendar)
	}
	// Over: nothing to cancel.
	s.mailWorkEvents(context.Background(), at(13, 0))
	smtp.expectNothing(t)
}

func TestWorkMailFailureIsShownAndRetried(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	smtp := newFakeSMTP(t, s)
	smtp.rejectLogin.Store(true)
	now := time.Now()
	day := nextWorkday(now)
	putTimed(t, ts, "dentist", "Zahnarzt", day.Add(15*time.Hour), day.Add(16*time.Hour))

	s.mailWorkEvents(context.Background(), now)
	smtp.expectNothing(t)
	if line, down := s.msg.work.line(); !down || !strings.Contains(line, "E-WORK-SMTP-LOGIN") {
		t.Fatalf("status %q", line)
	}
	page := do(t, ts, "alice", "GET", "/~/", "")
	if !strings.Contains(page.body, "E-WORK-SMTP-LOGIN") {
		t.Fatal("the page doesn't show the error")
	}

	sessions := smtp.sessions.Load()
	s.mailWorkEvents(context.Background(), now.Add(time.Minute))
	if smtp.sessions.Load() != sessions {
		t.Fatal("retried before workRetry")
	}

	smtp.rejectLogin.Store(false)
	s.mailWorkEvents(context.Background(), now.Add(workRetry))
	if subject, _, _, _ := smtp.next(t); !strings.HasPrefix(subject, "Away: Zahnarzt") {
		t.Fatalf("subject %q", subject)
	}
	if _, down := s.msg.work.line(); down {
		t.Fatal("still shown as failing")
	}

	// Moved while sending fails, then deleted: the cancellation follows the
	// invitation that did go out.
	smtp.rejectLogin.Store(true)
	putTimed(t, ts, "dentist", "Zahnarzt", day.Add(16*time.Hour), day.Add(17*time.Hour))
	s.mailWorkEvents(context.Background(), now.Add(2*workRetry))
	expectStatus(t, "delete", do(t, ts, "alice", "DELETE", "/alice/calendar/dentist.ics", ""), http.StatusNoContent)
	smtp.rejectLogin.Store(false)
	s.mailWorkEvents(context.Background(), now.Add(3*workRetry))
	if subject, _, calendar, _ := smtp.next(t); !strings.HasPrefix(subject, "Cancelled: Zahnarzt") || !strings.Contains(calendar, "SEQUENCE:1") ||
		!strings.Contains(calendar, "DTSTART:"+day.Add(15*time.Hour).UTC().Format("20060102T150405Z")) {
		t.Fatalf("cancellation: subject %q\n%s", subject, calendar)
	}
	smtp.expectNothing(t)
}

func TestWorkMailStoreFailureStopsSending(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	smtp := newFakeSMTP(t, s)
	now := time.Now()
	day := nextWorkday(now)
	putTimed(t, ts, "dentist", "Zahnarzt", day.Add(15*time.Hour), day.Add(16*time.Hour))
	// Reading what was mailed works, remembering it doesn't.
	if _, err := s.db.Exec(`DROP TABLE work_mail`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE VIEW work_mail AS SELECT '' AS user, '' AS object, '' AS hash, 0 AS seq, '' AS summary, '' AS location, 0 AS starts, 0 AS ends WHERE 0`); err != nil {
		t.Fatal(err)
	}

	s.mailWorkEvents(context.Background(), now)
	smtp.next(t)
	if line, down := s.msg.work.line(); !down || !strings.Contains(line, "E-WORK-SENT-STORE") {
		t.Fatalf("status %q", line)
	}
	s.mailWorkEvents(context.Background(), now.Add(workEvery))
	smtp.expectNothing(t)
}

func TestWorkdays(t *testing.T) {
	for date, want := range map[string]bool{
		"2026-12-07": false, // Monday before the 8th
		"2026-12-08": false, // Mariä Empfängnis
		"2026-12-09": true,
		"2026-12-12": false, // Saturday
		"2026-12-24": false,
		"2026-12-31": true,
		"2027-03-26": true,  // Good Friday is a workday
		"2027-03-29": false, // Easter Monday
		"2027-05-06": false, // Ascension
		"2027-05-07": false, // the Friday after
		"2027-05-28": false, // the Friday after Corpus Christi
		"2027-10-25": false, // Monday before National Day
		"2030-12-23": false, // Monday before the 24th
	} {
		day, _ := time.ParseInLocation("2006-01-02", date, time.Local)
		if got := workday(day); got != want {
			t.Errorf("workday(%s) = %v, want %v", date, got, want)
		}
	}
	for _, c := range []struct {
		start, end string
		want       bool
	}{{"09:00", "10:00", false}, {"13:30", "", true}, {"14:00", "15:00", false}, {"", "", false}, {"08:00", "18:00", true}} {
		if got := formInKernzeit("2026-12-09", c.start, c.end); got != c.want {
			t.Errorf("formInKernzeit(%s–%s) = %v, want %v", c.start, c.end, got, c.want)
		}
	}
	if formInKernzeit("2026-12-08", "11:00", "12:00") {
		t.Error("a holiday has no Kernzeit")
	}
}

func TestKernzeitSuggestionsSaySo(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	day := nextWorkday(time.Now()).Format(layoutDay)
	model.answer(items(item("event", "Elternsprechtag", day+"T11:00", "", 1, ""), item("event", "Kino", day+"T20:00", "", 1, "")))
	store(t, s, "anna", "1", "Anna", "Elternsprechtag um 11 und Kino um 20?", false)
	s.processChats(context.Background(), time.Now().Add(msgQuiet+time.Second))

	page := do(t, ts, "alice", "GET", "/~/", "").body
	noted := map[string]bool{}
	for _, form := range strings.Split(page, `<form class="suggestion`)[1:] {
		for _, title := range []string{"Elternsprechtag", "Kino"} {
			if strings.Contains(form, `value="`+title+`"`) {
				noted[title] = strings.Contains(form, kernzeitNote)
			}
		}
	}
	if len(noted) != 2 || !noted["Elternsprechtag"] || noted["Kino"] {
		t.Fatalf("Kernzeit noted: %v", noted)
	}
}

func TestWorkEmailNeedsSMTP(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MSG_USER", "alice")
	t.Setenv("INFERENCE_TOKEN_FILE", tokenFile)
	t.Setenv("WORK_EMAIL", "me@work.example")
	t.Setenv("MAIL_USER", "me@proton.me")
	t.Setenv("MAIL_PASSWORD", "x")
	t.Setenv("MAIL_SMTP", "")
	if _, err := loadMsgConfig(); err == nil || !strings.Contains(err.Error(), "MAIL_SMTP") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("MAIL_SMTP", "127.0.0.1:1025")
	t.Setenv("WORK_EMAIL", "me@work.example\r\nBcc: x@evil.example")
	if _, err := loadMsgConfig(); err == nil {
		t.Fatal("a header in WORK_EMAIL was accepted")
	}
	t.Setenv("WORK_EMAIL", "me@work.example")
	c, err := loadMsgConfig()
	if err != nil || c.work == nil {
		t.Fatalf("config %+v, %v", c, err)
	}
}

func TestMailReaderSkipsWorkInvitations(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	smtp := newFakeSMTP(t, s)
	day := nextWorkday(time.Now())
	putTimed(t, ts, "dentist", "Zahnarzt", day.Add(15*time.Hour), day.Add(16*time.Hour))
	s.mailWorkEvents(context.Background(), time.Now())
	sent := <-smtp.mails

	if _, skip, err := mailMessage([]byte(sent.raw), true, s.msg.workEmail); err != nil || skip == "" {
		t.Fatalf("the sent invitation was read: skip %q, err %v", skip, err)
	}
	// Proton keeps a different Sent copy: flat, the calendar part an
	// attachment without a method.
	protonCopy := "Message-ID: <4@proton.me>\r\nFrom: me@proton.me\r\nTo: <me@work.example>\r\nSubject: Away: Zahnarzt\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nZahnarzt\r\nMon 14 Dec 15:00-16:00\r\n" +
		"--b\r\nContent-Type: text/calendar; filename=attachment.ics; name=attachment.ics\r\nContent-Disposition: attachment; filename=attachment.ics\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n" +
		"--b\r\nContent-Type: application/ics; name=invite.ics\r\nContent-Disposition: attachment; filename=invite.ics\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n--b--\r\n"
	if _, skip, err := mailMessage([]byte(protonCopy), true, s.msg.workEmail); err != nil || skip == "" {
		t.Fatalf("Proton's copy of a sent invitation was read: skip %q, err %v", skip, err)
	}
	reply := "Message-ID: <2@work.example>\r\nFrom: me@work.example\r\nTo: me@proton.me\r\nSubject: Accepted: Zahnarzt\r\nContent-Type: text/calendar; method=REPLY\r\n\r\nBEGIN:VCALENDAR\r\nMETHOD:REPLY\r\nEND:VCALENDAR\r\n"
	if _, skip, err := mailMessage([]byte(reply), false, s.msg.workEmail); err != nil || skip == "" {
		t.Fatalf("the work calendar's reply was read: skip %q, err %v", skip, err)
	}
	meeting := "Message-ID: <3@work.example>\r\nFrom: me@work.example\r\nTo: me@proton.me\r\nSubject: Teamfeier\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nTeamfeier am Freitag um 18 Uhr\r\n--b\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n--b--\r\n"
	if _, skip, err := mailMessage([]byte(meeting), false, s.msg.workEmail); err != nil || skip != "" {
		t.Fatalf("an invitation from work was skipped: skip %q, err %v", skip, err)
	}
	plain := "Message-ID: <1@work.example>\r\nFrom: me@work.example\r\nTo: me@proton.me\r\nSubject: Lunch\r\nContent-Type: text/plain\r\n\r\nLunch on Friday at 12?\r\n"
	if _, skip, err := mailMessage([]byte(plain), false, s.msg.workEmail); err != nil || skip != "" {
		t.Fatalf("a plain mail from work was skipped: skip %q, err %v", skip, err)
	}
}
