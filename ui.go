package main

// The web UI: server-rendered pages at the root, next to CalDAV's /<user>/
// paths (its first path segments, uiRoots, can't be user names), made
// interactive with htmx.
// The event list polls with the calendar's ctag and gets 204 (no swap) while
// nothing changed, so edits made from phones show up without websockets.

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"html"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed htmx-4.0.1.min.js
var htmxJS []byte

const htmxPath = "/htmx-4.0.1.min.js"

// The first path segments of the UI's URLs; GET / is the UI's page too.
var uiRoots = map[string]bool{"events": true, "event": true, "months": true, "suggestions": true, "api": true,
	"manifest.webmanifest": true, "icon.png": true, strings.TrimPrefix(htmxPath, "/"): true}

// Basic-auth credentials are sent along with cross-site requests too, so UI
// writes must come from our own pages.
var crossOrigin = http.NewCrossOriginProtection()

func (s *server) ui(w http.ResponseWriter, r *http.Request, user string) {
	// Framing would let another site trick clicks into our same-origin forms.
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	if r.URL.Path == htmxPath {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		_, _ = w.Write(htmxJS)
		return
	}
	if err := crossOrigin.Check(r); err != nil {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiError(w, http.StatusForbidden, "E-UI-CROSS-ORIGIN", err)
		} else {
			uiError(w, http.StatusForbidden, "E-UI-CROSS-ORIGIN", err)
		}
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	// From the URL only: the add form has a "date" field of its own. Only the
	// page picks its view by device; the section's requests always name it, but
	// a page loaded before views existed polls without and expects the list.
	fallback := "list"
	if r.URL.Path == "/" {
		fallback = defaultMode(r)
	}
	view := viewOf(r.URL.Query(), fallback)

	switch r.Method + " " + r.URL.Path {
	case "GET /":
		log.Printf("ui %s: page %s %s", user, view.Mode, view.Date.Format("2006-01-02"))
		s.uiPage(w, r, user, view)
	case "GET /events":
		s.uiPoll(w, r, user, view)
	case "GET /months":
		log.Printf("ui %s: months from %s", user, r.URL.Query().Get("from"))
		s.uiMonths(w, r, view)
	case "GET /event":
		log.Printf("ui %s: open event %q at %q", user, r.URL.Query().Get("name"), r.URL.Query().Get("at"))
		s.uiEventForm(w, r, user, view)
	case "POST /events":
		log.Printf("ui %s: add event", user)
		s.uiAddEvent(w, r, user, view)
	case "PUT /events":
		log.Printf("ui %s: edit event %s", user, r.URL.Query().Get("name"))
		s.uiEditEvent(w, r, user, view)
	case "DELETE /events":
		log.Printf("ui %s: delete event %s", user, r.FormValue("name"))
		s.uiDeleteEvent(w, r, user, view)
	case "GET /suggestions":
		s.uiSuggestionsPoll(w, r, user)
	case "POST /suggestions/approve":
		log.Printf("ui %s: approve suggestion %s", user, r.FormValue("uid"))
		s.uiApprove(w, r, user)
	case "POST /suggestions/reject":
		log.Printf("ui %s: reject suggestion %s", user, r.FormValue("uid"))
		s.uiReject(w, r, user)
	case "GET /manifest.webmanifest":
		serveStatic(w, "application/manifest+json", "no-cache", []byte(manifestJSON))
	case "GET /icon.png":
		serveStatic(w, "image/png", "public, max-age=86400", iconPNG)
	case "POST /api/signal":
		s.apiSignal(w, r, user)
	case "POST /api/mail/catch-up":
		s.apiMailCatchUp(w, r, user)
	default:
		http.NotFound(w, r)
	}
}

// The UI shows only the default calendar; other calendars made by CalDAV
// clients are left alone.
const uiCal = "calendar"

// uiError logs the error under its code and shows both in the page's error
// box, whatever element made the request.
func uiError(w http.ResponseWriter, status int, code string, err error) {
	log.Printf("%s ui error: %v", code, err)
	w.Header().Set("HX-Retarget", "#error")
	w.Header().Set("HX-Reswap", "innerHTML")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<p><strong>%s</strong> %s</p>", code, html.EscapeString(err.Error()))
}

const clearError = `<div id="error" role="alert" hx-swap-oob="innerHTML"></div>`

// ── page ─────────────────────────────────────────────────────────────────────

type pageView struct {
	User        string
	Grid        bool
	Side        sideView
	Events      eventsView
	Suggestions suggestionsView
}

func (s *server) uiPage(w http.ResponseWriter, r *http.Request, user string, view uiView) {
	events, err := s.loadEvents(r.Context(), user, view)
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-UI-DB-PAGE-EVENTS", err)
		return
	}
	suggestions, err := s.loadSuggestionsView(r.Context(), user, time.Now())
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-MSG-UI-PAGE", err)
		return
	}
	render(w, "page", pageView{User: user, Grid: view.Mode != "list", Side: newSideView(view, time.Now()), Events: events, Suggestions: suggestions})
}

func render(w http.ResponseWriter, name string, data any, extra ...string) {
	var b bytes.Buffer
	if err := uiTemplates.ExecuteTemplate(&b, name, data); err != nil {
		uiError(w, http.StatusInternalServerError, "E-UI-TEMPLATE", err)
		return
	}
	for _, e := range extra {
		b.WriteString(e)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b.Bytes())
}

// uiPoll re-renders the event list only when the calendar's ctag moved.
func (s *server) uiPoll(w http.ResponseWriter, r *http.Request, user string, view uiView) {
	res := resource{kind: kCal, user: user, segs: []string{user, uiCal}}
	found, err := s.load(r.Context(), &res, false)
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-UI-DB-POLL", err)
		return
	}
	// A missing calendar has ctag 0 and renders as an empty list, like loadEvents.
	if r.FormValue("ctag") == strconv.FormatInt(res.ctag, 10) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	log.Printf("ui %s: calendar changed (found=%v), refreshing", user, found)
	// No clearError here: a phone syncing must not wipe an error the user is reading.
	s.renderEvents(w, r.Context(), user, view, "E-UI-DB-POLL-EVENTS")
}

func (s *server) renderEvents(w http.ResponseWriter, ctx context.Context, user string, view uiView, code string, extra ...string) {
	events, err := s.loadEvents(ctx, user, view)
	if err != nil {
		uiError(w, http.StatusInternalServerError, code, err)
		return
	}
	render(w, "events", events, extra...)
}

// ── events ───────────────────────────────────────────────────────────────────

// Rows are listed by group, then start: dated events, series that already
// started (we don't expand recurrences, so their first date says nothing
// about the next one), then events without a date.
const (
	groupDated = iota
	groupRepeating
	groupUndated
)

type eventRow struct {
	group                          int
	start                          time.Time
	day                            string // start's date in the event's own zone, which is what the list shows
	Time, Detail, Summary, EditURL string
	Past                           bool
}

type eventDay struct {
	Label, Date string
	Today       bool
	Rows        []eventRow
}

type eventsView struct {
	URL, PollURL, NewURL string
	Days                 []eventDay
	Hidden               int
	Past                 bool
	OOB                  bool // sent alongside another swap

	Mode, Title                        string
	DayURL, WeekURL, MonthURL, ListURL string
	TodayURL, PrevURL, NextURL         string
	Grid                               gridView
}

// loadEvents reads the UI calendar's ctag and objects and groups them into
// days, or lays them out in a day, week or month grid. Past events are counted but
// left out of the list unless asked for. A missing calendar (deleted over
// CalDAV a moment ago) is just an empty list.
func (s *server) loadEvents(ctx context.Context, user string, view uiView) (eventsView, error) {
	now := time.Now()
	v := eventsView{URL: view.link("/events", url.Values{}), NewURL: view.link("/event", url.Values{}), Past: view.Past, Mode: view.Mode,
		DayURL: pageURL("day", view.Date), WeekURL: pageURL("week", view.Date), MonthURL: pageURL("month", view.Date),
		ListURL: pageURL("list", now), TodayURL: pageURL(view.Mode, now)}
	if view.Mode != "list" {
		title, prev, next := gridTitle(view)
		v.Title, v.PrevURL, v.NextURL = title, pageURL(view.Mode, prev), pageURL(view.Mode, next)
	}
	res := resource{kind: kCal, user: user, segs: []string{user, uiCal}}
	// ctag first: if an edit lands between the two reads, the list is newer
	// than the ctag and the next poll simply renders it again.
	found, err := s.load(ctx, &res, false)
	if err != nil {
		return v, err
	}
	v.PollURL = view.link("/events", url.Values{"ctag": {strconv.FormatInt(res.ctag, 10)}})
	var objs []resource
	if found {
		if objs, err = s.children(ctx, res, true); err != nil {
			return v, err
		}
	}
	if view.Mode != "list" {
		v.Grid = buildGrid(view, objs, now)
		return v, nil
	}
	var rows []eventRow
	for _, o := range objs {
		ev := parseEvent(o.obj.data)
		// Recurrences aren't expanded, so a series is never treated as over.
		isPast := !ev.start.IsZero() && !ev.repeats && ev.ends().Before(now)
		if isPast && !view.Past {
			v.Hidden++
			continue
		}
		summary := ev.summary
		if summary == "" {
			summary = "(no title)"
		}
		clock, detail := ev.times()
		group := groupDated
		switch {
		case ev.start.IsZero():
			group = groupUndated
		case ev.repeats && ev.start.Before(now):
			group = groupRepeating
			detail = "since " + ev.start.Format("2 Jan 2006")
			if ev.zone != "" {
				detail += " · " + ev.zone
			}
		case ev.repeats:
			detail = strings.TrimPrefix(detail+" · repeats", " · ")
		}
		rows = append(rows, eventRow{group: group, start: ev.start, day: ev.start.Format("2006-01-02"),
			Time: clock, Detail: detail, Summary: summary, Past: isPast,
			EditURL: view.link("/event", url.Values{"name": {o.segs[2]}})})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.group != b.group {
			return a.group < b.group
		}
		if a.group == groupDated && a.day != b.day {
			return a.day < b.day
		}
		return a.start.Before(b.start)
	})

	prev := eventRow{group: -1}
	for _, row := range rows {
		if row.group != prev.group || (row.group == groupDated && row.day != prev.day) {
			day := eventDay{Label: "Repeating"}
			if row.group != groupRepeating {
				day.Label, day.Date, day.Today = dayLabel(row.start, now)
			}
			v.Days = append(v.Days, day)
		}
		v.Days[len(v.Days)-1].Rows = append(v.Days[len(v.Days)-1].Rows, row)
		prev = row
	}
	return v, nil
}

// dayLabel names the date an event starts on (in the event's own zone, as
// shown), relative to today in the server's zone where that reads better.
func dayLabel(start, now time.Time) (label, date string, today bool) {
	if start.IsZero() {
		return "No date", "", false
	}
	date = start.Format("Mon 2 Jan")
	if start.Year() != now.Year() {
		date += start.Format(" 2006")
	}
	day := func(t time.Time) string { return t.Format("2006-01-02") }
	switch day(start) {
	case day(now):
		return "Today", date, true
	case day(now.AddDate(0, 0, 1)):
		return "Tomorrow", date, false
	case day(now.AddDate(0, 0, -1)):
		return "Yesterday", date, false
	}
	return start.Format("Monday"), date, false
}

// formTimes reads the date, start and end fields of an event form as
// DTSTART/DTEND lines. Times are floating local time (no zone): the event
// happens at this wall-clock time wherever the user is, which is what the
// form asked for.
func formTimes(r *http.Request) (dtstart, dtend string, status int, code string, err error) {
	dtstart, dtend, code, err = entryTimes(r.FormValue("date"), r.FormValue("start"), r.FormValue("end"))
	if err != nil {
		return "", "", http.StatusUnprocessableEntity, code, err
	}
	return dtstart, dtend, 0, "", nil
}

// entryTimes is formTimes for values that don't come from a form.
func entryTimes(date, startText, endText string) (dtstart, dtend, code string, err error) {
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return "", "", "E-UI-EVENT-DATE", errors.New("the date is missing or invalid")
	}
	if startText == "" {
		if endText != "" {
			return "", "", "E-UI-EVENT-END", errors.New("an end time needs a start time")
		}
		return "DTSTART;VALUE=DATE:" + day.Format("20060102"), "DTEND;VALUE=DATE:" + day.AddDate(0, 0, 1).Format("20060102"), "", nil
	}
	start, err := time.Parse("2006-01-02 15:04", date+" "+startText)
	if err != nil {
		return "", "", "E-UI-EVENT-TIME", errors.New("the start time is invalid")
	}
	end := start.Add(time.Hour)
	if endText != "" {
		end, err = time.Parse("2006-01-02 15:04", date+" "+endText)
		if err != nil || !end.After(start) {
			return "", "", "E-UI-EVENT-END", errors.New("the end time must be after the start time")
		}
	}
	return "DTSTART:" + start.Format("20060102T150405"), "DTEND:" + end.Format("20060102T150405"), "", nil
}

// insertEvent holds the write lock only for the write, not for re-rendering.
func (s *server) insertEvent(ctx context.Context, user, name string, data []byte) (int, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return http.StatusInternalServerError, "E-UI-DB-ADD-BEGIN", err
	}
	defer tx.Rollback()
	// Only missing if deleted over CalDAV since this request started.
	var ctag int64
	err = tx.QueryRowContext(ctx, `SELECT ctag FROM calendars WHERE user = ? AND name = ?`, user, uiCal).Scan(&ctag)
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound, "E-UI-CAL-MISSING", errors.New("the calendar was just deleted, reload the page")
	} else if err != nil {
		return http.StatusInternalServerError, "E-UI-DB-ADD-CAL", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO objects (user, cal, name, etag, modified, data) VALUES (?, ?, ?, ?, ?, ?)`,
		user, uiCal, name, etagOf(data), time.Now().Unix(), data); err != nil {
		return http.StatusInternalServerError, "E-UI-DB-ADD-WRITE", err
	}
	if err := bumpCtag(ctx, tx, user, uiCal); err != nil {
		return http.StatusInternalServerError, "E-UI-DB-ADD-CTAG", err
	}
	if err := tx.Commit(); err != nil {
		return http.StatusInternalServerError, "E-UI-DB-ADD-COMMIT", err
	}
	return 0, "", nil
}

func (s *server) uiDeleteEvent(w http.ResponseWriter, r *http.Request, user string, view uiView) {
	name := r.FormValue("name")
	if !validName.MatchString(name) || !strings.HasSuffix(name, ".ics") {
		uiError(w, http.StatusBadRequest, "E-UI-BAD-EVENT", fmt.Errorf("invalid event name %q", name))
		return
	}
	if code, err := s.deleteEvent(r.Context(), user, name); err != nil {
		uiError(w, http.StatusInternalServerError, code, err)
		return
	}
	s.renderEvents(w, r.Context(), user, view, "E-UI-DB-DEL-EVENTS", clearError)
}

func (s *server) deleteEvent(ctx context.Context, user, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "E-UI-DB-DEL-BEGIN", err
	}
	defer tx.Rollback()
	deleted, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE user = ? AND cal = ? AND name = ?`, user, uiCal, name)
	if err != nil {
		return "E-UI-DB-DEL-WRITE", err
	}
	// Already gone (deleted elsewhere) is fine: the re-rendered list shows that.
	if n, _ := deleted.RowsAffected(); n > 0 {
		if err := bumpCtag(ctx, tx, user, uiCal); err != nil {
			return "E-UI-DB-DEL-CTAG", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "E-UI-DB-DEL-COMMIT", err
	}
	return "", nil
}

// ── iCalendar ────────────────────────────────────────────────────────────────

type eventInfo struct {
	summary    string
	location   string
	start, end time.Time
	allDay     bool
	zone       string // "" for floating times, "UTC", or the TZID
	repeats    bool
	rrule      string
	exdates    []time.Time
	todo       bool // a VTODO, not a VEVENT
	flexible   bool // a task the server placed (X-COACH-FLEXIBLE)
	free       bool // marked free (TRANSP:TRANSPARENT) or cancelled
	cancelled  bool
	triggers   []trigger // of the event's VALARMs
	// A repeating event's changed occurrences: further VEVENTs with a
	// RECURRENCE-ID, which says which occurrence each one replaces.
	overrides    []eventInfo
	recurrenceID time.Time
}

type trigger struct{ value, params string }

// parseEvent reads the summary and times of the first VEVENT or VTODO, and of
// the VEVENTs after it that change one of its occurrences. It is only meant
// for display; anything it does not understand is left empty.
func parseEvent(data []byte) eventInfo {
	unfolded := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(string(data))
	var ev, override eventInfo
	var due eventInfo
	var duration, overrideDuration string
	var components []string
	seen := false // the first VEVENT or VTODO is over; later ones are overrides
	for _, line := range strings.Split(unfolded, "\n") {
		name, params, value, ok := splitProperty(strings.TrimRight(line, "\r"))
		if !ok {
			continue
		}
		if name == "BEGIN" {
			components = append(components, strings.ToUpper(value))
			ev.todo = ev.todo || !seen && strings.EqualFold(value, "VTODO")
			continue
		}
		if name == "END" {
			if len(components) > 0 {
				current := components[len(components)-1]
				components = components[:len(components)-1]
				if (current == "VEVENT" || current == "VTODO") && seen && !override.recurrenceID.IsZero() && !override.start.IsZero() {
					addDuration(&override, overrideDuration)
					ev.overrides = append(ev.overrides, override)
				}
				if current == "VEVENT" || current == "VTODO" {
					seen = true
					override, overrideDuration = eventInfo{}, ""
				}
			}
			continue
		}
		if name == "TRIGGER" && !seen && len(components) >= 2 && components[len(components)-1] == "VALARM" {
			ev.triggers = append(ev.triggers, trigger{value, params})
			continue
		}
		if len(components) == 0 || (components[len(components)-1] != "VEVENT" && components[len(components)-1] != "VTODO") {
			continue
		}
		if seen {
			switch name {
			case "RECURRENCE-ID":
				override.recurrenceID, _, _ = parseTime(value, params)
			case "SUMMARY":
				override.summary = unescapeText(value)
			case "LOCATION":
				override.location = unescapeText(value)
			case "DTSTART":
				override.start, override.allDay, override.zone = parseTime(value, params)
			case "DTEND":
				override.end, _, _ = parseTime(value, params)
			case "DURATION":
				overrideDuration = value
			case "STATUS":
				override.cancelled = strings.EqualFold(value, "CANCELLED")
			}
			continue
		}
		switch name {
		case "SUMMARY":
			ev.summary = unescapeText(value)
		case "LOCATION":
			ev.location = unescapeText(value)
		case "DTSTART":
			ev.start, ev.allDay, ev.zone = parseTime(value, params)
		case "DTEND":
			ev.end, _, _ = parseTime(value, params)
		case "DURATION":
			duration = value
		case "DUE":
			due.start, due.allDay, due.zone = parseTime(value, params)
		case "RRULE":
			ev.repeats, ev.rrule = true, value
		case "RDATE":
			ev.repeats = true
		case "EXDATE":
			for _, v := range strings.Split(value, ",") {
				t, _, _ := parseTime(v, params)
				ev.exdates = append(ev.exdates, t)
			}
		case "X-COACH-FLEXIBLE":
			ev.flexible = strings.EqualFold(value, "TRUE")
		case "TRANSP":
			ev.free = ev.free || strings.EqualFold(value, "TRANSPARENT")
		case "STATUS":
			ev.cancelled = strings.EqualFold(value, "CANCELLED")
			ev.free = ev.free || ev.cancelled
		}
	}
	addDuration(&ev, duration)
	if ev.start.IsZero() && !due.start.IsZero() {
		ev.start, ev.allDay, ev.zone = due.start, due.allDay, due.zone
	} else if ev.end.IsZero() && !due.start.IsZero() {
		ev.end = due.start
	}
	if !ev.repeats {
		// Left behind when the series stopped repeating; they change nothing now.
		ev.overrides = nil
	}
	for i := range ev.overrides {
		o := &ev.overrides[i]
		if o.summary == "" {
			o.summary = ev.summary
		}
		if o.location == "" {
			o.location = ev.location
		}
	}
	return ev
}

// addDuration sets a missing end from DURATION.
func addDuration(ev *eventInfo, duration string) {
	d, ok := parseDuration(duration)
	if !ok || d <= 0 || !ev.end.IsZero() || ev.start.IsZero() {
		return
	}
	// Days of a duration are calendar days, whatever DST does.
	days, rest := int(d/(24*time.Hour)), d%(24*time.Hour)
	if ev.allDay {
		ev.end = ev.start.AddDate(0, 0, max(days, 1))
	} else {
		ev.end = ev.start.AddDate(0, 0, days).Add(rest)
	}
}

// splitProperty splits "NAME;PARAM=x:value", ignoring colons inside quoted
// parameter values.
func splitProperty(line string) (name, params, value string, ok bool) {
	quoted := false
	for i, c := range line {
		switch {
		case c == '"':
			quoted = !quoted
		case c == ':' && !quoted:
			name, params, _ = strings.Cut(line[:i], ";")
			return strings.ToUpper(name), params, line[i+1:], true
		}
	}
	return "", "", "", false
}

func parseTime(value, params string) (t time.Time, allDay bool, zone string) {
	if len(value) == 8 {
		t, _ = time.ParseInLocation("20060102", value, time.Local)
		return t, true, ""
	}
	if strings.HasSuffix(value, "Z") {
		t, _ = time.Parse("20060102T150405Z", value)
		return t, false, "UTC"
	}
	loc := time.Local
	for _, p := range strings.Split(params, ";") {
		if k, v, _ := strings.Cut(p, "="); strings.EqualFold(k, "TZID") {
			zone = strings.Trim(v, `"`)
			if l := loadLocation(zone); l != nil {
				loc = l
			}
		}
	}
	t, _ = time.ParseInLocation("20060102T150405", value, loc)
	return t, false, zone
}

// time.LoadLocation reads the zoneinfo file on every call, and a calendar has
// thousands of events in the same few zones. Unknown zones are cached as nil.
var locations sync.Map

func loadLocation(name string) *time.Location {
	if l, ok := locations.Load(name); ok {
		return l.(*time.Location)
	}
	l, _ := time.LoadLocation(name)
	locations.Store(name, l)
	return l
}

func (ev eventInfo) ends() time.Time {
	if !ev.end.IsZero() {
		return ev.end
	}
	if ev.allDay {
		return ev.start.AddDate(0, 0, 1)
	}
	return ev.start
}

// times formats the event's time of day, and a detail line for what doesn't
// fit there: the end of a multi-day event and the zone. Times are shown as
// written in the event, since the server does not know the viewer's zone.
func (ev eventInfo) times() (clock, detail string) {
	if ev.start.IsZero() {
		return "", ""
	}
	until := func(t time.Time, layout string) string {
		if t.Year() != ev.start.Year() {
			layout = strings.Replace(layout, "Jan", "Jan 2006", 1)
		}
		return "until " + t.Format(layout)
	}
	if ev.allDay {
		if last := ev.ends().AddDate(0, 0, -1); last.After(ev.start) {
			return "All day", until(last, "Mon 2 Jan")
		}
		return "All day", ""
	}
	clock = ev.start.Format("15:04")
	if !ev.end.IsZero() {
		end := ev.end.In(ev.start.Location())
		if end.Format("20060102") == ev.start.Format("20060102") {
			clock += "–" + end.Format("15:04")
		} else {
			detail = until(end, "Mon 2 Jan, 15:04")
		}
	}
	if ev.zone != "" {
		detail = strings.TrimPrefix(detail+" · "+ev.zone, " · ")
	}
	return clock, detail
}

var (
	textEscaper   = strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`)
	textUnescaper = strings.NewReplacer(`\\`, `\`, `\;`, ";", `\,`, ",", `\n`, " ", `\N`, " ")
)

func escapeText(s string) string   { return textEscaper.Replace(s) }
func unescapeText(s string) string { return textUnescaper.Replace(s) }

// foldLine ends a content line with CRLF, wrapped at 75 octets as RFC 5545
// requires without splitting a UTF-8 character.
func foldLine(line string) string {
	var b strings.Builder
	width := 0
	for _, c := range line {
		n := len(string(c))
		if width+n > 75 {
			b.WriteString("\r\n ")
			width = 1
		}
		b.WriteRune(c)
		width += n
	}
	b.WriteString("\r\n")
	return b.String()
}

// ── templates ────────────────────────────────────────────────────────────────

var uiTemplates = template.Must(template.New("").Parse(`
{{define "page"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Calendar</title>
<link rel="manifest" href="/manifest.webmanifest" crossorigin="use-credentials">
<link rel="apple-touch-icon" href="/icon.png">
<meta name="apple-mobile-web-app-capable" content="yes">
<meta name="mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-title" content="Calendar">
<meta name="theme-color" content="#2f6fdf">
<script src="` + htmxPath + `"></script>
<style>
:root {
  --bg: #f6f6f4; --card: #fff; --text: #1d1d1f; --muted: #6e6e73; --line: #e3e3e0;
  --accent: #2f6fdf; --accent-text: #fff; --accent-soft: #e8effc; --danger: #c62f2f; --danger-soft: #fbeaea;
  color-scheme: light; font: 15px/1.45 system-ui, -apple-system, "Segoe UI", sans-serif;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #161618; --card: #1f1f22; --text: #ececee; --muted: #9a9aa0; --line: #2f2f33;
    --accent: #6c9cff; --accent-text: #0b1530; --accent-soft: #1e2a44; --danger: #ff7b7b; --danger-soft: #3a1f1f;
    color-scheme: dark;
  }
}
* { box-sizing: border-box; }
body { margin: 0; background: var(--bg); color: var(--text); display: flex; align-items: flex-start; }
.wrap { padding: 1.5rem 1rem 4rem; flex: 1; min-width: 0; }
#side { display: none; flex: none; width: 17rem; height: 100vh; height: 100dvh; position: sticky; top: 0; overflow-y: auto; overflow-anchor: none; scroll-snap-type: y mandatory; scroll-padding-top: 1rem; scrollbar-width: none; background: var(--card); border-right: 1px solid var(--line); padding: 1rem .75rem; }
body.side-open #side { display: block; }
#side::-webkit-scrollbar { display: none; }
button.side-toggle { font: inherit; font-size: 1.1rem; line-height: 1; background: none; border: 1px solid var(--line); border-radius: 8px; color: var(--text); padding: .35rem .55rem; cursor: pointer; }
button.side-toggle:hover { background: var(--bg); }
.mini { margin-bottom: 2rem; scroll-snap-align: start; }
.mini h3 { font-size: .85rem; margin: 0 0 .4rem; padding-left: .2rem; }
.mini-grid { display: grid; grid-template-columns: 1.5rem repeat(7, 1fr); gap: .25rem 0; align-items: center; justify-items: center; font-size: .75rem; font-variant-numeric: tabular-nums; }
.mini-grid span { color: var(--muted); }
.mini-grid .wk { opacity: .7; font-size: .7rem; }
.mini-grid a { display: grid; place-items: center; width: 1.65rem; height: 1.65rem; border-radius: 50%; color: var(--text); text-decoration: none; }
.mini-grid a:hover { background: var(--bg); }
.mini-grid a.shown { background: var(--accent-soft); }
.mini-grid a.today { background: var(--accent); color: var(--accent-text); font-weight: 600; }
header { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 1rem; margin-bottom: 1.25rem; }
.head-main { display: flex; align-items: center; gap: 1.5rem; flex-wrap: wrap; }
.head-actions { display: flex; align-items: center; gap: 1rem; }
h1 { font-size: 1.6rem; margin: 0; letter-spacing: -.01em; }
.user { color: var(--muted); font-size: .9rem; }
.card { background: var(--card); border: 1px solid var(--line); border-radius: 12px; padding: 1rem; }
dialog#event { border: 1px solid var(--line); border-radius: 12px; padding: 0; width: min(34rem, calc(100vw - 2rem)); max-height: calc(100dvh - 2rem); background: var(--card); color: var(--text); }
dialog#event .dialog-body { padding: 1rem; }
dialog#event::backdrop { background: rgb(0 0 0 / .35); }
form.edit { display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: .75rem; margin-bottom: .9rem; }
form.edit .wide { grid-column: 1 / -1; }
form.edit:has([name=allday]:checked) .at-time { display: none; }
form.edit:has([name=allday]:checked) .on-date { grid-column: 1 / -1; }
form.edit:has([name=freq] option[value=""]:checked) .repeat, form.edit:has([name=freq] option[value=KEEP]:checked) .repeat { display: none; }
form.edit:not(:has([name=freq] option[value=WEEKLY]:checked)) .weekdays { display: none; }
form.edit .unit { display: none; }
form.edit:has(option[value=DAILY]:checked) .unit.DAILY, form.edit:has(option[value=WEEKLY]:checked) .unit.WEEKLY,
form.edit:has(option[value=MONTHLY]:checked) .unit.MONTHLY, form.edit:has(option[value=YEARLY]:checked) .unit.YEARLY { display: inline; }
.every { display: flex; align-items: center; gap: .5rem; font-size: .9rem; color: var(--text); font-weight: 400; }
.every input { width: 5rem; }
label.check, fieldset label { display: flex; align-items: center; gap: .4rem; font-size: .9rem; font-weight: 400; color: var(--text); }
fieldset { border: 0; margin: 0; padding: 0; display: flex; flex-wrap: wrap; gap: .4rem 1rem; align-items: center; }
legend { float: left; font-size: .8rem; font-weight: 600; color: var(--muted); margin-right: .25rem; }
fieldset input[type=date] { width: auto; padding: .3rem .5rem; }
fieldset input[type=number] { width: 5rem; padding: .3rem .5rem; }
.weekdays label { border: 1px solid var(--line); border-radius: 999px; padding: .2rem .6rem; cursor: pointer; }
.weekdays label:has(:checked) { background: var(--accent-soft); border-color: var(--accent); color: var(--accent); }
.weekdays input { position: absolute; opacity: 0; pointer-events: none; }
input[type=checkbox], input[type=radio] { width: auto; }
.event-form .actions { display: flex; justify-content: space-between; align-items: center; gap: 1rem; }
.event-form .actions .hint { flex: 1; }
button.danger { font: inherit; background: none; color: var(--danger); border: 1px solid var(--line); border-radius: 8px; padding: .5rem .9rem; cursor: pointer; }
button.danger:hover { background: var(--danger-soft); }
.dialog-head { display: flex; justify-content: space-between; align-items: center; margin-bottom: .75rem; }
.dialog-head h2 { font-size: 1.05rem; margin: 0; }
.dialog-head .close { font: inherit; line-height: 1; background: none; border: 0; border-radius: 6px; color: var(--muted); padding: .3rem .45rem; cursor: pointer; }
.dialog-head .close:hover { background: var(--bg); color: var(--text); }
label { display: grid; grid-template-columns: minmax(0, 1fr); gap: .25rem; font-size: .8rem; font-weight: 600; color: var(--muted); }
input, select { font: inherit; font-size: .95rem; font-weight: 400; color: inherit; background: var(--bg); border: 1px solid var(--line); border-radius: 8px; padding: .5rem .6rem; width: 100%; min-width: 0; }
input:focus { outline: 2px solid var(--accent); outline-offset: -1px; border-color: transparent; }
.actions { grid-column: 1 / -1; display: flex; justify-content: space-between; align-items: center; gap: 1rem; flex-wrap: wrap; }
.hint { color: var(--muted); font-size: .8rem; }
button.primary { font: inherit; font-weight: 600; background: var(--accent); color: var(--accent-text); border: 0; border-radius: 8px; padding: .55rem 1.1rem; cursor: pointer; }
button.primary:hover { filter: brightness(1.08); }
#error:not(:empty) { margin-bottom: 1rem; padding: .7rem 1rem; border-radius: 10px; background: var(--danger-soft); color: var(--danger); }
#error p { margin: 0; }
.days { columns: 24rem; column-gap: 1.5rem; }
.day { margin-bottom: 1.5rem; break-inside: avoid; }
.day h2 { display: flex; gap: .5rem; align-items: baseline; font-size: .95rem; margin: 0 0 .5rem; }
.day h2 span { color: var(--muted); font-weight: 400; }
.day.today h2 { color: var(--accent); }
.day ul { list-style: none; margin: 0; padding: 0; }
.event { display: grid; grid-template-columns: 7.5rem 1fr; gap: .75rem; align-items: start; background: var(--card); border: 1px solid var(--line); border-radius: 10px; padding: .6rem .9rem; margin-bottom: .4rem; cursor: pointer; }
.event:hover { border-color: var(--accent); }
.item:hover { filter: brightness(.95); }
.event.past { opacity: .55; }
.event .time { color: var(--muted); font-variant-numeric: tabular-nums; font-size: .9rem; padding-top: .05rem; }
.event .summary { font-weight: 500; overflow-wrap: anywhere; }
.event .detail { color: var(--muted); font-size: .8rem; }
@media (max-width: 30rem) { .event { grid-template-columns: 1fr; gap: .2rem; } }
.empty { color: var(--muted); text-align: center; padding: 2rem 1rem; }
.footer { display: flex; justify-content: space-between; gap: 1rem; color: var(--muted); font-size: .85rem; }
a { color: var(--accent); }
button.secondary { font: inherit; font-size: .85rem; background: var(--accent-soft); color: var(--accent); border: 0; border-radius: 8px; padding: .4rem .8rem; cursor: pointer; }
.suggestions, #error { max-width: 60rem; }
.suggestions h2 { font-size: .95rem; margin: 0 0 .5rem; }
.suggestions:has(form, .msg-error, .msg-status) { margin-bottom: 2rem; }
.msg-status { color: var(--muted); font-size: .8rem; margin: .4rem 0 0; overflow-wrap: anywhere; }
form.suggestion { display: grid; gap: .6rem; margin-bottom: .6rem; border-color: var(--accent); }
form.suggestion p { margin: 0; }
form.suggestion .context { font-size: .85rem; overflow-wrap: anywhere; }
form.suggestion .fields { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: .6rem; }
form.suggestion .title { grid-column: 1 / -1; }
form.suggestion .actions { justify-content: flex-end; }
@media (max-width: 30rem) { form.suggestion .fields { grid-template-columns: repeat(2, minmax(0, 1fr)); } form.suggestion .date { grid-column: 1 / -1; } }
.msg-error { color: var(--danger); font-size: .85rem; margin: .4rem 0 0; overflow-wrap: anywhere; }
.wrap.fill { height: 100vh; height: 100dvh; display: flex; flex-direction: column; padding-bottom: 1rem; }
.wrap.fill #events { flex: 1; min-height: 0; display: flex; flex-direction: column; }
.wrap.fill .grid-scroll { flex: 1; min-height: 24rem; overflow: auto; margin-bottom: 0; border: 1px solid var(--line); border-radius: 12px; background: var(--card); }
nav.views { display: flex; align-items: center; gap: .75rem; flex-wrap: wrap; }
nav.views h2 { font-size: 1.1rem; margin: 0; }
.tabs, .move { display: flex; border: 1px solid var(--line); border-radius: 8px; overflow: hidden; background: var(--card); }
.tabs a, .move a { padding: .35rem .8rem; text-decoration: none; color: var(--text); font-size: .9rem; }
.tabs a + a, .move a + a { border-left: 1px solid var(--line); }
.tabs a.on { background: var(--accent-soft); color: var(--accent); font-weight: 600; }
.grid-scroll { overflow-x: auto; margin-bottom: 1.5rem; }
.item { background: var(--accent-soft); border-left: 3px solid var(--accent); border-radius: 4px; font-size: .75rem; line-height: 1.25; padding: 1px 4px; overflow: hidden; white-space: nowrap; text-overflow: ellipsis; cursor: pointer; }
.item span { color: var(--muted); font-variant-numeric: tabular-nums; }
.item.past { opacity: .55; }
.week { --head: 4.5rem; display: grid; grid-template-columns: 3rem repeat(var(--days), minmax(5.5rem, 1fr)); grid-template-rows: auto auto minmax(72rem, 1fr); min-height: 100%; }
.week .head, .week .corner { position: sticky; top: 0; z-index: 2; height: var(--head); background: var(--card); text-align: center; padding: .6rem 0 .8rem; font-size: .85rem; color: var(--muted); border-bottom: 1px solid var(--line); }
.week .head { border-left: 1px solid var(--line); }
.week .head b { display: block; font-size: 1.2rem; color: var(--text); }
.week .head.today b { color: var(--accent); }
.week .label, .week .allday { position: sticky; top: var(--head); z-index: 2; background: var(--card); }
.week .label { font-size: .7rem; color: var(--muted); padding: .3rem .2rem; border-bottom: 1px solid var(--line); }
.week .allday { touch-action: manipulation; border-left: 1px solid var(--line); border-bottom: 1px solid var(--line); padding: 2px; display: grid; gap: 2px; align-content: start; min-width: 0; }
.week .hours { display: grid; grid-template-rows: repeat(24, 1fr); }
.week .hours span { font-size: .7rem; color: var(--muted); text-align: right; padding-right: .3rem; transform: translateY(-.45rem); }
.week .hours span:first-child { visibility: hidden; }
.week .col { touch-action: manipulation; position: relative; border-left: 1px solid var(--line); background-image: linear-gradient(to bottom, var(--line) 0 1px, transparent 1px); background-size: 100% calc(100% / 24); }
.week .col.today { background-color: color-mix(in srgb, var(--accent-soft) 40%, transparent); }
.week .col .item { position: absolute; white-space: normal; border: 1px solid var(--card); border-left: 3px solid var(--accent); }
.week .now { position: absolute; left: 0; right: 0; border-top: 2px solid var(--danger); }
.month { display: grid; grid-template-columns: repeat(7, minmax(4.5rem, 1fr)); grid-auto-rows: minmax(6.5rem, 1fr); grid-template-rows: auto; min-height: 100%; }
.month .wd { text-align: center; font-size: .8rem; color: var(--muted); padding: .3rem; }
.month .cell { touch-action: manipulation; min-width: 0; overflow: hidden; border-top: 1px solid var(--line); border-left: 1px solid var(--line); padding: .25rem; display: grid; gap: 2px; align-content: start; }
.month .cell:nth-child(7n+1) { border-left: 0; }
.month .cell.outside { background: var(--bg); }
.month .num { justify-self: start; font-size: .8rem; text-decoration: none; color: var(--text); padding: 0 .35rem; border-radius: 999px; }
.month .outside .num { color: var(--muted); }
.month .today .num { background: var(--accent); color: var(--accent-text); }
.month .more { font-size: .75rem; color: var(--muted); text-decoration: none; }
@media (max-width: 40rem) {
  /* iOS zooms into fields under 16px, gives date and time inputs a native minimum width
     that overflows narrow columns, centers their text and collapses them when empty. */
  input, select { font-size: 16px; }
  input[type=date], input[type=time] { -webkit-appearance: none; appearance: none; }
  ::-webkit-date-and-time-value { text-align: left; min-height: 1.45em; }
  header { display: grid; grid-template-columns: auto auto minmax(0, 1fr) auto; align-items: center; gap: .6rem .75rem; margin-bottom: .75rem; }
  .head-main, nav.views, .head-actions { display: contents; }
  header h1, .user { display: none; }
  nav.views .tabs { grid-area: 1 / 1 / 2 / 4; justify-self: start; }
  header button.primary { grid-area: 1 / 4; padding: .45rem .7rem; font-size: .9rem; }
  .tabs a, .move a { padding: .35rem .6rem; }
  header .side-toggle { grid-area: 2 / 1; padding: .3rem .5rem; }
  nav.views .move { grid-area: 2 / 2; }
  nav.views h2 { grid-area: 2 / 3 / 3 / 5; font-size: .95rem; line-height: 1.2; }
  #side { position: fixed; left: 0; z-index: 10; width: min(17rem, 85vw); box-shadow: 0 0 2rem rgb(0 0 0 / .35); overscroll-behavior: contain; }
  .month { grid-template-columns: repeat(7, minmax(0, 1fr)); }
  .month .cell { padding: .15rem; }
  .month .item { font-size: .65rem; padding: 1px 2px; }
  .month .item span { display: none; }
  .month .more { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
}
@media (max-width: 23rem) {
  header button.primary { font-size: 0; padding: .2rem .8rem; }
  header button.primary::before { content: "+"; font-size: 1.4rem; }
}
</style>
</head>
<body>
<script>
  // Set before the first paint, so an open sidebar doesn't flash in. Phones always start with it closed.
  if (matchMedia("(min-width: 40.01rem) and (hover: hover)").matches && localStorage.getItem("side") === "open") document.body.classList.add("side-open");
</script>
{{template "side" .Side}}
<div class="wrap{{if .Grid}} fill{{end}}">
<header><div class="head-main"><button class="side-toggle" type="button" aria-label="Show months" aria-controls="side">☰</button><h1>Calendar</h1>{{template "views" .Events}}</div><div class="head-actions"><span class="user">{{.User}}</span><button class="primary" aria-label="New event" hx-get="{{.Events.NewURL}}" hx-target="#event-body" hx-swap="innerHTML">New event</button></div></header>
<div id="error" role="alert"></div>
{{template "suggestions" .Suggestions}}
{{template "events" .Events}}
</div>
<dialog id="event"><div id="event-body" class="dialog-body"></div></dialog>
<script>
(() => {
  // The event dialog opens once its form has loaded. The error box moves into it
  // while it is open: a modal dialog hides the page behind it.
  const dialog = document.getElementById("event");
  const error = document.getElementById("error");
  const header = document.querySelector("header");
  document.addEventListener("htmx:after:swap", e => {
    if (e.target.getAttribute?.("hx-target") !== "#event-body" || e.detail.ctx.response?.status >= 400) return;
    error.replaceChildren();
    dialog.querySelector(".error-slot").append(error);
    if (!dialog.open) dialog.showModal();
    dialog.scrollTop = 0;
    // On touch screens focusing scrolls the dialog and can pop up the keyboard, hiding the heading.
    if (matchMedia("(hover: hover)").matches) dialog.querySelector("input[name=summary]").focus({preventScroll: true});
  });
  // Only a click that starts on the backdrop closes it: a text selection dragged out of a field mustn't.
  let downOnBackdrop = false;
  dialog.addEventListener("mousedown", e => { downOnBackdrop = e.target === dialog; });
  dialog.addEventListener("click", e => { if (e.target === dialog && downOnBackdrop) dialog.close(); });
  dialog.addEventListener("close", () => header.after(error));

  const newButton = document.querySelector("header .primary");
  // The click that closes the sidebar widens the page, so the second click of that double-click lands on another day.
  let sideClosedAt = -Infinity;
  document.addEventListener("dblclick", e => {
    if (e.timeStamp - sideClosedAt < 500) return;
    const slot = e.target.closest("[data-add]");
    if (!slot || e.target.closest(".item, a")) return;
    let at = slot.dataset.add;
    if (slot.classList.contains("col")) {
      const half = Math.floor((e.clientY - slot.getBoundingClientRect().top) / slot.offsetHeight * 48);
      const minutes = Math.min(Math.max(half, 0), 47) * 30;
      at += "T" + String(Math.floor(minutes / 60)).padStart(2, "0") + ":" + String(minutes % 60).padStart(2, "0");
    }
    getSelection().removeAllRanges();
    htmx.ajax("GET", newButton.getAttribute("hx-get") + "&at=" + encodeURIComponent(at), {source: newButton, target: "#event-body", swap: "innerHTML"});
  });

  // The sidebar's months: opened scrolled to the shown month, extended at either end while scrolling.
  const side = document.getElementById("side");
  const months = side.querySelector(".months");
  const phone = matchMedia("(max-width: 40rem)");
  const remembers = matchMedia("(min-width: 40.01rem) and (hover: hover)");
  // After a failure that end stays as it is until the next page load, instead of retrying on every scroll.
  const stopped = {top: false, bottom: false};
  let placed = false, loading = false;
  const placeMonths = () => {
    if (placed || !document.body.classList.contains("side-open")) return;
    placed = true;
    side.scrollTop = months.querySelector(".current").offsetTop - parseFloat(getComputedStyle(side).scrollPaddingTop);
  };
  document.querySelectorAll(".side-toggle").forEach(b => b.addEventListener("click", () => {
    const open = document.body.classList.toggle("side-open");
    if (remembers.matches) localStorage.setItem("side", open ? "open" : "");
    placeMonths();
  }));
  placeMonths();
  // A click beside the sidebar closes it. Below 40rem the sidebar covers the page, so the tap does nothing else.
  document.addEventListener("click", e => {
    if (!document.body.classList.contains("side-open") || e.target.closest("#side, .side-toggle")) return;
    document.body.classList.remove("side-open");
    sideClosedAt = e.timeStamp;
    if (remembers.matches) localStorage.setItem("side", "");
    if (!phone.matches) return;
    e.preventDefault();
    e.stopPropagation();
  }, true);
  const more = async before => {
    const end = before ? "top" : "bottom";
    if (loading || stopped[end]) return;
    loading = true;
    const [y, m] = (before ? months.firstElementChild : months.lastElementChild).dataset.month.split("-").map(Number);
    const from = new Date(y, m - 1 + (before ? -6 : 1), 1);
    const url = side.dataset.url + "&from=" + from.getFullYear() + "-" + String(from.getMonth() + 1).padStart(2, "0");
    try {
      const res = await fetch(url);
      const text = await res.text();
      if (!res.ok) {
        stopped[end] = true;
        // Our own errors carry their code; a proxy's error page doesn't.
        if (text.includes("E-UI-")) error.innerHTML = text;
        else error.replaceChildren(Object.assign(document.createElement("p"), {textContent: "E-UI-MONTHS-STATUS could not load more months: HTTP " + res.status}));
        return;
      }
      const anchor = months.firstElementChild, gap = anchor.offsetTop - side.scrollTop;
      months.insertAdjacentHTML(before ? "afterbegin" : "beforeend", text);
      // Months added above would push the visible ones down. Scroll snapping may already have
      // kept them in place, so put the old first month back where it was rather than adding the height.
      if (before) side.scrollTop = anchor.offsetTop - gap;
    } catch (e) {
      stopped[end] = true;
      console.log("E-UI-MONTHS-FETCH", e);
      error.replaceChildren(Object.assign(document.createElement("p"), {textContent: "E-UI-MONTHS-FETCH could not load more months: " + e.message}));
    } finally {
      loading = false;
    }
  };
  // Two screens ahead, so a fling doesn't reach the end before the months arrive.
  side.addEventListener("scroll", () => {
    if (!placed) return;
    const ahead = 2 * side.clientHeight;
    if (side.scrollTop < ahead) more(true);
    else if (side.scrollHeight - side.scrollTop - side.clientHeight < ahead) more(false);
  });

  // The week scrolls inside the page: start at 07:00, and keep the place when a poll re-renders it.
  let top = null;
  const place = () => {
    const grid = document.querySelector("#events .grid-scroll");
    const col = grid && grid.querySelector(".week .col");
    if (!col) return;
    // The heads and the all-day row stick at the top, so the hours start right under them;
    // 8px more keeps the 07:00 label, which sits half above its line, clear of them.
    grid.scrollTop = top ?? col.offsetHeight * 7 / 24 - 8;
    grid.onscroll = () => { top = grid.scrollTop; };
  };
  place();
  document.addEventListener("htmx:after:swap", place);
})();
</script>
</body>
</html>
{{end}}

{{define "views"}}<nav class="views"><div class="tabs"><a href="{{.DayURL}}"{{if eq .Mode "day"}} class="on"{{end}}>Day</a><a href="{{.WeekURL}}"{{if eq .Mode "week"}} class="on"{{end}}>Week</a><a href="{{.MonthURL}}"{{if eq .Mode "month"}} class="on"{{end}}>Month</a><a href="{{.ListURL}}"{{if eq .Mode "list"}} class="on"{{end}}>List</a></div>
{{if ne .Mode "list"}}<div class="move"><a href="{{.TodayURL}}">Today</a><a href="{{.PrevURL}}" aria-label="Previous">‹</a><a href="{{.NextURL}}" aria-label="Next">›</a></div><h2>{{.Title}}</h2>{{end}}</nav>{{end}}

{{define "events"}}<section id="events" hx-get="{{.PollURL}}" hx-trigger="every 10s" hx-swap="outerHTML"{{if .OOB}} hx-swap-oob="true"{{end}}>
{{if eq .Mode "day" "week"}}{{template "week" .Grid}}{{else if eq .Mode "month"}}{{template "month" .Grid}}{{else}}
<div class="days">{{range .Days}}<div class="day{{if .Today}} today{{end}}">
<h2>{{.Label}}{{if .Date}} <span>{{.Date}}</span>{{end}}</h2>
<ul>{{range .Rows}}<li class="event{{if .Past}} past{{end}}" hx-get="{{.EditURL}}" hx-target="#event-body" hx-swap="innerHTML" hx-trigger="click, keyup[key=='Enter']" tabindex="0"><span class="time">{{.Time}}</span><div class="body"><div class="summary">{{.Summary}}</div>{{if .Detail}}<div class="detail">{{.Detail}}</div>{{end}}</div></li>{{end}}</ul>
</div>{{end}}</div>{{if not .Days}}<p class="empty">{{if .Past}}No events yet.{{else}}Nothing coming up.{{end}}</p>{{end}}
<div class="footer"><span>{{if .Hidden}}{{.Hidden}} past events hidden{{end}}</span><a href="/?view=list{{if not .Past}}&past=1{{end}}">{{if .Past}}Hide past events{{else}}Show past events{{end}}</a></div>
{{end}}</section>{{end}}

{{define "week"}}<div class="grid-scroll"><div class="week" style="--days:{{len .Days}}">
<div class="corner"></div>{{range .Days}}<div class="head{{if .Today}} today{{end}}">{{.Weekday}} <b>{{.Num}}</b></div>{{end}}
<div class="label">all day</div>{{range .Days}}<div class="allday" data-add="{{.Date}}">{{range .AllDay}}<div class="item{{if .Past}} past{{end}}" title="{{.Title}}" hx-get="{{.EditURL}}" hx-target="#event-body" hx-swap="innerHTML" hx-trigger="click, keyup[key=='Enter']" tabindex="0">{{.Summary}}</div>{{end}}</div>{{end}}
<div class="hours">{{range .Hours}}<span>{{.}}</span>{{end}}</div>
{{range .Days}}<div class="col{{if .Today}} today{{end}}" data-add="{{.Date}}">{{range .Timed}}<div class="item{{if .Past}} past{{end}}" style="top:{{printf "%.3f" .Top}}%;height:{{printf "%.3f" .Height}}%;left:{{printf "%.3f" .Left}}%;width:{{printf "%.3f" .Width}}%" title="{{.Title}}" hx-get="{{.EditURL}}" hx-target="#event-body" hx-swap="innerHTML" hx-trigger="click, keyup[key=='Enter']" tabindex="0">{{if .Time}}<span>{{.Time}}</span> {{end}}{{.Summary}}</div>{{end}}{{if .ShowNow}}<div class="now" style="top:{{printf "%.3f" .NowTop}}%"></div>{{end}}</div>{{end}}
</div></div>{{end}}

{{define "month"}}<div class="grid-scroll"><div class="month">
{{range .Weekdays}}<div class="wd">{{.}}</div>{{end}}
{{range .Days}}<div class="cell{{if .Outside}} outside{{end}}{{if .Today}} today{{end}}" data-add="{{.Date}}"><a class="num" href="{{.Link}}">{{.Num}}</a>{{range .Items}}<div class="item{{if .Past}} past{{end}}" title="{{.Title}}" hx-get="{{.EditURL}}" hx-target="#event-body" hx-swap="innerHTML" hx-trigger="click, keyup[key=='Enter']" tabindex="0">{{if .Time}}<span>{{.Time}}</span> {{end}}{{.Summary}}</div>{{end}}{{if .More}}<a class="more" href="{{.Link}}">+{{.More}} more</a>{{end}}</div>{{end}}
</div></div>{{end}}
`))
