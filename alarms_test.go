package main

import (
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHomeScreenApp(t *testing.T) {
	ts := newTestServer(t, t.TempDir())
	resp, body := uiDo(t, ts, "alice", "GET", "/~/", nil)
	expectUIStatus(t, "page", resp, body, http.StatusOK)
	for _, want := range []string{`<link rel="manifest" href="/~/manifest.webmanifest" crossorigin="use-credentials">`, `<link rel="apple-touch-icon"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q", want)
		}
	}

	resp, body = uiDo(t, ts, "alice", "GET", "/~/manifest.webmanifest", nil)
	expectUIStatus(t, "manifest", resp, body, http.StatusOK)
	var manifest struct{ Display, Scope, StartURL string }
	if err := json.Unmarshal([]byte(body), &manifest); err != nil || manifest.Display != "standalone" || manifest.Scope != "/~/" {
		t.Fatalf("manifest %+v, %v", manifest, err)
	}
	resp, body = uiDo(t, ts, "alice", "GET", "/~/icon.png", nil)
	expectUIStatus(t, "icon", resp, body, http.StatusOK)
	if img, err := png.Decode(strings.NewReader(body)); err != nil || img.Bounds().Dx() != 512 {
		t.Fatalf("icon is not a 512px PNG: %v", err)
	}
	for _, gone := range []string{"/~/sw.js", "/~/push/devices"} {
		resp, body = uiDo(t, ts, "alice", "GET", gone, nil)
		expectUIStatus(t, gone, resp, body, http.StatusNotFound)
	}
}

func TestEventAlarms(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	f := fakeSignalDaemon(t, s)
	ics := func(props string, alarm string) string {
		if alarm != "" {
			alarm = "BEGIN:VALARM\r\nACTION:DISPLAY\r\n" + alarm + "\r\nEND:VALARM\r\n"
		}
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:x\r\n" + props + "\r\n" + alarm + "END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	put := func(user, path, data string) {
		t.Helper()
		got := do(t, ts, user, "PUT", path, data)
		if got.status != http.StatusCreated && got.status != http.StatusNoContent {
			t.Fatalf("put %s: %d %s", path, got.status, got.body)
		}
	}
	expectStatus(t, "mkcalendar", do(t, ts, "alice", "MKCALENDAR", "/alice/work/", ""), http.StatusCreated)
	put("alice", "/alice/calendar/reminded.ics", ics("SUMMARY:Dentist\r\nDTSTART:20990304T100000\r\nDTEND:20990304T110000", "TRIGGER:-PT15M"))
	put("alice", "/alice/work/plain.ics", ics("SUMMARY:Standup\r\nDTSTART:20990304T103000", ""))
	put("alice", "/alice/calendar/allday.ics", ics("SUMMARY:Holiday\r\nDTSTART;VALUE=DATE:20990305", ""))
	put("alice", "/alice/calendar/absolute.ics", ics("SUMMARY:Call\r\nDTSTART:20990306T100000Z", "TRIGGER;VALUE=DATE-TIME:20990306T080000Z"))
	put("bob", "/bob/calendar/bobs.ics", ics("SUMMARY:Bob's\r\nDTSTART:20990304T100000", ""))

	at := func(day, hour, min int) time.Time { return time.Date(2099, 3, day, hour, min, 0, 0, time.Local) }
	check := func(now time.Time, want ...string) {
		t.Helper()
		s.notifyDue(context.Background(), now)
		for _, w := range want {
			if got := f.next(t).text; got != "⏰ "+w {
				t.Fatalf("at %s sent %q, want %q", now.Format(time.Stamp), got, "⏰ "+w)
			}
		}
		f.expectNothing(t)
	}
	check(at(4, 9, 40))
	// Without a notify group nothing is sent, and nothing counts as sent.
	s.msg.notifyGroup = ""
	check(at(4, 9, 45))
	s.msg.notifyGroup = "Kalender"
	// A send that fails is tried again on the next tick.
	socket := s.msg.signalSocket
	s.msg.signalSocket = filepath.Join(t.TempDir(), "down.sock")
	check(at(4, 9, 45))
	s.msg.signalSocket = socket
	check(at(4, 9, 45), "Dentist\nToday · 10:00–11:00")
	check(at(4, 9, 46)) // only once
	// One that may have been posted despite the error is not sent again.
	f.garbledResult.Store(true)
	check(at(4, 10, 30), "Standup\nToday · 10:30")
	f.garbledResult.Store(false)
	if status, _ := s.msg.signal.line(); !strings.Contains(status, "E-SIGNAL-SEND-RESULT") {
		t.Fatalf("Signal status after a garbled send: %q", status)
	}
	check(at(4, 10, 31))
	check(at(5, 9, 0), "Holiday\nToday · All day")
	check(time.Date(2099, 3, 6, 8, 0, 30, 0, time.UTC), "Call\nToday · 10:00 · UTC")

	// A moved event alarms again; one that was missed by more than the
	// catch-up window doesn't.
	put("alice", "/alice/calendar/reminded.ics", ics("SUMMARY:Dentist\r\nDTSTART:20990310T100000", "TRIGGER:-PT15M"))
	check(at(10, 9, 50), "Dentist\nToday · 10:00")
	put("alice", "/alice/calendar/late.ics", ics("SUMMARY:Late\r\nDTSTART:20990311T100000", ""))
	check(at(11, 10, 11))
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"-PT15M": -15 * time.Minute, "PT0S": 0, "P1D": 24 * time.Hour, "-P1DT2H30M": -(26*time.Hour + 30*time.Minute),
		"+PT1H": time.Hour, "-P1W": -7 * 24 * time.Hour,
	} {
		if got, ok := parseDuration(in); !ok || got != want {
			t.Errorf("%s: %v %v, want %v", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "P", "-PT", "PT15", "15M", "PTXM"} {
		if _, ok := parseDuration(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	ev := parseEvent([]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDTSTART:20990304T100000\r\nDTEND:20990304T110000\r\n" +
		"BEGIN:VALARM\r\nTRIGGER;RELATED=END:-PT5M\r\nEND:VALARM\r\nBEGIN:VALARM\r\nTRIGGER:nonsense\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	if got := ev.alarms(); len(got) != 1 || !got[0].Equal(time.Date(2099, 3, 4, 10, 55, 0, 0, time.Local)) {
		t.Fatalf("alarms %v", got)
	}
}
