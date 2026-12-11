package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// fakeBridge runs an IMAP server with STARTTLS and a self-signed certificate
// on loopback, like Proton Mail Bridge, and points s at it.
func fakeBridge(t *testing.T, s *server) *imapmemserver.User {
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
	user := imapmemserver.NewUser("me@proton.me", "bridge-pass")
	for _, mb := range []string{"INBOX", "Sent"} {
		if err := user.Create(mb, nil); err != nil {
			t.Fatal(err)
		}
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return imapmemserver.NewUserSession(user), nil, nil
		},
		Caps:      imap.CapSet{imap.CapIMAP4rev1: {}},
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}},
	})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	s.msg.mailIMAP, s.msg.mailUser, s.msg.mailPass = l.Addr().String(), "me@proton.me", "bridge-pass"
	s.msg.mail = &sourceStatus{name: "Email", since: time.Now()}
	return user
}

func deliver(t *testing.T, user *imapmemserver.User, mailbox, raw string) {
	t.Helper()
	raw = strings.ReplaceAll(strings.TrimLeft(raw, "\n"), "\n", "\r\n")
	if _, err := user.Append(mailbox, strings.NewReader(raw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
}

func checkMailOK(t *testing.T, s *server) {
	t.Helper()
	if code, err := s.checkMail(context.Background()); err != nil {
		t.Fatalf("checkMail: %s %v", code, err)
	}
}

func TestMailThreadsReachTheModel(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	user := fakeBridge(t, s)
	deliver(t, user, "INBOX", `
Message-ID: <old@example.com>
From: Anna <anna@example.com>
Subject: Alte Mail
Content-Type: text/plain

Treffen wir uns 1999?
`)
	checkMailOK(t, s)

	deliver(t, user, "INBOX", `
Message-ID: <a1@example.com>
From: Anna <anna@example.com>
Subject: Abendessen Freitag
Content-Type: text/plain; charset=utf-8

Hast du Freitag um 19 Uhr Zeit?

Am 07.12.2026 um 10:00 schrieb Bob <bob@example.com>:
> ganz alter Text
`)
	deliver(t, user, "Sent", `
Message-ID: <b1@example.com>
In-Reply-To: <a1@example.com>
References: <a1@example.com>
From: Me <me@proton.me>
Subject: Re: Abendessen Freitag
Content-Type: text/plain

Ja, passt.

> Hast du Freitag um 19 Uhr Zeit?
`)
	deliver(t, user, "INBOX", `
Message-ID: <c1@example.com>
From: Autohaus Huber <service@huber.example>
Subject: =?utf-8?q?Ihr_Auto_ist_fertig?=
Content-Type: text/html; charset=utf-8

<html><head><style>p { color: red }</style></head><body><p>Abholung ab Dienstag 8 Uhr &amp; bis 18 Uhr.</p></body></html>
`)
	deliver(t, user, "INBOX", `
Message-ID: <news@shop.example>
From: Shop <news@shop.example>
Subject: Sale am Freitag
List-Unsubscribe: <https://shop.example/unsubscribe>
Content-Type: text/plain

Nur am Freitag: alles billiger.
`)
	checkMailOK(t, s)
	checkMailOK(t, s)

	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM chat_messages WHERE user = 'alice' AND source = 'mail'`).Scan(&n)
	if n != 4 {
		t.Errorf("%d emails stored, want 4 (not the old one)", n)
	}
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	calls := model.calls()
	if len(calls) != 3 {
		t.Fatalf("model called %d times, want 3 (the Abendessen thread, the Autohaus mail, the newsletter)", len(calls))
	}
	prompts := strings.Join(calls, "\n----\n")
	for _, want := range []string{
		"Shop (mailing list): Nur am Freitag: alles billiger.",
		`Chat: "Abendessen Freitag" on Email`, "Anna: Hast du Freitag um 19 Uhr Zeit?", "me (the user): Ja, passt.",
		`Chat: "Ihr Auto ist fertig" on Email`, "Autohaus Huber: Abholung ab Dienstag 8 Uhr & bis 18 Uhr.",
	} {
		if !strings.Contains(prompts, want) {
			t.Errorf("prompts lack %q:\n%s", want, prompts)
		}
	}
	for _, unwanted := range []string{"1999", "ganz alter Text", "schrieb", "> Hast", "color"} {
		if strings.Contains(prompts, unwanted) {
			t.Errorf("prompts contain %q:\n%s", unwanted, prompts)
		}
	}

	c, err := imapclient.DialStartTLS(s.msg.mailIMAP, &imapclient.Options{TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Login("me@proton.me", "bridge-pass").Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	msgs, err := c.Fetch(imap.SeqSetNum(1, 2, 3, 4), &imap.FetchOptions{Flags: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if slices.Contains(m.Flags, imap.FlagSeen) {
			t.Errorf("message %d was marked as read", m.SeqNum)
		}
	}

	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, "Email: connected since") || !strings.Contains(page, "last message") {
		t.Errorf("page doesn't show the email status:\n%s", page)
	}
}

func TestMailWithBigAttachmentKeepsItsText(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	checkMailOK(t, s)
	deliver(t, user, "INBOX", `
Message-ID: <pdf@example.com>
From: Praxis Dr. Berger <praxis@example.com>
Subject: Terminbestätigung
Content-Type: multipart/mixed; boundary=b

--b
Content-Type: text/plain; charset=utf-8

Ihr Termin: Donnerstag 10:30.
--b
Content-Type: application/pdf
Content-Disposition: attachment; filename=termin.pdf
Content-Transfer-Encoding: base64

`+strings.Repeat("QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\n", 8000)+`--b--
`)
	checkMailOK(t, s)
	var text string
	if err := s.db.QueryRow(`SELECT text FROM chat_messages WHERE user = 'alice' AND source = 'mail'`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if text != "Ihr Termin: Donnerstag 10:30." {
		t.Errorf("stored text %q", text)
	}
}

func storedMail(t *testing.T, s *server) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT chat, text FROM chat_messages WHERE user = 'alice' AND source = 'mail'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	byText := map[string]string{}
	for rows.Next() {
		var chat, text string
		if err := rows.Scan(&chat, &text); err != nil {
			t.Fatal(err)
		}
		byText[text] = chat
	}
	return byText
}

func TestMailEdgeCases(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	checkMailOK(t, s)
	// No Content-Type means text/plain.
	deliver(t, user, "INBOX", `
Message-ID: <plain@example.com>
From: anna@example.com
Subject: Kino

Kino am Samstag 20 Uhr?
`)
	// "schrieb" in the sender's own text is not a quote header.
	deliver(t, user, "INBOX", `
Message-ID: <prose@example.com>
From: Bob <bob@example.com>
Subject: Training

Hallo,
wie Anna schrieb, die neuen Zeiten:
Am Freitag schrieb mir Anna, neue Zeiten:
Freitag 10 Uhr
`)
	// A reply with only In-Reply-To belongs to the thread; sent to oneself, it
	// is in both folders but stored once.
	reply := `
Message-ID: <reply@example.com>
In-Reply-To: <plain@example.com>
From: Me <me@proton.me>
Subject: Re: Kino

Ja, gerne.
`
	deliver(t, user, "Sent", reply)
	deliver(t, user, "INBOX", reply)
	// Mail moved back into the inbox, or from Bridge's first sync: old.
	deliver(t, user, "INBOX", `
Message-ID: <archived@example.com>
From: anna@example.com
Subject: Uralt
Date: `+time.Now().AddDate(0, 0, -30).Format(time.RFC1123Z)+`

Termin vor einem Monat
`)
	// No Message-ID: shown as an error, skipped, the rest still read.
	deliver(t, user, "INBOX", `
From: anna@example.com
Subject: Kaputt

ohne Message-ID
`)
	deliver(t, user, "INBOX", `
Message-ID: <after@example.com>
From: anna@example.com
Subject: Danach

Zahnarzt Montag 9 Uhr
`)
	checkMailOK(t, s)

	got := storedMail(t, s)
	want := map[string]string{
		"Kino am Samstag 20 Uhr?": "plain@example.com",
		"Hallo,\nwie Anna schrieb, die neuen Zeiten:\nAm Freitag schrieb mir Anna, neue Zeiten:\nFreitag 10 Uhr": "prose@example.com",
		"Ja, gerne.":            "plain@example.com",
		"Zahnarzt Montag 9 Uhr": "after@example.com",
	}
	var fromMe bool
	if err := s.db.QueryRow(`SELECT from_me FROM chat_messages WHERE id = 'reply@example.com'`).Scan(&fromMe); err != nil || !fromMe {
		t.Errorf("the reply in Inbox and Sent isn't the user's own (from_me %v, %v)", fromMe, err)
	}
	if len(got) != len(want) {
		t.Errorf("stored %v, want %v", got, want)
	}
	for text, chat := range want {
		if got[text] != chat {
			t.Errorf("%q stored in chat %q, want %q (all: %v)", text, got[text], chat, got)
		}
	}
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, "Email: connected since") || !strings.Contains(page, "E-MAIL-PARSE") {
		t.Errorf("page doesn't show the parse error:\n%s", page)
	}
}

func TestMailReadsAtMost50PerCheck(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	checkMailOK(t, s)
	for i := range 60 {
		deliver(t, user, "INBOX", fmt.Sprintf("\nMessage-ID: <m%d@example.com>\nFrom: a@example.com\nSubject: m%d\n\nNachricht %d\n", i, i, i))
	}
	checkMailOK(t, s)
	got := storedMail(t, s)
	if len(got) != mailMaxNew || got["Nachricht 9"] != "" || got["Nachricht 10"] == "" {
		t.Errorf("stored %d messages, want the newest %d", len(got), mailMaxNew)
	}
}

func TestMailNewUIDValidityStartsOver(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	checkMailOK(t, s)
	if err := user.Delete("Sent"); err != nil {
		t.Fatal(err)
	}
	if err := user.Create("Sent", nil); err != nil {
		t.Fatal(err)
	}
	deliver(t, user, "Sent", "\nMessage-ID: <before@example.com>\nFrom: me@proton.me\nSubject: x\n\nvor dem Neuanfang\n")
	checkMailOK(t, s)
	deliver(t, user, "Sent", "\nMessage-ID: <later@example.com>\nFrom: me@proton.me\nSubject: x\n\nnach dem Neuanfang\n")
	checkMailOK(t, s)
	got := storedMail(t, s)
	if len(got) != 1 || got["nach dem Neuanfang"] == "" {
		t.Errorf("stored %v, want only the mail after the new UIDVALIDITY was noted", got)
	}
}

func TestMailStoreFailureReadsItAgain(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	checkMailOK(t, s)
	if _, err := s.db.Exec(`ALTER TABLE chat_messages RENAME TO chat_messages_away`); err != nil {
		t.Fatal(err)
	}
	deliver(t, user, "INBOX", "\nMessage-ID: <retry@example.com>\nFrom: a@example.com\nSubject: x\n\nArzt Mittwoch 8 Uhr\n")
	checkMailOK(t, s)
	if st := s.msg.mail; !strings.HasPrefix(st.err, "E-MAIL-STORE") {
		t.Fatalf("status error %q, want E-MAIL-STORE", st.err)
	}
	if _, err := s.db.Exec(`ALTER TABLE chat_messages_away RENAME TO chat_messages`); err != nil {
		t.Fatal(err)
	}
	checkMailOK(t, s)
	if got := storedMail(t, s); got["Arzt Mittwoch 8 Uhr"] == "" {
		t.Errorf("stored %v, want the mail read again after the failure", got)
	}
}

func TestMailWithoutSentStillReadsInbox(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	if err := user.Delete("Sent"); err != nil {
		t.Fatal(err)
	}
	checkMailOK(t, s)
	deliver(t, user, "INBOX", "\nMessage-ID: <in@example.com>\nFrom: a@example.com\nSubject: x\n\nYoga Dienstag 18 Uhr\n")
	checkMailOK(t, s)
	if got := storedMail(t, s); got["Yoga Dienstag 18 Uhr"] == "" {
		t.Errorf("stored %v, want the inbox mail", got)
	}
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, "E-MAIL-SELECT") {
		t.Errorf("page doesn't show the missing Sent folder:\n%s", page)
	}
}

func TestMailCatchUpReadsTheLastDays(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	date := func(days int) string { return time.Now().AddDate(0, 0, -days).Format(time.RFC1123Z) }
	deliver(t, user, "INBOX", "\nMessage-ID: <ten@example.com>\nFrom: a@example.com\nSubject: x\nDate: "+date(10)+"\n\nKonzert am 20.\n")
	deliver(t, user, "INBOX", "\nMessage-ID: <twenty@example.com>\nFrom: a@example.com\nSubject: y\nDate: "+date(20)+"\n\nzu alt\n")
	deliver(t, user, "Sent", "\nMessage-ID: <mine@example.com>\nIn-Reply-To: <ten@example.com>\nFrom: me@proton.me\nSubject: Re: x\nDate: "+date(9)+"\n\nIch komme mit.\n")
	checkMailOK(t, s)
	if got := storedMail(t, s); len(got) != 0 {
		t.Fatalf("the first check stored %v, want nothing", got)
	}
	for range 2 {
		if code, err := s.catchUpMail(context.Background(), 14); err != nil {
			t.Fatalf("catchUpMail: %s %v", code, err)
		}
	}
	got := storedMail(t, s)
	if len(got) != 2 || got["Konzert am 20."] != "ten@example.com" || got["Ich komme mit."] != "ten@example.com" {
		t.Errorf("stored %v, want the two mails of the last 14 days, once", got)
	}
	var order []string
	rows, err := s.db.Query(`SELECT text FROM chat_messages WHERE chat = 'ten@example.com' ORDER BY received`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		order = append(order, text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if !slices.Equal(order, []string{"Konzert am 20.", "Ich komme mit."}) {
		t.Errorf("thread stored in the order %q, want the reply from Sent after the mail it answers", order)
	}
	for _, days := range []string{"", "0", "93", "x"} {
		r := do(t, ts, "alice", "POST", "/~/api/mail/catch-up?days="+days, "")
		if r.status != 400 || !strings.Contains(r.body, "E-MAIL-CATCHUP-DAYS") {
			t.Errorf("days=%q: %d %s", days, r.status, r.body)
		}
	}
	if r := do(t, ts, "bob", "POST", "/~/api/mail/catch-up?days=14", ""); r.status != 404 || !strings.Contains(r.body, "E-MAIL-CATCHUP-OFF") {
		t.Errorf("another user: %d %s", r.status, r.body)
	}
}

// The loop stored the reply before the catch-up stored the mail it answers;
// the model still reads them oldest first.
func TestMailCatchUpAfterTheReplyKeepsTheOrder(t *testing.T) {
	s, _, model := newMsgTestServer(t)
	user := fakeBridge(t, s)
	deliver(t, user, "INBOX", "\nMessage-ID: <ask@example.com>\nFrom: Anna <a@example.com>\nSubject: Kino\nDate: "+time.Now().AddDate(0, 0, -3).Format(time.RFC1123Z)+"\n\nKino Freitag?\n")
	checkMailOK(t, s)
	deliver(t, user, "Sent", "\nMessage-ID: <yes@example.com>\nIn-Reply-To: <ask@example.com>\nFrom: me@proton.me\nSubject: Re: Kino\n\nJa, 20 Uhr.\n")
	checkMailOK(t, s)
	if code, err := s.catchUpMail(context.Background(), 14); err != nil {
		t.Fatalf("catchUpMail: %s %v", code, err)
	}
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	calls := model.calls()
	if len(calls) != 1 {
		t.Fatalf("model called %d times, want 1", len(calls))
	}
	ask, yes := strings.Index(calls[0], "Kino Freitag?"), strings.Index(calls[0], "Ja, 20 Uhr.")
	if ask < 0 || yes < 0 || ask > yes {
		t.Errorf("prompt not oldest first:\n%s", calls[0])
	}
}

func TestMailCatchUpThroughTheAPI(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	user := fakeBridge(t, s)
	if err := user.Delete("Sent"); err != nil {
		t.Fatal(err)
	}
	checkMailOK(t, s)
	deliver(t, user, "INBOX", "\nMessage-ID: <old@example.com>\nFrom: a@example.com\nSubject: x\nDate: "+time.Now().AddDate(0, 0, -5).Format(time.RFC1123Z)+"\n\nLesung Samstag\n")

	s.msg.mailCatchingUp.Store(true)
	if r := do(t, ts, "alice", "POST", "/~/api/mail/catch-up?days=14", ""); r.status != 409 || !strings.Contains(r.body, "E-MAIL-CATCHUP-RUNNING") {
		t.Errorf("while one runs: %d %s", r.status, r.body)
	}
	s.msg.mailCatchingUp.Store(false)

	if r := do(t, ts, "alice", "POST", "/~/api/mail/catch-up?days=92", ""); r.status != 202 {
		t.Fatalf("catch-up: %d %s", r.status, r.body)
	}
	for deadline := time.Now().Add(5 * time.Second); s.msg.mailCatchingUp.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the catch-up didn't finish")
		}
	}
	if got := storedMail(t, s); got["Lesung Samstag"] == "" {
		t.Errorf("stored %v, want the inbox mail even without a Sent folder", got)
	}
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, "E-MAIL-CATCHUP-SELECT catch-up: opening Sent") {
		t.Errorf("page doesn't show the missing Sent folder:\n%s", page)
	}
}

func TestMailWrongPasswordIsShown(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	fakeBridge(t, s)
	s.msg.mailPass = "wrong"
	code, err := s.checkMail(context.Background())
	if code != "E-MAIL-LOGIN" {
		t.Fatalf("got %s %v, want E-MAIL-LOGIN", code, err)
	}
	s.msg.mail.failed(code, err)
	page := do(t, ts, "alice", "GET", "/~/", "").body
	if !strings.Contains(page, "Email: not connected since") || !strings.Contains(page, "E-MAIL-LOGIN logging in to") {
		t.Errorf("page doesn't show the login error:\n%s", page)
	}
}

func TestMailUnreachable(t *testing.T) {
	s, _, _ := newMsgTestServer(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.msg.mailIMAP = l.Addr().String()
	l.Close()
	if code, err := s.checkMail(context.Background()); code != "E-MAIL-CONNECT" {
		t.Fatalf("got %s %v, want E-MAIL-CONNECT", code, err)
	}
}
