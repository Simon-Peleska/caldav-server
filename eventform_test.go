package main

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var etagRe = regexp.MustCompile(`name="etag" value="([^"]*)"`)

// formETag is the etag the edit form sends back, decoded as a browser does.
func formETag(t *testing.T, form string) string {
	t.Helper()
	m := etagRe.FindStringSubmatch(form)
	if m == nil {
		t.Fatalf("edit form has no etag:\n%s", form)
	}
	return html.UnescapeString(m[1])
}

func expectAll(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Fatalf("%s lacks %q:\n%s", what, want, body)
		}
	}
}

func TestUIEventDialogAddEditDelete(t *testing.T) {
	ts := newTestServer(t, t.TempDir())

	resp, body := uiDo(t, ts, "alice", "GET", "/~/event?view=week&date=2099-03-04", nil)
	expectUIStatus(t, "new form", resp, body, http.StatusOK)
	expectAll(t, "new form", body, "<h2>New event</h2>", `hx-post="/~/events?date=2099-03-04&amp;view=week"`,
		`name="date" type="date" required value="2099-03-04"`, `value="WE" checked>Wed`)
	if strings.Contains(body, "Delete") || strings.Contains(body, `name="etag"`) {
		t.Fatalf("new form offers delete or carries an etag:\n%s", body)
	}

	// A double click on the grid asks for the form at that time, or as all day on that date.
	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=week&date=2099-03-04&at=2099-03-05T14:30", nil)
	expectUIStatus(t, "new form at a time", resp, body, http.StatusOK)
	expectAll(t, "new form at a time", body, `name="date" type="date" required value="2099-03-05"`,
		`name="start" type="time" value="14:30"`, `name="end" type="time" value="15:30"`, `value="TH" checked>Thu`)
	if strings.Contains(body, `name="allday" checked`) {
		t.Fatalf("form at a time is all day:\n%s", body)
	}
	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=week&date=2099-03-04&at=2099-03-05T23:30", nil)
	expectUIStatus(t, "new form late at night", resp, body, http.StatusOK)
	expectAll(t, "new form late at night", body, `name="start" type="time" value="23:30"`, `name="end" type="time" value=""`)
	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=month&date=2099-03-04&at=2099-03-20", nil)
	expectUIStatus(t, "new all-day form", resp, body, http.StatusOK)
	expectAll(t, "new all-day form", body, `name="date" type="date" required value="2099-03-20"`, `name="allday" checked`)
	// Spring forward: the clock still reads 02:30–03:30, though 02:30 doesn't exist that day in Vienna.
	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=week&date=2026-03-29&at=2026-03-29T02:30", nil)
	expectUIStatus(t, "new form in the DST gap", resp, body, http.StatusOK)
	expectAll(t, "new form in the DST gap", body, `name="start" type="time" value="02:30"`, `name="end" type="time" value="03:30"`)
	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=week&date=2099-03-04&at=2099-13-40", nil)
	expectUIStatus(t, "new form with a bad at", resp, body, http.StatusOK)
	expectAll(t, "new form with a bad at", body, `name="date" type="date" required value="2099-03-04"`, `name="start" type="time" value=""`)

	resp, body = uiDo(t, ts, "alice", "POST", "/~/events?view=list", url.Values{
		"summary": {"Yoga"}, "location": {"Studio 2, Wien"}, "date": {"2099-03-02"}, "start": {"18:00"}, "end": {"19:30"},
		"freq": {"WEEKLY"}, "interval": {"2"}, "byday": {"WE", "MO"}, "ends": {"count"}, "count": {"6"}})
	expectUIStatus(t, "add", resp, body, http.StatusOK)
	name := regexp.MustCompile(`name=([A-Za-z0-9]+\.ics)`).FindStringSubmatch(body)
	if name == nil {
		t.Fatalf("no edit link in:\n%s", body)
	}
	stored := do(t, ts, "alice", "GET", "/alice/calendar/"+name[1], "")
	expectAll(t, "stored event", stored.body, "LOCATION:Studio 2\\, Wien\r\n", "DTSTART:20990302T180000\r\n", "DTEND:20990302T193000\r\n",
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE;COUNT=6\r\n")

	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=list&name="+name[1], nil)
	expectUIStatus(t, "edit form", resp, body, http.StatusOK)
	expectAll(t, "edit form", body, "<h2>Edit event</h2>", `hx-put="/~/events?name=`+name[1]+`&amp;view=list"`,
		`hx-delete="/~/events?name=`+name[1]+`&amp;view=list"`, `value="Yoga"`, `value="Studio 2, Wien"`,
		`name="start" type="time" value="18:00"`, `name="end" type="time" value="19:30"`, `name="end_date" type="date" value=""`,
		`<option value="WEEKLY" selected>`, `name="interval" type="number" min="1" max="999" value="2"`,
		`value="MO" checked>Mon`, `value="WE" checked>Wed`, `value="TU">Tue`, `value="count" checked`, `value="6"`,
		"Changes apply to every occurrence.")
	etag := formETag(t, body)

	// Edited into a two-day, all-day, one-off event without a location.
	edit := url.Values{"etag": {etag}, "summary": {"Retreat"}, "allday": {"on"}, "date": {"2099-03-03"}, "end_date": {"2099-03-04"}}
	resp, body = uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name="+name[1], edit)
	expectUIStatus(t, "edit", resp, body, http.StatusOK)
	expectAll(t, "list after edit", body, "Retreat", "until Wed 4 Mar", `<div id="error" role="alert" hx-swap-oob="innerHTML"></div>`)
	stored = do(t, ts, "alice", "GET", "/alice/calendar/"+name[1], "")
	expectAll(t, "edited event", stored.body, "SUMMARY:Retreat\r\n", "DTSTART;VALUE=DATE:20990303\r\n", "DTEND;VALUE=DATE:20990305\r\n")
	for _, gone := range []string{"Yoga", "LOCATION", "RRULE", "T180000"} {
		if strings.Contains(stored.body, gone) {
			t.Fatalf("edited event still has %q:\n%s", gone, stored.body)
		}
	}

	// The form was opened before that edit: saving it again would undo it.
	resp, body = uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name="+name[1], edit)
	expectUIStatus(t, "stale edit", resp, body, http.StatusConflict)
	expectAll(t, "stale edit", body, "E-UI-EDIT-CONFLICT")

	_, body = uiDo(t, ts, "alice", "GET", "/~/event?view=list&name="+name[1], nil)
	expectAll(t, "all-day form", body, `name="allday" checked`, `name="end_date" type="date" value="2099-03-04"`, `<option value="" selected>Never</option>`)

	resp, body = uiDo(t, ts, "alice", "DELETE", "/~/events?view=list&name="+name[1], nil)
	expectUIStatus(t, "delete", resp, body, http.StatusOK)
	expectStatus(t, "caldav get after delete", do(t, ts, "alice", "GET", "/alice/calendar/"+name[1], ""), http.StatusNotFound)

	resp, body = uiDo(t, ts, "alice", "GET", "/~/event?view=list&name="+name[1], nil)
	expectUIStatus(t, "open deleted", resp, body, http.StatusNotFound)
	expectAll(t, "open deleted", body, "E-UI-OPEN-GONE")
	resp, body = uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name="+name[1], edit)
	expectUIStatus(t, "edit deleted", resp, body, http.StatusNotFound)
	expectAll(t, "edit deleted", body, "E-UI-EDIT-GONE")
}

// An event from another client keeps its zone, alarm, notes, exceptions and a
// rule the form can't show.
func TestUIEditKeepsWhatTheFormDoesNotShow(t *testing.T) {
	ts := newTestServer(t, t.TempDir())
	long := strings.Repeat("Bring the agenda and the minutes. ", 4)
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//other//EN\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:America/New_York\r\nBEGIN:STANDARD\r\nDTSTART:19701101T020000\r\nTZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:board\r\nDTSTAMP:20990101T000000Z\r\nSUMMARY:Board\r\n" +
		"DTSTART;TZID=America/New_York:20990112T090000\r\nDTEND;TZID=America/New_York:20990112T100000\r\n" +
		"RRULE:FREQ=MONTHLY;BYDAY=2TU\r\nEXDATE;TZID=America/New_York:20990209T090000\r\n" +
		foldLine("DESCRIPTION:"+long) +
		"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Board\r\nTRIGGER:-PT15M\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	expectStatus(t, "put", do(t, ts, "alice", "PUT", "/alice/calendar/board.ics", ics), http.StatusCreated)

	_, body := uiDo(t, ts, "alice", "GET", "/~/event?view=list&name=board.ics", nil)
	expectAll(t, "form", body, `<option value="KEEP" selected>Custom: FREQ=MONTHLY;BYDAY=2TU</option>`,
		`name="start" type="time" value="09:00"`, "Times are in America/New_York.")
	etag := formETag(t, body)

	resp, body := uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name=board.ics", url.Values{"etag": {etag},
		"summary": {"Board meeting"}, "date": {"2099-01-12"}, "start": {"10:00"}, "end": {"11:30"}, "freq": {"KEEP"}})
	expectUIStatus(t, "edit", resp, body, http.StatusOK)
	stored := do(t, ts, "alice", "GET", "/alice/calendar/board.ics", "").body
	expectAll(t, "edited event", stored, "UID:board\r\n", "SUMMARY:Board meeting\r\n",
		"DTSTART;TZID=America/New_York:20990112T100000\r\n", "DTEND;TZID=America/New_York:20990112T113000\r\n",
		"RRULE:FREQ=MONTHLY;BYDAY=2TU\r\n", "EXDATE;TZID=America/New_York:20990209T100000\r\n",
		foldLine("DESCRIPTION:"+long), "TRIGGER:-PT15M\r\n", "TZID:America/New_York\r\nBEGIN:STANDARD", "PRODID:-//other//EN\r\n")
	if strings.Count(stored, "DTSTAMP") != 1 || strings.Count(stored, "SUMMARY:") != 1 || strings.Index(stored, "DTSTART;TZID") > strings.Index(stored, "BEGIN:VALARM") {
		t.Fatalf("properties doubled, or written after the alarm:\n%s", stored)
	}

	// A daily rule ending on a day ends at that day's last second in New York, in UTC.
	_, body = uiDo(t, ts, "alice", "GET", "/~/event?view=list&name=board.ics", nil)
	etag = formETag(t, body)
	resp, body = uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name=board.ics", url.Values{"etag": {etag},
		"summary": {"Board meeting"}, "date": {"2099-01-12"}, "start": {"10:00"}, "freq": {"DAILY"}, "ends": {"until"}, "until": {"2099-04-01"}})
	expectUIStatus(t, "edit until", resp, body, http.StatusOK)
	stored = do(t, ts, "alice", "GET", "/alice/calendar/board.ics", "").body
	expectAll(t, "daily event", stored, "RRULE:FREQ=DAILY;UNTIL=20990402T035959Z\r\n", "DTEND;TZID=America/New_York:20990112T110000\r\n")

	// All day now: the excluded date would no longer match the start's type.
	_, body = uiDo(t, ts, "alice", "GET", "/~/event?view=list&name=board.ics", nil)
	expectAll(t, "daily form", body, `<option value="DAILY" selected>`, `value="until" checked`, `name="until" type="date" value="2099-04-01"`)
	etag = formETag(t, body)
	resp, body = uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name=board.ics", url.Values{"etag": {etag},
		"summary": {"Board day"}, "allday": {"on"}, "date": {"2099-01-12"}, "freq": {"DAILY"}, "ends": {"until"}, "until": {"2099-04-01"}})
	expectUIStatus(t, "edit all day", resp, body, http.StatusOK)
	stored = do(t, ts, "alice", "GET", "/alice/calendar/board.ics", "").body
	expectAll(t, "all-day event", stored, "DTSTART;VALUE=DATE:20990112\r\n", "RRULE:FREQ=DAILY;UNTIL=20990401\r\n",
		"EXDATE;VALUE=DATE:20990209\r\n", "TRIGGER:-PT15M\r\n")
	if strings.Count(stored, "EXDATE") != 1 {
		t.Fatalf("all-day event kept the timed exception:\n%s", stored)
	}
}

// Events from other clients written in ways our own never are.
func TestUIEditOtherClientsEvents(t *testing.T) {
	ts := newTestServer(t, t.TempDir())
	put := func(name, props string) string {
		ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + name + "\r\nDTSTAMP:20990101T000000Z\r\nSUMMARY:" + name + "\r\n" + props + "END:VEVENT\r\nEND:VCALENDAR\r\n"
		expectStatus(t, "put "+name, do(t, ts, "alice", "PUT", "/alice/calendar/"+name+".ics", ics), http.StatusCreated)
		_, body := uiDo(t, ts, "alice", "GET", "/~/event?view=list&name="+name+".ics", nil)
		return body
	}
	save := func(name string, form url.Values) string {
		_, body := uiDo(t, ts, "alice", "GET", "/~/event?view=list&name="+name+".ics", nil)
		form.Set("etag", formETag(t, body))
		resp, body := uiDo(t, ts, "alice", "PUT", "/~/events?view=list&name="+name+".ics", form)
		expectUIStatus(t, "save "+name, resp, body, http.StatusOK)
		return do(t, ts, "alice", "GET", "/alice/calendar/"+name+".ics", "").body
	}

	// UTC is edited in UTC: in Vienna this Monday-night series would fall on Tuesdays.
	body := put("utc", "DTSTART:20990105T233000Z\r\nDTEND:20990106T003000Z\r\nRRULE:FREQ=WEEKLY\r\n")
	expectAll(t, "utc form", body, "Times are in UTC.", `name="date" type="date" required value="2099-01-05"`, `name="start" type="time" value="23:30"`, `value="MO" checked>Mon`, `value="TU">Tue`)
	stored := save("utc", url.Values{"summary": {"utc"}, "date": {"2099-01-05"}, "start": {"23:30"}, "end_date": {"2099-01-06"}, "end": {"00:30"}, "freq": {"WEEKLY"}, "byday": {"MO"}})
	expectAll(t, "utc saved", stored, "DTSTART:20990105T233000Z\r\n", "DTEND:20990106T003000Z\r\n", "RRULE:FREQ=WEEKLY;BYDAY=MO\r\n")

	// DURATION is shown as an end, and saved as one.
	body = put("long", "DTSTART:20990112T090000\r\nDURATION:PT3H\r\n")
	expectAll(t, "duration form", body, `name="end" type="time" value="12:00"`)
	stored = save("long", url.Values{"summary": {"long renamed"}, "date": {"2099-01-12"}, "start": {"09:00"}, "end": {"12:00"}})
	expectAll(t, "duration saved", stored, "DTEND:20990112T120000\r\n")
	if strings.Contains(stored, "DURATION") {
		t.Fatalf("DURATION next to DTEND:\n%s", stored)
	}

	// An end in another zone is shown in the start's.
	body = put("zones", "DTSTART;TZID=America/New_York:20990112T090000\r\nDTEND:20990112T153000Z\r\n")
	expectAll(t, "zones form", body, `name="end" type="time" value="10:30"`)

	// A kept custom rule's UNTIL takes the new start's type; the cancelled second Tuesday stays cancelled.
	put("custom", "DTSTART;TZID=America/New_York:20990113T090000\r\nDTEND;TZID=America/New_York:20990113T100000\r\n"+
		"RRULE:FREQ=MONTHLY;BYDAY=2TU;UNTIL=20990601T035959Z\r\nEXDATE;TZID=America/New_York:20990210T090000\r\n")
	stored = save("custom", url.Values{"summary": {"custom"}, "allday": {"on"}, "date": {"2099-01-13"}, "freq": {"KEEP"}})
	expectAll(t, "custom all day", stored, "RRULE:FREQ=MONTHLY;BYDAY=2TU;UNTIL=20990531\r\n", "EXDATE;VALUE=DATE:20990210\r\n")
	stored = save("custom", url.Values{"summary": {"custom"}, "date": {"2099-01-13"}, "start": {"08:00"}, "freq": {"KEEP"}})
	expectAll(t, "custom timed", stored, "RRULE:FREQ=MONTHLY;BYDAY=2TU;UNTIL=20990531T235959\r\n", "EXDATE:20990210T080000\r\n")

	// Moving a Mon/Wed series' start to Wednesday leaves the cancelled Monday cancelled.
	put("twice", "DTSTART:20990105T090000\r\nDTEND:20990105T100000\r\nRRULE:FREQ=WEEKLY;BYDAY=MO,WE\r\nEXDATE:20990112T090000\r\n")
	stored = save("twice", url.Values{"summary": {"twice"}, "date": {"2099-01-07"}, "start": {"09:00"}, "freq": {"WEEKLY"}, "byday": {"MO", "WE"}})
	expectAll(t, "twice moved", stored, "DTSTART:20990107T090000\r\n", "EXDATE:20990112T090000\r\n")

	// RDATE series keep their exceptions though the form shows no repeat.
	put("dates", "DTSTART:20990105T090000\r\nRDATE:20990110T090000,20990115T090000\r\nEXDATE:20990110T090000\r\n")
	stored = save("dates", url.Values{"summary": {"dates renamed"}, "date": {"2099-01-05"}, "start": {"09:00"}})
	expectAll(t, "rdate saved", stored, "RDATE:20990110T090000,20990115T090000\r\n", "EXDATE:20990110T090000\r\n")
}

func TestUIEventDialogErrors(t *testing.T) {
	ts := newTestServer(t, t.TempDir())
	todo := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTODO\r\nUID:todo\r\nSUMMARY:Taxes\r\nDUE:20990101T100000\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
	expectStatus(t, "put todo", do(t, ts, "alice", "PUT", "/alice/calendar/todo.ics", todo), http.StatusCreated)
	expectStatus(t, "put event", do(t, ts, "alice", "PUT", "/alice/calendar/a.ics", event("a")), http.StatusCreated)
	_, form := uiDo(t, ts, "alice", "GET", "/~/event?view=list&name=a.ics", nil)
	etag := formETag(t, form)

	cases := []struct {
		method, path string
		form         url.Values
		status       int
		code         string
	}{
		{"GET", "/~/event?view=list&name=../x.ics", nil, http.StatusBadRequest, "E-UI-OPEN-BAD-EVENT"},
		{"GET", "/~/event?view=list&name=todo.ics", nil, http.StatusUnprocessableEntity, "E-UI-OPEN-TODO"},
		{"PUT", "/~/events?view=list&name=no-suffix", url.Values{}, http.StatusBadRequest, "E-UI-EDIT-BAD-EVENT"},
		{"PUT", "/~/events?view=list&name=todo.ics", url.Values{"etag": {do(t, ts, "alice", "GET", "/alice/calendar/todo.ics", "").etag}, "summary": {"x"}}, http.StatusUnprocessableEntity, "E-UI-EDIT-TODO"},
		{"PUT", "/~/events?view=list&name=a.ics", url.Values{"etag": {etag}, "summary": {"x"}, "date": {"2099-01-01"}}, http.StatusUnprocessableEntity, "E-UI-FORM-START"},
		{"PUT", "/~/events?view=list&name=a.ics", url.Values{"etag": {etag}, "summary": {""}}, http.StatusUnprocessableEntity, "E-UI-EVENT-SUMMARY"},
	}
	for _, c := range cases {
		resp, body := uiDo(t, ts, "alice", c.method, c.path, c.form)
		expectUIStatus(t, c.code, resp, body, c.status)
		if !strings.Contains(body, c.code) || resp.Header.Get("HX-Retarget") != "#error" {
			t.Fatalf("%s: body %q, retarget %q", c.code, body, resp.Header.Get("HX-Retarget"))
		}
	}
	// Bob can't open or change alice's event.
	resp, body := uiDo(t, ts, "bob", "GET", "/~/event?view=list&name=a.ics", nil)
	expectUIStatus(t, "bob opens", resp, body, http.StatusNotFound)
	resp, body = uiDo(t, ts, "bob", "PUT", "/~/events?view=list&name=a.ics", url.Values{"etag": {etag}, "summary": {"mine"}, "date": {"2099-01-01"}, "allday": {"on"}})
	expectUIStatus(t, "bob edits", resp, body, http.StatusNotFound)
}
