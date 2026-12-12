package main

// Work hours: every appointment that touches 9–17 on a workday is mailed to
// the user's work address as a calendar invitation (through Proton Mail
// Bridge's SMTP), so the work calendar shows when the user is away. A moved
// appointment sends an update, a deleted one a cancellation. Kernzeit (10–14)
// is when the user has to be at work; suggestions falling into it say so.
//
// Workdays are Monday to Friday, except Austrian public holidays, 24 December
// and the bridge days next to them: the Monday before a Tuesday holiday and
// the Friday after a Thursday one.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/smtp"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"
)

const workSchema = `
CREATE TABLE IF NOT EXISTS work_mail (
	user     TEXT NOT NULL,
	object   TEXT NOT NULL,
	hash     TEXT NOT NULL,
	seq      INTEGER NOT NULL,
	summary  TEXT NOT NULL,
	location TEXT NOT NULL,
	starts   INTEGER NOT NULL,
	ends     INTEGER NOT NULL,
	PRIMARY KEY (user, object)
);`

const (
	workFrom, workTo = 9, 17  // work hours
	coreFrom, coreTo = 10, 14 // Kernzeit
	workEvery        = 30 * time.Second
	workRetry        = 5 * time.Minute // after a failed send
)

var kernzeitNote = fmt.Sprintf("In Kernzeit (%d–%d)", coreFrom, coreTo)

// workEvent is an appointment as the work calendar gets it; object is the
// calendar object's cal/name.
type workEvent struct {
	object, summary, location string
	start, end                time.Time
}

func (e workEvent) hash() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d", e.summary, e.location, e.start.Unix(), e.end.Unix()))
	return hex.EncodeToString(sum[:8])
}

func (s *server) workLoop() {
	for range time.Tick(workEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		s.mailWorkEvents(ctx, time.Now())
		cancel()
	}
}

// mailWorkEvents mails what changed since the last pass: work_mail remembers
// what the work calendar got. Any failure stops the pass, shows in the status
// line, and pauses sending for workRetry; nothing counts as sent before it
// went out.
func (s *server) mailWorkEvents(ctx context.Context, now time.Time) {
	if now.Before(s.msg.workRetryAt) {
		return
	}
	fail := func(code, what string, err error) {
		log.Printf("%s work: %s: %v", code, what, err)
		s.msg.work.failed(code, fmt.Errorf("%s: %w", what, err))
		s.msg.workRetryAt = now.Add(workRetry)
	}
	user := s.msg.user
	rows, err := s.db.QueryContext(ctx, `SELECT name, data FROM objects WHERE user = ? AND cal = ?`, user, uiCal)
	if err != nil {
		fail("E-WORK-EVENTS-QUERY", "reading the calendar", err)
		return
	}
	current := map[string]workEvent{}
	for rows.Next() {
		var name string
		var data []byte
		if err := rows.Scan(&name, &data); err != nil {
			rows.Close()
			fail("E-WORK-EVENTS-SCAN", "reading the calendar", err)
			return
		}
		if !bytes.Contains(data, []byte("BEGIN:VEVENT")) {
			continue
		}
		// All-day entries are mostly birthdays and reminders, a series would
		// need its repetitions worked out, which the server doesn't do, and
		// placed tasks are private to-dos the coach moves around.
		ev := parseEvent(data)
		if ev.start.IsZero() || ev.allDay || ev.repeats || ev.flexible || ev.free || !ev.ends().After(now) || !touchesWorkday(ev.start, ev.ends(), workFrom, workTo) {
			continue
		}
		object := uiCal + "/" + name
		current[object] = workEvent{object: object, summary: ev.summary, location: ev.location, start: ev.start, end: ev.ends()}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		fail("E-WORK-EVENTS-ROWS", "reading the calendar", err)
		return
	}

	// A cancelled row stays, with an empty hash, so an entry that comes back
	// continues its SEQUENCE: work calendars ignore a lower one.
	type sentEvent struct {
		workEvent
		hash string
		seq  int
	}
	rows, err = s.db.QueryContext(ctx, `SELECT object, hash, seq, summary, location, starts, ends FROM work_mail WHERE user = ?`, user)
	if err != nil {
		fail("E-WORK-SENT-QUERY", "reading what was mailed", err)
		return
	}
	sent := map[string]sentEvent{}
	for rows.Next() {
		var e sentEvent
		var starts, ends int64
		if err := rows.Scan(&e.object, &e.hash, &e.seq, &e.summary, &e.location, &starts, &ends); err != nil {
			rows.Close()
			fail("E-WORK-SENT-SCAN", "reading what was mailed", err)
			return
		}
		e.start, e.end = time.Unix(starts, 0), time.Unix(ends, 0)
		sent[e.object] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		fail("E-WORK-SENT-ROWS", "reading what was mailed", err)
		return
	}

	remember := func(e workEvent, hash string, seq int) bool {
		s.mu.Lock()
		_, err := s.db.ExecContext(ctx, `INSERT INTO work_mail (user, object, hash, seq, summary, location, starts, ends) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (user, object) DO UPDATE SET hash = excluded.hash, seq = excluded.seq, summary = excluded.summary,
			location = excluded.location, starts = excluded.starts, ends = excluded.ends`,
			user, e.object, hash, seq, e.summary, e.location, e.start.Unix(), e.end.Unix())
		s.mu.Unlock()
		if err != nil {
			fail("E-WORK-SENT-STORE", "remembering what was mailed for "+e.object, err)
			return false
		}
		return true
	}

	// Soonest first, so a backlog sends what matters next before the rest.
	var changed []workEvent
	for object, e := range current {
		if prev, ok := sent[object]; !ok || prev.hash != e.hash() {
			changed = append(changed, e)
		}
	}
	slices.SortFunc(changed, func(a, b workEvent) int { return a.start.Compare(b.start) })
	for _, e := range changed {
		seq := 0
		if prev, ok := sent[e.object]; ok {
			seq = prev.seq + 1
		}
		if !s.sendWork(now, e, seq, false) || !remember(e, e.hash(), seq) {
			return
		}
	}
	// Gone from work hours, deleted, or moved into the past. An entry that is
	// simply over needs nothing.
	for object, prev := range sent {
		if _, ok := current[object]; ok || prev.hash == "" || !prev.end.After(now) {
			continue
		}
		if !s.sendWork(now, prev.workEvent, prev.seq+1, true) || !remember(prev.workEvent, "", prev.seq+1) {
			return
		}
	}
	s.mu.Lock()
	_, err = s.db.ExecContext(ctx, `DELETE FROM work_mail WHERE user = ? AND ends < ?`, user, now.AddDate(-1, 0, 0).Unix())
	s.mu.Unlock()
	if err != nil {
		fail("E-WORK-SENT-DELETE", "forgetting what was mailed a year ago", err)
		return
	}
	s.msg.work.ok()
}

func (s *server) sendWork(now time.Time, e workEvent, seq int, cancel bool) bool {
	what := "invitation"
	if cancel {
		what = "cancellation"
	}
	code, err := s.sendWorkMail(now, e, seq, cancel)
	if err != nil {
		log.Printf("%s work: mailing the %s for %s %q: %v", code, what, e.object, e.summary, err)
		s.msg.work.failed(code, err)
		s.msg.workRetryAt = now.Add(workRetry)
		return false
	}
	log.Printf("work: mailed the %s for %s %q, %s, sequence %d", what, e.object, e.summary, e.start.Format(time.RFC3339), seq)
	s.msg.work.ok()
	s.msg.work.set(func(st *sourceStatus) { st.lastMessage = time.Now() })
	return true
}

// sendWorkMail sends one invitation (or cancellation) as an iTIP mail: the
// calendar part makes mail programs offer to add it, and the same file is
// attached as invite.ics.
func (s *server) sendWorkMail(now time.Time, e workEvent, seq int, cancel bool) (string, error) {
	from, to := s.msg.mailUser, s.msg.workEmail
	method, status, prefix := "REQUEST", "CONFIRMED", "Away: "
	if cancel {
		method, status, prefix = "CANCEL", "CANCELLED", "Cancelled: "
	}
	start, end := e.start.In(time.Local), e.end.In(time.Local)
	when := start.Format("Mon 2 Jan 15:04") + "–" + end.Format("15:04")
	if end.Format(layoutDay) != start.Format(layoutDay) {
		when = start.Format("Mon 2 Jan 15:04") + " – " + end.Format("Mon 2 Jan 15:04")
	}
	title := e.summary
	if title == "" {
		title = "(no title)"
	}

	uid := sha256.Sum256([]byte(s.msg.user + "/" + e.object))
	utc := func(t time.Time) string { return t.UTC().Format("20060102T150405Z") }
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//caldav-server//work hours//EN", "METHOD:" + method,
		"BEGIN:VEVENT", "UID:" + hex.EncodeToString(uid[:16]) + "@caldav", "SEQUENCE:" + strconv.Itoa(seq), "DTSTAMP:" + utc(now),
		"DTSTART:" + utc(e.start), "DTEND:" + utc(e.end), "SUMMARY:" + escapeText(title)}
	if e.location != "" {
		lines = append(lines, "LOCATION:"+escapeText(e.location))
	}
	lines = append(lines, "ORGANIZER:mailto:"+from, "ATTENDEE;ROLE=REQ-PARTICIPANT;RSVP=FALSE:mailto:"+to,
		"STATUS:"+status, "TRANSP:OPAQUE", "CLASS:PRIVATE", "END:VEVENT", "END:VCALENDAR")
	var ics strings.Builder
	for _, l := range lines {
		ics.WriteString(foldLine(l))
	}

	body := title + "\r\n" + when + "\r\n"
	if e.location != "" {
		body += e.location + "\r\n"
	}
	body += "\r\nThe calendar entry is attached as invite.ics.\r\n"

	// Outlook only treats the calendar part as an invitation when it is an
	// alternative to the text, so: mixed(alternative(text, calendar), file).
	writePart := func(parts *multipart.Writer, contentType, disposition, data string) {
		h := textproto.MIMEHeader{"Content-Type": {contentType}, "Content-Transfer-Encoding": {"base64"}}
		if disposition != "" {
			h.Set("Content-Disposition", disposition)
		}
		w, _ := parts.CreatePart(h)
		enc := base64.StdEncoding.EncodeToString([]byte(data))
		for len(enc) > 76 {
			io.WriteString(w, enc[:76]+"\r\n")
			enc = enc[76:]
		}
		io.WriteString(w, enc+"\r\n")
	}
	var msg bytes.Buffer
	mixed := multipart.NewWriter(&msg)
	id := make([]byte, 12)
	rand.Read(id)
	// A title can be any length; the Subject line can't.
	short := []rune(title)
	if len(short) > 80 {
		short = append(short[:79], '…')
	}
	for _, h := range [][2]string{{"From", from}, {"To", to}, {"Subject", mime.QEncoding.Encode("utf-8", prefix+string(short)+", "+when)},
		{"Date", now.Format(time.RFC1123Z)}, {"Message-ID", "<" + hex.EncodeToString(id) + "@caldav>"}, {"MIME-Version", "1.0"},
		{"Content-Type", "multipart/mixed; boundary=" + mixed.Boundary()}} {
		msg.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	msg.WriteString("\r\n")
	var alternatives bytes.Buffer
	alternative := multipart.NewWriter(&alternatives)
	writePart(alternative, "text/plain; charset=utf-8", "", body)
	writePart(alternative, "text/calendar; charset=utf-8; method="+method, "", ics.String())
	alternative.Close()
	inner, _ := mixed.CreatePart(textproto.MIMEHeader{"Content-Type": {"multipart/alternative; boundary=" + alternative.Boundary()}})
	inner.Write(alternatives.Bytes())
	writePart(mixed, "application/ics; name=invite.ics", "attachment; filename=invite.ics", ics.String())
	mixed.Close()

	addr := s.msg.mailSMTP
	conn, err := net.DialTimeout("tcp", addr, 30*time.Second)
	if err != nil {
		return "E-WORK-SMTP-CONNECT", fmt.Errorf("the SMTP server is not reachable at %s: %w", addr, err)
	}
	conn.SetDeadline(time.Now().Add(time.Minute))
	host, _, _ := net.SplitHostPort(addr)
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return "E-WORK-SMTP-CONNECT", fmt.Errorf("greeting %s: %w", addr, err)
	}
	defer c.Close()
	if err := c.StartTLS(&tls.Config{ServerName: host, InsecureSkipVerify: isLoopback(host)}); err != nil {
		return "E-WORK-SMTP-TLS", fmt.Errorf("starting TLS with %s: %w", addr, err)
	}
	if err := c.Auth(smtp.PlainAuth("", s.msg.mailUser, s.msg.mailPass, host)); err != nil {
		return "E-WORK-SMTP-LOGIN", fmt.Errorf("logging in to %s as %s: %w", addr, s.msg.mailUser, err)
	}
	if err := c.Mail(from); err != nil {
		return "E-WORK-SMTP-SEND", fmt.Errorf("sender %s: %w", from, err)
	}
	if err := c.Rcpt(to); err != nil {
		return "E-WORK-SMTP-SEND", fmt.Errorf("recipient: %w", err)
	}
	w, err := c.Data()
	if err == nil {
		_, err = w.Write(msg.Bytes())
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		return "E-WORK-SMTP-SEND", fmt.Errorf("sending the mail: %w", err)
	}
	if err := c.Quit(); err != nil {
		log.Printf("work: SMTP quit: %v", err)
	}
	return "", nil
}

// isLoopback: Proton Mail Bridge only listens on loopback, with a self-signed
// certificate, so its certificate can't be checked and needn't be.
func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// ── workdays ─────────────────────────────────────────────────────────────────

// touchesWorkday says whether from–to overlaps the hours fromHour–toHour of a
// workday, in the server's time zone.
func touchesWorkday(from, to time.Time, fromHour, toHour int) bool {
	from, to = from.In(time.Local), to.In(time.Local)
	y, m, d := from.Date()
	for day := time.Date(y, m, d, 0, 0, 0, 0, time.Local); !day.After(to) && day.Before(from.AddDate(1, 0, 0)); day = day.AddDate(0, 0, 1) {
		if !workday(day) {
			continue
		}
		open := time.Date(day.Year(), day.Month(), day.Day(), fromHour, 0, 0, 0, time.Local)
		closes := time.Date(day.Year(), day.Month(), day.Day(), toHour, 0, 0, 0, time.Local)
		if from.Before(closes) && to.After(open) {
			return true
		}
	}
	return false
}

func workday(day time.Time) bool {
	switch day.Weekday() {
	case time.Saturday, time.Sunday:
		return false
	case time.Monday:
		if holiday(day.AddDate(0, 0, 1)) {
			return false
		}
	case time.Friday:
		if holiday(day.AddDate(0, 0, -1)) {
			return false
		}
	}
	return !holiday(day)
}

// holiday: the Austrian public holidays, and 24 December.
func holiday(day time.Time) bool {
	y, m, d := day.Date()
	switch {
	case m == 1 && (d == 1 || d == 6), m == 5 && d == 1, m == 8 && d == 15, m == 10 && d == 26, m == 11 && d == 1,
		m == 12 && (d == 8 || d == 24 || d == 25 || d == 26):
		return true
	}
	// Easter Monday, Ascension, Whit Monday, Corpus Christi
	afterEaster := int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Sub(easter(y)).Hours() / 24)
	return afterEaster == 1 || afterEaster == 39 || afterEaster == 50 || afterEaster == 60
}

// easter is Easter Sunday (Gregorian), by the anonymous algorithm.
func easter(y int) time.Time {
	a, b, c := y%19, y/100, y%100
	d, e := b/4, b%4
	f := (b + 8) / 25
	g := (b - f + 1) / 3
	h := (19*a + b - d - g + 15) % 30
	i, k := c/4, c%4
	l := (32 + 2*e + 2*i - h - k) % 7
	m := (a + 11*h + 22*l) / 451
	month := (h + l - 7*m + 114) / 31
	day := (h+l-7*m+114)%31 + 1
	return time.Date(y, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}

// formInKernzeit says whether a date and times as the suggestion form shows
// them fall into Kernzeit on a workday. All-day entries (no start) don't.
func formInKernzeit(date, start, end string) bool {
	from, err := time.ParseInLocation("2006-01-02 15:04", date+" "+start, time.Local)
	if start == "" || err != nil {
		return false
	}
	to := from.Add(time.Hour)
	if t, err := time.ParseInLocation("2006-01-02 15:04", date+" "+end, time.Local); end != "" && err == nil && t.After(from) {
		to = t
	}
	return touchesWorkday(from, to, coreFrom, coreTo)
}
