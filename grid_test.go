package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// The tests run in the users' zone, whatever the machine's: the grid's DST
// cases need one with DST, and nothing else cares which.
func TestMain(m *testing.M) {
	vienna, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		panic(err)
	}
	time.Local = vienna
	os.Exit(m.Run())
}

func TestOccurrences(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name, props, from, to string
		want                  []string
	}{
		{"single event", "DTSTART:20300107T090000\r\nDTEND:20300107T100000", "2030-01-07 00:00", "2030-01-14 00:00",
			[]string{"2030-01-07 09:00"}},
		{"single event outside", "DTSTART:20300107T090000\r\nDTEND:20300107T100000", "2030-01-08 00:00", "2030-01-14 00:00", nil},
		{"work week with a day off", "DTSTART:20300107T090000\r\nDTEND:20300107T170000\r\nRRULE:FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR\r\nEXDATE:20300116T090000",
			"2030-01-14 00:00", "2030-01-21 00:00",
			[]string{"2030-01-14 09:00", "2030-01-15 09:00", "2030-01-17 09:00", "2030-01-18 09:00"}},
		{"count counts excluded days", "DTSTART:20300107T090000\r\nRRULE:FREQ=DAILY;COUNT=3\r\nEXDATE:20300108T090000",
			"2030-01-01 00:00", "2030-02-01 00:00", []string{"2030-01-07 09:00", "2030-01-09 09:00"}},
		{"until is inclusive", "DTSTART:20300107T090000\r\nRRULE:FREQ=WEEKLY;INTERVAL=2;UNTIL=20300121T090000",
			"2030-01-01 00:00", "2030-03-01 00:00", []string{"2030-01-07 09:00", "2030-01-21 09:00"}},
		{"until before a start", "DTSTART:20300107T090000\r\nRRULE:FREQ=WEEKLY;INTERVAL=2;UNTIL=20300121T085959",
			"2030-01-01 00:00", "2030-03-01 00:00", []string{"2030-01-07 09:00"}},
		{"every other week", "DTSTART:20300107T090000\r\nRRULE:FREQ=WEEKLY;INTERVAL=2",
			"2030-01-14 00:00", "2030-01-28 00:00", []string{"2030-01-21 09:00"}},
		{"monthly on the 31st skips short months", "DTSTART:20300131T090000\r\nRRULE:FREQ=MONTHLY",
			"2030-02-01 00:00", "2030-04-01 00:00", []string{"2030-03-31 09:00"}},
		{"yearly all-day birthday", "DTSTART;VALUE=DATE:20000315\r\nRRULE:FREQ=YEARLY",
			"2030-03-01 00:00", "2030-04-01 00:00", []string{"2030-03-15 00:00"}},
		{"multi-day event started before the range", "DTSTART;VALUE=DATE:20300105\r\nDTEND;VALUE=DATE:20300109",
			"2030-01-07 00:00", "2030-01-14 00:00", []string{"2030-01-05 00:00"}},
		{"fortnightly with the week starting on Sunday is left alone", "DTSTART:20300106T090000\r\nRRULE:FREQ=WEEKLY;INTERVAL=2;WKST=SU;BYDAY=SU,MO",
			"2030-01-01 00:00", "2030-02-01 00:00", []string{"2030-01-06 09:00"}},
		{"weekly with Sunday as week start", "DTSTART:20300106T090000\r\nRRULE:FREQ=WEEKLY;WKST=SU;BYDAY=SU",
			"2030-01-01 00:00", "2030-01-20 00:00", []string{"2030-01-06 09:00", "2030-01-13 09:00"}},
		{"a start off the rule's days still counts", "DTSTART:20300109T090000\r\nRRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=2",
			"2030-01-01 00:00", "2030-02-01 00:00", []string{"2030-01-09 09:00", "2030-01-14 09:00"}},
		{"Outlook birthday spells out month and day", "DTSTART;VALUE=DATE:20000315\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=15",
			"2030-03-01 00:00", "2030-04-01 00:00", []string{"2030-03-15 00:00"}},
		{"old daily series skips ahead", "DTSTART:19800101T090000\r\nDTEND:19800101T100000\r\nRRULE:FREQ=DAILY",
			"2030-01-14 00:00", "2030-01-16 00:00", []string{"2030-01-14 09:00", "2030-01-15 09:00"}},
		{"old overnight series still shows the night before", "DTSTART:19800101T220000\r\nDTEND:19800102T060000\r\nRRULE:FREQ=WEEKLY;INTERVAL=3",
			"2030-01-09 00:00", "2030-01-15 00:00", []string{"2030-01-08 22:00"}},
		{"all-day series over the DST change stays one day", "DTSTART;VALUE=DATE:20301027\r\nRRULE:FREQ=WEEKLY",
			"2030-11-04 00:00", "2030-11-11 00:00", []string{"2030-11-10 00:00"}},
		{"winter all-day series on the spring change day", "DTSTART;VALUE=DATE:20300101\r\nRRULE:FREQ=DAILY",
			"2030-04-01 00:00", "2030-04-02 00:00", []string{"2030-04-01 00:00"}},
		{"unsupported rule shows the first start", "DTSTART:20300107T090000\r\nRRULE:FREQ=MONTHLY;BYDAY=2TU",
			"2030-01-01 00:00", "2030-12-01 00:00", []string{"2030-01-07 09:00"}},
	}
	for _, c := range cases {
		ev := parseEvent([]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\n" + c.props + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
		var got []string
		for _, o := range occurrences(ev, at(c.from), at(c.to)) {
			got = append(got, o.In(time.Local).Format("2006-01-02 15:04"))
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLayOutPutsOverlapsSideBySide(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2030, 1, 7, h, 0, 0, 0, time.Local) }
	items := []gridItem{{start: at(9), end: at(11)}, {start: at(10), end: at(12)}, {start: at(11), end: at(12)}, {start: at(13), end: at(14)}}
	layOut(items)
	var got []string
	for _, it := range items {
		got = append(got, strings.TrimSpace(strings.Join([]string{fmtPct(it.Left), fmtPct(it.Width)}, "/")))
	}
	want := "0/50 50/50 0/50 0/100"
	if strings.Join(got, " ") != want {
		t.Errorf("lanes %v, want %s", got, want)
	}
}

func fmtPct(f float64) string {
	return strings.TrimSuffix(strings.TrimRight(strings.TrimRight(time.Duration(f*1e6).String(), "ms"), "µ"), ".")
}

func TestUIDayWeekAndMonthViews(t *testing.T) {
	ts := newTestServer(t, t.TempDir())
	putTimed(t, ts, "work", "Arbeit", time.Date(2030, 1, 7, 9, 0, 0, 0, time.Local), time.Date(2030, 1, 7, 17, 0, 0, 0, time.Local),
		"RRULE:FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR", "EXDATE:20300116T090000")

	resp, body := uiDo(t, ts, "alice", "GET", "/~/?view=week&date=2030-01-15", nil)
	expectUIStatus(t, "week page", resp, body, http.StatusOK)
	for _, want := range []string{`<div class="wrap fill">`, `<h1>Calendar</h1><nav class="views">`, `<h2>14 – 20 Jan 2030</h2>`, `class="on">Week</a>`,
		`href="/~/?date=2030-01-08&amp;view=week"`, `href="/~/?date=2030-01-22&amp;view=week"`,
		`hx-get="/~/events?ctag=`, `&amp;date=2030-01-15&amp;view=week"`, `hx-get="/~/event?date=2030-01-15&amp;view=week"`,
		`style="top:37.500%;height:33.333%;left:0.000%;width:100.000%" title="09:00–17:00 Arbeit · Praxis, Wien"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("week page lacks %q:\n%s", want, body)
		}
	}
	if n := strings.Count(body, "</span> Arbeit</div>"); n != 4 {
		t.Fatalf("week shows Arbeit %d times, want 4 (one day off):\n%s", n, body)
	}

	// Adding from the week view answers with the week, the new event in it.
	resp, body = uiDo(t, ts, "alice", "POST", "/~/events?view=week&date=2030-01-15", url.Values{
		"summary": {"Zahnarzt"}, "date": {"2030-01-16"}, "start": {"10:00"}, "end": {"10:30"}})
	expectUIStatus(t, "add in week", resp, body, http.StatusOK)
	if !strings.Contains(body, `<div class="week" style="--days:7">`) || !strings.Contains(body, "<span>10:00</span> Zahnarzt</div>") || strings.Contains(body, `class="views"`) {
		t.Fatalf("add from the week view doesn't show the week:\n%s", body)
	}
	// The dialog script holds on to the error box, so clearing it must keep the node.
	if !strings.Contains(body, `<div id="error" role="alert" hx-swap-oob="innerHTML"></div>`) {
		t.Fatalf("add doesn't empty the error box in place:\n%s", body)
	}

	// The poll keeps the view too.
	poll := pollRe.FindStringSubmatch(body)
	if poll == nil {
		t.Fatalf("no poll URL:\n%s", body)
	}
	putTimed(t, ts, "late", "Late", time.Date(2030, 1, 15, 22, 0, 0, 0, time.Local), time.Date(2030, 1, 16, 2, 0, 0, 0, time.Local))
	resp, body = uiDo(t, ts, "alice", "GET", strings.ReplaceAll(poll[1], "&amp;", "&"), nil)
	expectUIStatus(t, "poll week", resp, body, http.StatusOK)
	if !strings.Contains(body, `<div class="week" style="--days:7">`) {
		t.Fatalf("poll lost the week view:\n%s", body)
	}
	// Past midnight the event goes on in the next day's column, without a start time.
	if !strings.Contains(body, "<span>22:00</span> Late</div>") || !strings.Contains(body, `style="top:0.000%;height:8.333%;left:0.000%;width:100.000%" title="22:00 Late · Praxis, Wien" hx-get="/~/event?date=2030-01-15&amp;name=late.ics&amp;view=week"`) {
		t.Fatalf("an event past midnight isn't split over both days:\n%s", body)
	}

	// 18:00 in New York is midnight in Vienna: the next day's column.
	ny := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:ny\r\nSUMMARY:NY call\r\nDTSTART;TZID=America/New_York:20300114T180000\r\nDTEND;TZID=America/New_York:20300114T190000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	expectStatus(t, "put ny", do(t, ts, "alice", "PUT", "/alice/calendar/ny.ics", ny), http.StatusCreated)
	trip := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:trip\r\nSUMMARY:Skiurlaub\r\nDTSTART;VALUE=DATE:20300119\r\nDTEND;VALUE=DATE:20300121\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	expectStatus(t, "put trip", do(t, ts, "alice", "PUT", "/alice/calendar/trip.ics", trip), http.StatusCreated)
	resp, body = uiDo(t, ts, "alice", "GET", "/~/?view=week&date=2030-01-15", nil)
	expectUIStatus(t, "week page again", resp, body, http.StatusOK)
	cols := strings.Split(body, `<div class="col`)
	if len(cols) != 8 || !strings.Contains(cols[2], `style="top:0.000%;height:4.167%;left:0.000%;width:100.000%" title="00:00–01:00 NY call" hx-get=`) {
		t.Fatalf("NY call isn't at midnight on Tuesday:\n%s", body)
	}
	if n := strings.Count(body, `<div class="item" title="All day Skiurlaub" hx-get="/~/event?date=2030-01-15&amp;name=trip.ics&amp;view=week"`); n != 2 {
		t.Fatalf("Skiurlaub is in the all-day row %d times, want 2 (Sat, Sun):\n%s", n, body)
	}

	for i := range 4 {
		putTimed(t, ts, fmt.Sprint("busy", i), fmt.Sprint("Busy ", i), time.Date(2030, 1, 17, 18+i, 0, 0, 0, time.Local), time.Date(2030, 1, 17, 18+i, 30, 0, 0, time.Local))
	}
	resp, body = uiDo(t, ts, "alice", "GET", "/~/?view=month&date=2030-01-15", nil)
	expectUIStatus(t, "month page", resp, body, http.StatusOK)
	for _, want := range []string{`<h2>January 2030</h2>`, `class="on">Month</a>`, `<div class="cell outside" data-add="2029-12-31"><a class="num" href="/~/?date=2029-12-31&amp;view=day">31</a>`,
		`href="/~/?date=2029-12-01&amp;view=month"`, `href="/~/?date=2030-02-01&amp;view=month"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("month page lacks %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, `<span>19:00</span> Busy 1</div><a class="more" href="/~/?date=2030-01-17&amp;view=day">+2 more</a>`) {
		t.Fatalf("a full day doesn't end in +2 more:\n%s", body)
	}
	// 7 Jan to 1 Feb is 20 workdays, one of them off.
	if n := strings.Count(body, "</span> Arbeit</div>"); n != 19 {
		t.Fatalf("month shows Arbeit %d times, want 19:\n%s", n, body)
	}

	resp, body = uiDo(t, ts, "alice", "GET", "/~/?view=day&date=2030-01-15", nil)
	expectUIStatus(t, "day page", resp, body, http.StatusOK)
	for _, want := range []string{`<h2>Tuesday, 15 January 2030</h2>`, `class="on">Day</a>`, `<div class="week" style="--days:1">`,
		`href="/~/?date=2030-01-14&amp;view=day"`, `href="/~/?date=2030-01-16&amp;view=day"`, `hx-get="/~/event?date=2030-01-15&amp;view=day"`,
		`<div class="allday" data-add="2030-01-15">`, `<div class="col" data-add="2030-01-15">`} {
		if !strings.Contains(body, want) {
			t.Fatalf("day page lacks %q:\n%s", want, body)
		}
	}
	if n := strings.Count(body, `<div class="col`); n != 1 || strings.Count(body, "</span> Arbeit</div>") != 1 || !strings.Contains(body, "<span>22:00</span> Late</div>") {
		t.Fatalf("day page doesn't show that one day:\n%s", body)
	}

	// Without a view in the URL, phones get the day and everything else the week.
	_, body = uiDo(t, ts, "alice", "GET", "/~/", nil, "User-Agent", "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0")
	if !strings.Contains(body, `class="on">Week</a>`) || !strings.Contains(body, `hx-get="/~/event?date=`) {
		t.Fatalf("a desktop doesn't get the week:\n%s", body)
	}
	_, body = uiDo(t, ts, "alice", "GET", "/~/", nil, "User-Agent", "Mozilla/5.0 (Linux; Android 16; Pixel 9) Mobile Safari/537.36")
	if !strings.Contains(body, `class="on">Day</a>`) || !strings.Contains(body, `hx-get="/~/event?date=`+time.Now().Format("2006-01-02")+`&amp;view=day"`) {
		t.Fatalf("a phone doesn't get the day:\n%s", body)
	}

	// A page from before the views polls without one and gets what it shows: the list.
	_, body = uiDo(t, ts, "alice", "GET", "/~/events", nil, "User-Agent", "Mozilla/5.0 (Linux; Android 16; Pixel 9) Mobile Safari/537.36")
	if !strings.Contains(body, `<div class="days">`) {
		t.Fatalf("a poll without a view isn't the list:\n%s", body)
	}

	resp, body = uiDo(t, ts, "alice", "GET", "/~/?view=list", nil)
	expectUIStatus(t, "list page", resp, body, http.StatusOK)
	if !strings.Contains(body, `<dialog id="event">`) || strings.Contains(body, "/~/push/") {
		t.Fatalf("there is no event dialog, or the notifications card is back:\n%s", body)
	}
	if strings.Contains(body, "wrap fill") || !strings.Contains(body, `class="on">List</a>`) || !strings.Contains(body, `<div class="days">`) ||
		!strings.Contains(body, `hx-get="/~/event?view=list"`) || !strings.Contains(body, `href="/~/?view=list&past=1"`) {
		t.Fatalf("list page is not the list:\n%s", body)
	}
}

// BenchmarkMonthGridSeries lays out a month with 100 series that started
// years ago: what a calendar imported with old standups costs on each render.
func BenchmarkMonthGridSeries(b *testing.B) {
	var objs []resource
	for i := range 100 {
		rule := "FREQ=DAILY"
		if i%2 == 1 {
			rule = "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR"
		}
		data := fmt.Sprintf("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:%d\r\nSUMMARY:Standup\r\nDTSTART:20150105T%02d0000\r\nDTEND:20150105T%02d3000\r\nRRULE:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", i, i%24, i%24, rule)
		objs = append(objs, resource{obj: object{data: []byte(data)}})
	}
	v := uiView{Mode: "month", Date: time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)}
	for b.Loop() {
		buildGrid(v, objs, v.Date)
	}
}
