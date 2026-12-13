package main

// Email comes from an IMAP server; for Proton Mail that is Proton Mail Bridge
// on the same machine. Inbox and Sent are checked every minute, and each email
// thread is one chat. Mailboxes are selected read-only and bodies fetched with
// PEEK, so nothing gets marked as read.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
)

const mailSchema = `
CREATE TABLE IF NOT EXISTS mail_state (
	user     TEXT NOT NULL,
	mailbox  TEXT NOT NULL,
	validity INTEGER NOT NULL,
	next_uid INTEGER NOT NULL,
	PRIMARY KEY (user, mailbox)
);`

const (
	mailEvery  = time.Minute
	mailMaxNew = 50 // messages per mailbox and check, at most; also the catch-up's fetch size
	// Only the start of each message is fetched: the text comes before the
	// attachments, and 50 whole messages could be gigabytes.
	mailMaxBytes = 256 << 10
)

var mailboxes = []struct {
	name   string
	fromMe bool
}{{"Sent", true}, {"INBOX", false}} // Sent first: a mail in both is the user's own

func (s *server) mailLoop() {
	for {
		code, err := s.checkMail(context.Background())
		if err != nil {
			log.Printf("%s mail: %v", code, err)
			s.msg.mail.failed(code, err)
		}
		time.Sleep(mailEvery)
	}
}

// loginMail connects and logs in. Whatever happens, the connection is gone
// after the deadline: a hanging server must not stop the loop for good.
func (s *server) loginMail(deadline time.Duration) (*imapclient.Client, string, error) {
	addr := s.msg.mailIMAP
	conn, err := net.DialTimeout("tcp", addr, 30*time.Second)
	if err != nil {
		return nil, "E-MAIL-CONNECT", fmt.Errorf("the IMAP server is not reachable at %s: %w", addr, err)
	}
	conn.SetDeadline(time.Now().Add(deadline))
	host, _, _ := net.SplitHostPort(addr)
	c, err := imapclient.NewStartTLS(conn, &imapclient.Options{
		TLSConfig:   &tls.Config{ServerName: host, InsecureSkipVerify: isLoopback(host)},
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
	})
	if err != nil {
		conn.Close()
		return nil, "E-MAIL-CONNECT", fmt.Errorf("starting TLS with %s: %w", addr, err)
	}
	if err := c.Login(s.msg.mailUser, s.msg.mailPass).Wait(); err != nil {
		c.Close()
		return nil, "E-MAIL-LOGIN", fmt.Errorf("logging in to %s as %s: %w", addr, s.msg.mailUser, err)
	}
	return c, "", nil
}

// checkMail logs in, stores what is new in each mailbox and logs out.
func (s *server) checkMail(ctx context.Context) (string, error) {
	c, code, err := s.loginMail(5 * time.Minute)
	if err != nil {
		return code, err
	}
	defer c.Close()
	s.msg.mail.ok()
	// A missing Sent folder must not stop the inbox from being read.
	for _, mb := range mailboxes {
		if code, err := s.checkMailbox(ctx, c, mb.name, mb.fromMe); err != nil {
			log.Printf("%s mail: %v", code, err)
			s.msg.mail.set(func(st *sourceStatus) { st.err, st.errAt = code+" "+err.Error(), time.Now() })
		}
	}
	if err := c.Logout().Wait(); err != nil {
		log.Printf("mail: logout: %v", err)
	}
	return "", nil
}

// checkMailbox stores the messages that arrived since the last check. The
// first check of a mailbox only notes where it stands: old mail is not read.
func (s *server) checkMailbox(ctx context.Context, c *imapclient.Client, mailbox string, fromMe bool) (string, error) {
	sel, err := c.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return "E-MAIL-SELECT", fmt.Errorf("opening %s: %w", mailbox, err)
	}
	if sel.UIDNext == 0 {
		return "E-MAIL-SELECT", fmt.Errorf("%s: the server did not say which UID comes next", mailbox)
	}
	user := s.msg.user
	var validity uint32
	var next imap.UID
	err = s.db.QueryRowContext(ctx, `SELECT validity, next_uid FROM mail_state WHERE user = ? AND mailbox = ?`, user, mailbox).Scan(&validity, &next)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "E-MAIL-STATE", fmt.Errorf("reading where %s stands: %w", mailbox, err)
	}
	if err != nil || validity != sel.UIDValidity {
		log.Printf("mail: starting %s from UID %d (UIDVALIDITY %d)", mailbox, sel.UIDNext, sel.UIDValidity)
		return s.saveMailState(ctx, mailbox, sel.UIDValidity, sel.UIDNext)
	}
	if next == sel.UIDNext {
		return "", nil
	}
	if next > sel.UIDNext {
		log.Printf("E-MAIL-UIDNEXT mail: %s went back from UID %d to %d without a new UIDVALIDITY; starting over from there", mailbox, next, sel.UIDNext)
		return s.saveMailState(ctx, mailbox, sel.UIDValidity, sel.UIDNext)
	}
	from := next
	if sel.UIDNext-next > mailMaxNew {
		from = sel.UIDNext - mailMaxNew
		log.Printf("mail: %s has %d new messages, reading the last %d", mailbox, sel.UIDNext-next, mailMaxNew)
	}
	var uids imap.UIDSet
	uids.AddRange(from, sel.UIDNext-1)
	// Mail moved back into the inbox, or still arriving from Bridge's first
	// sync, has a new UID but isn't new.
	msgs, code, err := s.fetchMail(c, mailbox, fromMe, uids, time.Now().Add(-msgKeep))
	if err != nil {
		return code, err
	}
	if code, err := s.storeMail(ctx, msgs); err != nil {
		return code, err
	}
	return s.saveMailState(ctx, mailbox, sel.UIDValidity, sel.UIDNext)
}

// fetchMail fetches the given messages of the selected mailbox and returns
// those worth reading that were sent after oldest.
func (s *server) fetchMail(c *imapclient.Client, mailbox string, fromMe bool, uids imap.UIDSet, oldest time.Time) ([]chatMessage, string, error) {
	bufs, err := c.Fetch(uids, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{{Peek: true, Partial: &imap.SectionPartial{Size: mailMaxBytes}}}}).Collect()
	if err != nil {
		return nil, "E-MAIL-FETCH", fmt.Errorf("fetching %s %v: %w", mailbox, uids, err)
	}
	var msgs []chatMessage
	for _, buf := range bufs {
		if len(buf.BodySection) == 0 {
			log.Printf("mail: %s UID %d came without a body, skipped", mailbox, buf.UID)
			continue
		}
		m, skip, err := mailMessage(buf.BodySection[0].Bytes, fromMe, s.msg.workEmail)
		if err != nil {
			err = fmt.Errorf("%s UID %d: %w", mailbox, buf.UID, err)
			log.Printf("E-MAIL-PARSE mail: unreadable message, skipped: %v", err)
			s.msg.mail.set(func(st *sourceStatus) { st.err, st.errAt = "E-MAIL-PARSE "+err.Error(), time.Now() })
			continue
		}
		if skip == "" && m.At.Before(oldest) {
			skip = "sent before " + oldest.Format(time.DateTime)
		}
		if skip != "" {
			log.Printf("mail: %s UID %d skipped: %s", mailbox, buf.UID, skip)
			continue
		}
		msgs = append(msgs, m)
	}
	return msgs, "", nil
}

func (s *server) storeMail(ctx context.Context, msgs []chatMessage) (string, error) {
	for _, m := range msgs {
		s.msg.mail.set(func(st *sourceStatus) { st.lastMessage = time.Now() })
		if err := s.storeMessage(ctx, m); err != nil {
			return "E-MAIL-STORE", fmt.Errorf("storing %s from %s: %w", m.ID, m.Sender, err)
		}
		log.Printf("mail: message in %q (%d chars)", m.ChatName, len(m.Text))
	}
	return "", nil
}

// catchUpMail reads the mail of the last days once, for a start with mail that
// came before email was set up. Mail it stored already is not stored again.
func (s *server) catchUpMail(ctx context.Context, days int) (string, error) {
	// The deadline is for the whole catch-up; Bridge reads 14 days of mail in
	// seconds, so even 92 days stay far below it.
	c, code, err := s.loginMail(30 * time.Minute)
	if err != nil {
		return code, err
	}
	defer c.Close()
	since := time.Now().AddDate(0, 0, -days)
	var all []chatMessage
	for _, mb := range mailboxes {
		msgs, code, err := s.catchUpMailbox(c, mb.name, mb.fromMe, since)
		if err != nil {
			log.Printf("%s mail: catching up: %v", code, err)
			s.msg.mail.set(func(st *sourceStatus) { st.err, st.errAt = code+" catch-up: "+err.Error(), time.Now() })
		}
		all = append(all, msgs...)
	}
	// Stored together at the end, so the model doesn't read a thread in two
	// halves, and oldest first, so the newest are what chatMessages picks.
	slices.SortStableFunc(all, func(a, b chatMessage) int { return a.At.Compare(b.At) })
	if code, err := s.storeMail(ctx, all); err != nil {
		return code, err
	}
	if err := c.Logout().Wait(); err != nil {
		log.Printf("mail: logout: %v", err)
	}
	log.Printf("mail: caught up on the last %d days: %d messages", days, len(all))
	return "", nil
}

func (s *server) catchUpMailbox(c *imapclient.Client, mailbox string, fromMe bool, since time.Time) ([]chatMessage, string, error) {
	if _, err := c.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, "E-MAIL-CATCHUP-SELECT", fmt.Errorf("opening %s: %w", mailbox, err)
	}
	// SENTSINCE goes by the Date header, like the check in fetchMail.
	found, err := c.UIDSearch(&imap.SearchCriteria{SentSince: since}, nil).Wait()
	if err != nil {
		return nil, "E-MAIL-CATCHUP-SEARCH", fmt.Errorf("searching %s for mail since %s: %w", mailbox, since.Format(time.DateOnly), err)
	}
	uids := found.AllUIDs()
	log.Printf("mail: catching up on %d messages in %s since %s", len(uids), mailbox, since.Format(time.DateOnly))
	var all []chatMessage
	for len(uids) > 0 {
		n := min(len(uids), mailMaxNew)
		msgs, code, err := s.fetchMail(c, mailbox, fromMe, imap.UIDSetNum(uids[:n]...), since)
		if err != nil {
			return all, code, err
		}
		all = append(all, msgs...)
		uids = uids[n:]
	}
	return all, "", nil
}

// apiMailCatchUp starts catchUpMail; it takes minutes, so the answer comes
// before it is done and the log tells how it went.
func (s *server) apiMailCatchUp(w http.ResponseWriter, r *http.Request, user string) {
	if s.msg == nil || s.msg.mail == nil || user != s.msg.user {
		apiError(w, http.StatusNotFound, "E-MAIL-CATCHUP-OFF", errors.New("email is not set up for this user"))
		return
	}
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || days < 1 || days > 92 {
		apiError(w, http.StatusBadRequest, "E-MAIL-CATCHUP-DAYS", fmt.Errorf("days must be a number from 1 to 92, not %q", r.FormValue("days")))
		return
	}
	// Each run is a full scan that Bridge has to decrypt; one at a time.
	if !s.msg.mailCatchingUp.CompareAndSwap(false, true) {
		apiError(w, http.StatusConflict, "E-MAIL-CATCHUP-RUNNING", errors.New("a catch-up is running already; the log shows when it is done"))
		return
	}
	log.Printf("api %s: catch up on %d days of mail", user, days)
	go func() {
		defer s.msg.mailCatchingUp.Store(false)
		if code, err := s.catchUpMail(context.Background(), days); err != nil {
			log.Printf("%s mail: catching up: %v", code, err)
			s.msg.mail.set(func(st *sourceStatus) { st.err, st.errAt = code+" catch-up: "+err.Error(), time.Now() })
		}
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "catching up; see the log"})
}

func (s *server) saveMailState(ctx context.Context, mailbox string, validity uint32, next imap.UID) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `INSERT INTO mail_state (user, mailbox, validity, next_uid) VALUES (?, ?, ?, ?)
		ON CONFLICT (user, mailbox) DO UPDATE SET validity = excluded.validity, next_uid = excluded.next_uid`,
		s.msg.user, mailbox, validity, next)
	if err != nil {
		return "E-MAIL-STATE", fmt.Errorf("saving where %s stands: %w", mailbox, err)
	}
	return "", nil
}

// mailMessage turns a raw email into a chat message. skip says why a message
// is not worth reading (no text).
func mailMessage(raw []byte, fromMe bool, workEmail string) (m chatMessage, skip string, err error) {
	r, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil {
		return m, "", err
	}
	h := r.Header
	m = chatMessage{Source: "mail", FromMe: fromMe}
	m.ID, _ = h.MessageID()
	refs, _ := h.MsgIDList("References")
	replyTo, _ := h.MsgIDList("In-Reply-To")
	refs = append(refs, replyTo...)
	if m.ID == "" {
		return m, "", errors.New("no Message-ID")
	}
	m.Chat = m.ID
	if len(refs) > 0 {
		m.Chat = refs[0]
	}
	subject, _ := h.Subject()
	m.ChatName = cmp.Or(replyPrefix.ReplaceAllString(subject, ""), "(no subject)")
	if from, _ := h.AddressList("From"); len(from) > 0 {
		m.Sender = cmp.Or(from[0].Name, from[0].Address)
	}
	if m.At, err = h.Date(); err != nil || m.At.IsZero() {
		m.At = time.Now()
	}

	var plain, htmlText string
	calendarMethod := ""
	for {
		p, err := r.NextPart()
		if err == io.EOF {
			break
		}
		// A message cut off at mailMaxBytes ends in the middle of a part.
		if err != nil && plain+htmlText != "" {
			break
		}
		if err != nil {
			return m, "", err
		}
		inline, ok := p.Header.(*mail.InlineHeader)
		if !ok {
			continue
		}
		ct, params, _ := inline.ContentType() // text/plain when missing
		if ct == "text/calendar" {
			calendarMethod = strings.ToUpper(params["method"])
		}
		body, readErr := io.ReadAll(p.Body)
		if readErr != nil && len(raw) >= mailMaxBytes {
			log.Printf("mail: %s part cut off at %d bytes: %v", ct, mailMaxBytes, readErr)
			if i := bytes.LastIndexByte(body, '\n'); i >= 0 {
				body = body[:i]
			}
		}
		switch {
		case ct == "text/plain" && plain == "":
			plain = string(body)
		case ct == "text/html" && htmlText == "":
			htmlText = htmlToText(string(body))
		}
		if readErr != nil {
			break
		}
	}
	// The invitations sent to the work address (work.go) come back through the
	// Sent folder, and the work calendar may answer them: neither is news.
	// Proton's Sent copy loses the calendar method, so anything the user sends
	// there is skipped. A real invitation from work (method REQUEST) is still read.
	if workEmail != "" {
		isWork := func(field string) bool {
			list, _ := h.AddressList(field)
			return slices.ContainsFunc(list, func(a *mail.Address) bool { return strings.EqualFold(a.Address, workEmail) })
		}
		if fromMe && isWork("To") {
			return m, "your own mail to your work address", nil
		}
		if calendarMethod == "REPLY" && isWork("From") {
			return m, "a calendar answer from your work address", nil
		}
	}
	m.Text = truncate(stripQuotes(cmp.Or(plain, htmlText)), msgMaxText)
	if strings.TrimSpace(m.Text) == "" {
		return m, "no text", nil
	}
	// Ticket shops and booking systems send their confirmations through the
	// same list as their ads; the model tells them apart.
	if h.Get("List-Unsubscribe") != "" {
		m.Sender += " (mailing list)"
	}
	return m, "", nil
}

var (
	replyPrefix = regexp.MustCompile(`^(?i)((re|fwd?|aw|wg)\s*:\s*)+`)
	htmlDrop    = regexp.MustCompile(`(?is)<(style|script|head)\b.*?</(style|script|head)>|<blockquote\b.*?</blockquote>`)
	htmlBreak   = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|li|tr|h[1-6])>`)
	htmlTag     = regexp.MustCompile(`<[^>]*>`)
	quoteStart  = regexp.MustCompile(`(?i)^-+\s*(original message|ursprüngliche nachricht)|^(on|am) .*\d.*\b(wrote|schrieb)\b.*:$`)
)

func htmlToText(s string) string {
	s = htmlDrop.ReplaceAllString(s, "")
	s = htmlBreak.ReplaceAllString(s, "\n")
	return html.UnescapeString(htmlTag.ReplaceAllString(s, ""))
}

// stripQuotes keeps only what the sender wrote: the earlier messages a reply
// quotes are in the chat already.
func stripQuotes(s string) string {
	var kept []string
	blank := false
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if quoteStart.MatchString(line) {
			break
		}
		if strings.HasPrefix(line, ">") {
			continue
		}
		if line == "" {
			blank = len(kept) > 0
			continue
		}
		if blank {
			kept = append(kept, "")
			blank = false
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
