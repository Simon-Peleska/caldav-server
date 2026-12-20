package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func putICS(t *testing.T, ts *httptest.Server, name, vevents string) {
	t.Helper()
	body := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" + vevents + "END:VCALENDAR\r\n"
	got := do(t, ts, "alice", "PUT", "/alice/calendar/"+name+".ics", body)
	if got.status != http.StatusCreated && got.status != http.StatusNoContent {
		t.Fatalf("PUT %s: %d %s", name, got.status, got.body)
	}
}

const workSeries = "BEGIN:VEVENT\r\nUID:work-weekdays\r\nSUMMARY:Arbeit\r\nDTSTART;TZID=Europe/Vienna:20300107T090000\r\n" +
	"DTEND;TZID=Europe/Vienna:20300107T170000\r\nRRULE:FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR\r\nEND:VEVENT\r\n"

func TestLeavingWorkEndsThatDaysWork(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	putICS(t, ts, "work", workSeries)
	ctx := context.Background()
	at := func(day, h, m int) time.Time { return time.Date(2030, 1, day, h, m, 0, 0, time.Local) }
	object := func() string { return do(t, ts, "alice", "GET", "/alice/calendar/work.ics", "").body }

	text, code, err := s.endWork(ctx, "alice", at(15, 16, 10))
	if err != nil || text != "Arbeit on Tue 15 Jan now ends 16:10 (was 17:00)." {
		t.Fatalf("leaving early: %q %s %v", text, code, err)
	}
	if got := object(); !strings.Contains(got, "RRULE:FREQ=WEEKLY") ||
		!strings.Contains(got, "RECURRENCE-ID;TZID=Europe/Vienna:20300115T090000\r\nDTSTART;TZID=Europe/Vienna:20300115T090000\r\nDTEND;TZID=Europe/Vienna:20300115T161000\r\nUID:work-weekdays\r\nSUMMARY:Arbeit\r\nEND:VEVENT\r\n") {
		t.Fatalf("no changed occurrence for the 15th:\n%s", got)
	}

	// Leaving again later the same day (back from lunch, say) replaces the change.
	text, _, err = s.endWork(ctx, "alice", at(15, 18, 30))
	if err != nil || text != "Arbeit on Tue 15 Jan now ends 18:30 (was 16:10)." {
		t.Fatalf("staying late: %q %v", text, err)
	}
	if got := object(); strings.Count(got, "RECURRENCE-ID") != 1 || !strings.Contains(got, "DTEND;TZID=Europe/Vienna:20300115T183000") {
		t.Fatalf("want one changed occurrence ending 18:30:\n%s", got)
	}

	resp, body := uiDo(t, ts, "alice", "GET", "/~/?view=week&date=2030-01-15", nil)
	expectUIStatus(t, "week", resp, body, http.StatusOK)
	if n := strings.Count(body, "</span> Arbeit</div>"); n != 5 || !strings.Contains(body, `title="09:00–18:30 Arbeit"`) || strings.Count(body, `title="09:00–17:00 Arbeit"`) != 4 {
		t.Fatalf("week should show Arbeit 5 times, the 15th until 18:30:\n%s", body)
	}

	// Nothing to end on a Saturday, nor before work started.
	before := object()
	for _, a := range []time.Time{at(19, 15, 0), at(16, 8, 0)} {
		text, _, err = s.endWork(ctx, "alice", a)
		if err != nil || !strings.Contains(text, "nothing changed") || object() != before {
			t.Fatalf("leaving at %s: %q %v", a, text, err)
		}
	}

	// A series that stopped repeating ignores the changed day it kept.
	putICS(t, ts, "former", "BEGIN:VEVENT\r\nUID:former\r\nSUMMARY:Arbeit\r\nDTSTART:20300121T090000\r\nDTEND:20300121T170000\r\nEND:VEVENT\r\n"+
		"BEGIN:VEVENT\r\nUID:former\r\nRECURRENCE-ID:20300127T090000\r\nSUMMARY:Arbeit\r\nDTSTART:20300127T090000\r\nDTEND:20300127T170000\r\nEND:VEVENT\r\n")
	former := do(t, ts, "alice", "GET", "/alice/calendar/former.ics", "").body
	if text, _, err := s.endWork(ctx, "alice", at(27, 16, 0)); err != nil || !strings.Contains(text, "nothing changed") ||
		do(t, ts, "alice", "GET", "/alice/calendar/former.ics", "").body != former {
		t.Fatalf("leftover override of a single entry: %q %v", text, err)
	}

	// An all-day change of a timed series isn't work that started at midnight.
	putICS(t, ts, "work", workSeries+"BEGIN:VEVENT\r\nUID:work-weekdays\r\nRECURRENCE-ID;TZID=Europe/Vienna:20300122T090000\r\n"+
		"SUMMARY:Arbeit\r\nDTSTART;VALUE=DATE:20300122\r\nDTEND;VALUE=DATE:20300123\r\nEND:VEVENT\r\n")
	before = object()
	if text, _, err := s.endWork(ctx, "alice", at(22, 16, 0)); err != nil || !strings.Contains(text, "nothing changed") || object() != before {
		t.Fatalf("all-day change: %q %v\n%s", text, err, object())
	}

	// A single work entry just gets a new end.
	putICS(t, ts, "sunday", "BEGIN:VEVENT\r\nUID:sunday\r\nSUMMARY:arbeit\r\nDTSTART:20300120T100000\r\nDTEND:20300120T140000\r\nEND:VEVENT\r\n")
	text, _, err = s.endWork(ctx, "alice", at(20, 12, 0))
	got := do(t, ts, "alice", "GET", "/alice/calendar/sunday.ics", "").body
	if err != nil || text != "arbeit on Sun 20 Jan now ends 12:00 (was 14:00)." || !strings.Contains(got, "DTEND:20300120T120000") || strings.Contains(got, "RECURRENCE-ID") {
		t.Fatalf("single entry: %q %v\n%s", text, err, got)
	}
}

// Days a calendar app already changed: moved, moved to another day, cancelled,
// or with notes and an alarm of their own. And the series' VALARM and notes
// carry over to a day the server changes.
func TestLeavingWorkKeepsClientChanges(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	alarm := "BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Go\r\nTRIGGER:-PT15M\r\nEND:VALARM\r\n"
	putICS(t, ts, "work", strings.Replace(workSeries, "END:VEVENT", "DESCRIPTION:office\r\n"+alarm+"END:VEVENT", 1)+
		"BEGIN:VEVENT\r\nUID:work-weekdays\r\nRECURRENCE-ID;TZID=Europe/Vienna:20300116T090000\r\nSUMMARY:Arbeit\r\nDESCRIPTION:bring laptop\r\n"+
		"DTSTART;TZID=Europe/Vienna:20300116T130000\r\nDURATION:PT4H\r\n"+alarm+"END:VEVENT\r\n"+
		"BEGIN:VEVENT\r\nUID:work-weekdays\r\nRECURRENCE-ID;TZID=Europe/Vienna:20300117T090000\r\nSTATUS:CANCELLED\r\n"+
		"DTSTART;TZID=Europe/Vienna:20300117T090000\r\nDTEND;TZID=Europe/Vienna:20300117T170000\r\nEND:VEVENT\r\n"+
		"BEGIN:VEVENT\r\nUID:work-weekdays\r\nRECURRENCE-ID;TZID=Europe/Vienna:20300118T090000\r\nSUMMARY:Arbeit\r\n"+
		"DTSTART;TZID=Europe/Vienna:20300119T100000\r\nDTEND;TZID=Europe/Vienna:20300119T140000\r\nEND:VEVENT\r\n")
	ctx := context.Background()
	at := func(day, h, m int) time.Time { return time.Date(2030, 1, day, h, m, 0, 0, time.Local) }
	object := func() string { return do(t, ts, "alice", "GET", "/alice/calendar/work.ics", "").body }

	// Before the moved start, on the cancelled day, and on the day the occurrence moved away from.
	before := object()
	for _, a := range []time.Time{at(16, 11, 0), at(17, 16, 0), at(18, 15, 0)} {
		if text, _, err := s.endWork(ctx, "alice", a); err != nil || !strings.Contains(text, "nothing changed") || object() != before {
			t.Fatalf("leaving at %s: %q %v\n%s", a, text, err, object())
		}
	}

	if text, _, err := s.endWork(ctx, "alice", at(16, 15, 0)); err != nil || text != "Arbeit on Wed 16 Jan now ends 15:00 (was 17:00)." {
		t.Fatalf("moved occurrence: %q %v", text, err)
	}
	got := object()
	expectAll(t, "moved occurrence", got, "DTSTART;TZID=Europe/Vienna:20300116T130000\r\nDTEND;TZID=Europe/Vienna:20300116T150000\r\n", "DESCRIPTION:bring laptop\r\n")
	if strings.Contains(got, "DURATION") || strings.Count(got, "BEGIN:VALARM") != 2 || strings.Count(got, "RECURRENCE-ID") != 3 {
		t.Fatalf("the moved occurrence should keep its alarm and notes and lose its duration:\n%s", got)
	}

	if text, _, err := s.endWork(ctx, "alice", at(19, 12, 0)); err != nil || text != "Arbeit on Sat 19 Jan now ends 12:00 (was 14:00)." {
		t.Fatalf("occurrence moved to Saturday: %q %v", text, err)
	}
	if !strings.Contains(object(), "DTSTART;TZID=Europe/Vienna:20300119T100000\r\nDTEND;TZID=Europe/Vienna:20300119T120000\r\n") {
		t.Fatalf("Saturday's occurrence should end 12:00:\n%s", object())
	}

	if _, _, err := s.endWork(ctx, "alice", at(14, 16, 0)); err != nil {
		t.Fatal(err)
	}
	got = object()
	monday := got[strings.Index(got, "RECURRENCE-ID;TZID=Europe/Vienna:20300114T090000"):]
	monday = monday[:strings.Index(monday, "END:VEVENT")]
	if !strings.Contains(monday, "DESCRIPTION:office") || !strings.Contains(monday, "TRIGGER:-PT15M") || strings.Contains(monday, "RRULE") {
		t.Fatalf("a new changed occurrence should copy the series without its rule:\n%s", got)
	}

	// Moving the series to 08:00 in the web UI keeps the changed days matched to their occurrences.
	_, body := uiDo(t, ts, "alice", "GET", "/~/event?view=list&name=work.ics", nil)
	resp, body := uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name=work.ics", url.Values{"etag": {formETag(t, body)},
		"summary": {"Arbeit"}, "date": {"2030-01-07"}, "start": {"08:00"}, "end": {"16:00"}, "freq": {"WEEKLY"}, "interval": {"1"},
		"byday": {"MO", "TU", "WE", "TH", "FR"}, "ends": {"never"}})
	expectUIStatus(t, "move the series", resp, body, http.StatusOK)
	expectAll(t, "moved series", object(), "RECURRENCE-ID;TZID=Europe/Vienna:20300114T080000\r\n", "RECURRENCE-ID;TZID=Europe/Vienna:20300117T080000\r\n")
	resp, body = uiDo(t, ts, "alice", "GET", "/~/?view=day&date=2030-01-14", nil)
	expectUIStatus(t, "day", resp, body, http.StatusOK)
	if strings.Count(body, "</span> Arbeit</div>") != 1 || !strings.Contains(body, `title="09:00–16:00 Arbeit"`) {
		t.Fatalf("Monday should show only its changed occurrence:\n%s", body)
	}
	if _, _, err := s.endWork(ctx, "alice", at(14, 17, 0)); err != nil || strings.Count(object(), "RECURRENCE-ID") != 4 {
		t.Fatalf("leaving again should change Monday's occurrence, not add one: %v\n%s", err, object())
	}
}

func TestGridShowsChangedOccurrences(t *testing.T) {
	ts := newTestServer(t, t.TempDir())
	putICS(t, ts, "work", workSeries+
		"BEGIN:VEVENT\r\nUID:work-weekdays\r\nRECURRENCE-ID;TZID=Europe/Vienna:20300117T090000\r\nSUMMARY:Arbeit (late)\r\n"+
		"DTSTART;TZID=Europe/Vienna:20300117T100000\r\nDTEND;TZID=Europe/Vienna:20300117T120000\r\nEND:VEVENT\r\n"+
		"BEGIN:VEVENT\r\nUID:work-weekdays\r\nRECURRENCE-ID;TZID=Europe/Vienna:20300118T090000\r\nSTATUS:CANCELLED\r\n"+
		"DTSTART;TZID=Europe/Vienna:20300118T090000\r\nDTEND;TZID=Europe/Vienna:20300118T170000\r\nEND:VEVENT\r\n")
	resp, body := uiDo(t, ts, "alice", "GET", "/~/?view=week&date=2030-01-15", nil)
	expectUIStatus(t, "week", resp, body, http.StatusOK)
	if strings.Count(body, `title="09:00–17:00 Arbeit"`) != 3 || !strings.Contains(body, `title="10:00–12:00 Arbeit (late)"`) {
		t.Fatalf("want Mon–Wed as planned, Thursday moved and Friday cancelled:\n%s", body)
	}
}

func TestSignalAPI(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	f := fakeSignalDaemon(t, s)
	// Today's work runs from midnight, so it has started whenever the test runs,
	// except in the first minute, which leaving truncates to midnight itself.
	now := time.Now()
	if now.Hour() == 0 && now.Minute() == 0 {
		t.Skip("the first minute of the day")
	}
	week := midnight(now).AddDate(0, 0, -7)
	putICS(t, ts, "work", "BEGIN:VEVENT\r\nUID:w\r\nSUMMARY:Arbeit\r\nDTSTART;TZID=Europe/Vienna:"+week.Format("20060102")+"T000000\r\n"+
		"DTEND;TZID=Europe/Vienna:"+week.Format("20060102")+"T233000\r\nRRULE:FREQ=DAILY\r\nEND:VEVENT\r\n")
	signal := func(body string) reply {
		t.Helper()
		return do(t, ts, "alice", "POST", "/~/api/signal", body, "Content-Type", "application/json")
	}

	got := signal(`{"type":"left","place":"work"}`)
	clock := time.Now().Format("15:04")
	if got.status != http.StatusOK || !strings.Contains(got.body, `"status":"done"`) || !strings.Contains(got.body, "Arbeit today now ends ") {
		t.Fatalf("left work: %d %s", got.status, got.body)
	}
	if sent := <-f.sent; !strings.HasPrefix(sent.text, "🏢 Arbeit today now ends ") || !strings.Contains(sent.text, "(was 23:30)") {
		t.Fatalf("Signal got %q", sent.text)
	}
	resp, body := uiDo(t, ts, "alice", "GET", "/~/?view=day&date="+now.Format("2006-01-02"), nil)
	expectUIStatus(t, "day", resp, body, http.StatusOK)
	if !strings.Contains(body, `title="00:00–`) || strings.Contains(body, `title="00:00–23:30 Arbeit"`) && clock != "23:30" {
		t.Fatalf("today's work should end at about %s:\n%s", clock, body)
	}

	if got := signal(`{"type":"left","place":"work"}`); !strings.Contains(got.body, `"status":"repeat"`) {
		t.Fatalf("a repeat within 10 minutes: %s", got.body)
	}
	if got := signal(`{"type":"arrived","place":"home","at":"` + now.Format(time.RFC3339) + `"}`); !strings.Contains(got.body, `"status":"recorded"`) {
		t.Fatalf("arrived home: %s", got.body)
	}
	// Back for the keys: arriving at work in between makes the next leave count.
	if got := signal(`{"type":"arrived","place":"work"}`); !strings.Contains(got.body, `"status":"recorded"`) {
		t.Fatalf("arrived work: %s", got.body)
	}
	if got := signal(`{"type":"left","place":"work"}`); !strings.Contains(got.body, `"status":"done"`) {
		t.Fatalf("leaving again after coming back: %s", got.body)
	}
	if sent := <-f.sent; !strings.HasPrefix(sent.text, "🏢 Arbeit today now ends ") {
		t.Fatalf("Signal got %q", sent.text)
	}
	for body, code := range map[string]string{
		`nope`:                             "E-COACH-SIGNAL-JSON",
		`{"type":"jumped","place":"work"}`: "E-COACH-SIGNAL-TYPE",
		`{"type":"left","place":"park"}`:   "E-COACH-SIGNAL-TYPE",
		`{"type":"left","place":"work","at":"yesterday"}`:                                       "E-COACH-SIGNAL-AT",
		`{"type":"left","place":"work","at":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}`: "E-COACH-SIGNAL-AT",
	} {
		if got := signal(body); got.status != http.StatusBadRequest || !strings.Contains(got.body, code) {
			t.Errorf("%s: %d %s, want 400 %s", body, got.status, got.body, code)
		}
	}
	select {
	case sent := <-f.sent:
		t.Fatalf("only leaving work is announced, got %q", sent.text)
	default:
	}
}
