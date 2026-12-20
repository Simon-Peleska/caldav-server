package main

// The coach's inputs: signals from iOS Shortcuts automations ("left work",
// "arrived home"). Each one is stored, then acted on. For now only leaving
// work does something: the day's work entry ends when the user actually left.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

const coachSchema = `
CREATE TABLE IF NOT EXISTS signals (
	user     TEXT NOT NULL,
	at       INTEGER NOT NULL,
	type     TEXT NOT NULL,
	place    TEXT NOT NULL,
	received INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS signals_user_at ON signals (user, at);`

// iOS location automations fire late, twice or never; a repeat within this
// window is the same signal.
const signalRepeat = 10 * time.Minute

type signalRequest struct {
	Type  string `json:"type"`
	Place string `json:"place"`
	At    string `json:"at"` // RFC 3339; empty: now
}

func (s *server) apiSignal(w http.ResponseWriter, r *http.Request, user string) {
	now := time.Now()
	var req signalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		apiError(w, http.StatusBadRequest, "E-COACH-SIGNAL-JSON", fmt.Errorf("the body must be JSON like {\"type\":\"left\",\"place\":\"work\"}: %w", err))
		return
	}
	log.Printf("api %s: signal %+v", user, req)
	if req.Type != "left" && req.Type != "arrived" || req.Place != "home" && req.Place != "work" {
		apiError(w, http.StatusBadRequest, "E-COACH-SIGNAL-TYPE", fmt.Errorf("type must be left or arrived and place home or work, not %q / %q", req.Type, req.Place))
		return
	}
	at := now
	if req.At != "" {
		t, err := time.Parse(time.RFC3339, req.At)
		if err != nil || t.After(now.Add(5*time.Minute)) || t.Before(now.Add(-24*time.Hour)) {
			apiError(w, http.StatusBadRequest, "E-COACH-SIGNAL-AT", fmt.Errorf("at must be an RFC 3339 time within the last 24 hours, not %q", req.At))
			return
		}
		at = t
	}

	// An accepted signal is acted on (or forgotten) to the end, even when the
	// phone drops the request on its way out of the office Wi-Fi.
	ctx := context.WithoutCancel(r.Context())
	fresh, code, err := s.saveSignal(ctx, user, req.Type, req.Place, at, now)
	if err != nil {
		apiError(w, http.StatusInternalServerError, code, err)
		return
	}
	if !fresh {
		log.Printf("coach %s: %s %s at %s is a repeat, ignored", user, req.Type, req.Place, at.Format(time.DateTime))
		writeSignalAnswer(w, "repeat", "")
		return
	}
	if req.Type != "left" || req.Place != "work" {
		writeSignalAnswer(w, "recorded", "")
		return
	}

	text, code, err := s.endWork(ctx, user, at.In(time.Local).Truncate(time.Minute))
	if err != nil {
		apiError(w, http.StatusInternalServerError, code, err)
		s.forgetSignal(ctx, user, req.Type, req.Place, at)
		if user == s.msgUser() {
			s.notifyOnSignal(ctx, "work end error", "⚠️ "+code+" could not set when work ended: "+err.Error())
		}
		return
	}
	log.Printf("coach %s: %s", user, text)
	if user == s.msgUser() {
		s.notifyOnSignal(ctx, "work end", "🏢 "+text)
	}
	writeSignalAnswer(w, "done", text)
}

func (s *server) msgUser() string {
	if s.msg == nil {
		return ""
	}
	return s.msg.user
}

func writeSignalAnswer(w http.ResponseWriter, status, text string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": status, "message": text})
}

// saveSignal stores a signal unless the same one came in within signalRepeat
// of it, and says whether it was new. The opposite signal for the place in
// between (left, came back for the keys, left again) makes it new.
func (s *server) saveSignal(ctx context.Context, user, typ, place string, at, now time.Time) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM signals a WHERE user = ? AND type = ? AND place = ? AND at > ? AND at < ?
		AND NOT EXISTS (SELECT 1 FROM signals b WHERE b.user = a.user AND b.place = a.place AND b.type <> a.type
			AND b.at > min(a.at, ?) AND b.at < max(a.at, ?))`,
		user, typ, place, at.Add(-signalRepeat).UnixNano(), at.Add(signalRepeat).UnixNano(), at.UnixNano(), at.UnixNano()).Scan(&n); err != nil {
		return false, "E-COACH-SIGNAL-READ", err
	}
	if n > 0 {
		return false, "", nil
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO signals (user, at, type, place, received) VALUES (?, ?, ?, ?, ?)`,
		user, at.UnixNano(), typ, place, now.UnixNano()); err != nil {
		return false, "E-COACH-SIGNAL-SAVE", err
	}
	return true, "", nil
}

// forgetSignal drops a signal that couldn't be acted on, so sending it again
// isn't ignored as a repeat.
func (s *server) forgetSignal(ctx context.Context, user, typ, place string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM signals WHERE user = ? AND type = ? AND place = ? AND at = ?`, user, typ, place, at.UnixNano()); err != nil {
		log.Printf("E-COACH-SIGNAL-FORGET coach %s: could not drop the failed signal: %v", user, err)
	}
}

var workTitle = env("COACH_WORK_TITLE", "Arbeit")

// endWork makes the work entry that started today before at end at at. A
// repeating one gets a changed occurrence for the day (RECURRENCE-ID), so the
// series stays as it is. Leaving early is fine, and so is staying late.
func (s *server) endWork(ctx context.Context, user string, at time.Time) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", "E-COACH-WORK-BEGIN", err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT name, data FROM objects WHERE user = ? AND cal = ?`, user, uiCal)
	if err != nil {
		return "", "E-COACH-WORK-LOAD", err
	}
	day := midnight(at)
	var object string
	var data []byte
	var ev eventInfo
	var ruleStart, start time.Time // of the occurrence: as the rule gives it, and as it is
	for rows.Next() {
		var name string
		var d []byte
		if err := rows.Scan(&name, &d); err != nil {
			rows.Close()
			return "", "E-COACH-WORK-SCAN", err
		}
		e := parseEvent(d)
		if !strings.EqualFold(strings.TrimSpace(e.summary), workTitle) || e.allDay || e.start.IsZero() || e.todo || e.cancelled {
			continue
		}
		// Changed occurrences count where they are now, and cancelled ones not at all.
		rule := e
		rule.exdates = append([]time.Time(nil), e.exdates...)
		for _, x := range e.overrides {
			rule.exdates = append(rule.exdates, x.recurrenceID)
			if !x.cancelled && !x.allDay && !x.start.Before(day) && x.start.Before(at) && x.start.After(start) {
				object, data, ev, ruleStart, start = name, d, e, x.recurrenceID, x.start
			}
		}
		for _, t := range occurrences(rule, day, day.AddDate(0, 0, 1)) {
			if !t.Before(day) && t.Before(at) && t.After(start) {
				object, data, ev, ruleStart, start = name, d, e, t, t
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", "E-COACH-WORK-ROWS", err
	}
	when := "today"
	if !day.Equal(midnight(time.Now())) {
		when = "on " + day.Format("Mon 2 Jan")
	}
	if object == "" {
		return fmt.Sprintf("Left work at %s; no %q entry started %s before that, so nothing changed.", at.Format("15:04"), workTitle, when), "", nil
	}

	planned := occurrenceEnd(ev, ruleStart)
	for _, x := range ev.overrides {
		if x.recurrenceID.Equal(ruleStart) {
			planned = x.ends()
		}
	}
	newData := setOccurrenceEnd(data, ev, ruleStart, at)
	if _, err := tx.ExecContext(ctx, `UPDATE objects SET etag = ?, modified = ?, data = ? WHERE user = ? AND cal = ? AND name = ?`,
		etagOf(newData), time.Now().Unix(), newData, user, uiCal, object); err != nil {
		return "", "E-COACH-WORK-WRITE", err
	}
	if err := bumpCtag(ctx, tx, user, uiCal); err != nil {
		return "", "E-COACH-WORK-CTAG", err
	}
	if err := tx.Commit(); err != nil {
		return "", "E-COACH-WORK-COMMIT", err
	}
	return fmt.Sprintf("%s %s now ends %s (was %s).", ev.summary, when, at.Format("15:04"), planned.In(time.Local).Format("15:04")), "", nil
}

// setOccurrenceEnd makes the occurrence of ev whose rule start is ruleStart
// end at end. A single event gets a new DTEND. A repeating one gets the DTEND
// changed in the day's RECURRENCE-ID VEVENT, or a new one: a copy of the
// series' VEVENT (alarms, notes and all, since overrides inherit nothing)
// without its rule.
func setOccurrenceEnd(data []byte, ev eventInfo, ruleStart, end time.Time) []byte {
	loc := ruleStart.Location()
	dtend := stampTime("DTEND", ev.zone, end.In(loc))
	dtstamp := "DTSTAMP:" + time.Now().UTC().Format("20060102T150405Z")
	if !ev.repeats {
		return retimeEvent(data, stampTime("DTSTART", ev.zone, ev.start), dtend, ev.summary, ev.flexible)
	}
	unfolded := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(string(data))
	var b strings.Builder
	var master []string // the series' VEVENT
	var block []string  // a later VEVENT, held until we know whether it is this day's
	replaced := false
	inMaster, nested := false, 0
	for _, line := range strings.Split(strings.TrimRight(unfolded, "\r\n"), "\n") {
		line = strings.TrimRight(line, "\r")
		name, _, value, _ := splitProperty(line)
		isVEvent := strings.EqualFold(value, "VEVENT")
		switch {
		case name == "BEGIN" && isVEvent && master == nil:
			inMaster = true
		case name == "BEGIN" && isVEvent:
			block = []string{line}
			continue
		case block != nil:
			block = append(block, line)
			if name == "END" && isVEvent {
				if blockReplaces(block, ruleStart) {
					block = changeEnd(block, dtend, dtstamp)
					replaced = true
				}
				for _, l := range block {
					b.WriteString(foldLine(l))
				}
				block = nil
			}
			continue
		case name == "END" && strings.EqualFold(value, "VCALENDAR") && !replaced:
			skip := map[string]bool{"RRULE": true, "RDATE": true, "EXDATE": true, "EXRULE": true, "DTSTART": true, "DTEND": true, "DURATION": true, "DTSTAMP": true, "RECURRENCE-ID": true, "LAST-MODIFIED": true}
			nested = 0
			for _, l := range master {
				n, _, v, _ := splitProperty(l)
				switch {
				case n == "BEGIN" && strings.EqualFold(v, "VEVENT"):
					b.WriteString(foldLine(l))
					b.WriteString(dtstamp + "\r\n")
					b.WriteString(stampTime("RECURRENCE-ID", ev.zone, ruleStart) + "\r\n")
					b.WriteString(stampTime("DTSTART", ev.zone, ruleStart) + "\r\n")
					b.WriteString(dtend + "\r\n")
					continue
				case n == "BEGIN":
					nested++
				case n == "END" && !strings.EqualFold(v, "VEVENT"):
					nested--
				case nested == 0 && skip[n]:
					continue
				}
				b.WriteString(foldLine(l))
			}
		}
		if inMaster {
			master = append(master, line)
			if name == "BEGIN" && !isVEvent {
				nested++
			} else if name == "END" && nested > 0 {
				nested--
			} else if name == "END" && isVEvent {
				inMaster = false
			}
		}
		b.WriteString(foldLine(line))
	}
	return []byte(b.String())
}

// changeEnd gives a VEVENT's lines a new DTEND (dropping a DURATION) and DTSTAMP.
func changeEnd(block []string, dtend, dtstamp string) []string {
	var out []string
	nested := 0
	for _, l := range block {
		name, _, value, _ := splitProperty(l)
		switch {
		case name == "BEGIN" && !strings.EqualFold(value, "VEVENT"):
			nested++
		case name == "END" && nested > 0:
			nested--
		case nested == 0 && (name == "DTEND" || name == "DURATION"):
			continue
		case nested == 0 && name == "DTSTAMP":
			l = dtstamp
		case nested == 0 && name == "DTSTART":
			out = append(out, l, dtend)
			continue
		}
		out = append(out, l)
	}
	return out
}

// blockReplaces says whether a VEVENT's lines change the occurrence at start.
func blockReplaces(block []string, start time.Time) bool {
	for _, l := range block {
		if name, params, value, ok := splitProperty(l); ok && name == "RECURRENCE-ID" {
			t, _, _ := parseTime(value, params)
			return t.Equal(start)
		}
	}
	return false
}
