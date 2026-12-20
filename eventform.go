package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ── event dialog ─────────────────────────────────────────────────────────────

// The dialog adds a new event or edits one: its title, location, times and a
// plain repeat rule. Editing rewrites only those properties of the event and
// keeps everything else a CalDAV client put there (alarms, notes, exceptions).

var weekdayCodes = []string{"MO", "TU", "WE", "TH", "FR", "SA", "SU"}

type weekdayBox struct {
	Code, Label string
	On          bool
}

type eventForm struct {
	Heading, SaveURL, DeleteURL, ETag string
	Summary, Location, Zone           string
	AllDay, Series                    bool
	Date, Start, EndDate, End         string
	Freq, CustomRule                  string // Freq "KEEP": a rule the form can't show, kept as is
	Interval                          int
	Weekdays                          []weekdayBox
	Ends, Until                       string // Ends: "never", "until" or "count"
	Count                             int
}

// uiEventForm renders the dialog's content: a blank form, or the named event's.
func (s *server) uiEventForm(w http.ResponseWriter, r *http.Request, user string, view uiView) {
	name := r.URL.Query().Get("name")
	f := eventForm{Interval: 1, Ends: "never"}
	if name == "" {
		day := addDate(view)
		at := r.URL.Query().Get("at")
		// Parsed in UTC: only the wall clock matters, and UTC has no DST gap to skip over.
		if t, err := time.Parse("2006-01-02T15:04", at); err == nil {
			day, f.Start = t, t.Format("15:04")
			if end := t.Add(time.Hour); end.Day() == t.Day() {
				f.End = end.Format("15:04")
			}
		} else if t, err := time.Parse("2006-01-02", at); err == nil {
			day, f.AllDay = t, true
		}
		f.Heading, f.SaveURL, f.Date = "New event", view.link("/~/events", url.Values{}), day.Format("2006-01-02")
		f.Weekdays = weekdayBoxes(day, "")
		render(w, "eventform", f)
		return
	}
	if !validName.MatchString(name) || !strings.HasSuffix(name, ".ics") {
		uiError(w, http.StatusBadRequest, "E-UI-OPEN-BAD-EVENT", fmt.Errorf("invalid event name %q", name))
		return
	}
	res := resource{kind: kObj, user: user, segs: []string{user, uiCal, name}}
	found, err := s.load(r.Context(), &res, true)
	if err != nil {
		uiError(w, http.StatusInternalServerError, "E-UI-DB-OPEN-EVENT", err)
		return
	}
	if !found {
		uiError(w, http.StatusNotFound, "E-UI-OPEN-GONE", errors.New("the event was just deleted elsewhere"))
		return
	}
	ev := parseEvent(res.obj.data)
	if ev.todo {
		uiError(w, http.StatusUnprocessableEntity, "E-UI-OPEN-TODO", errors.New("tasks can't be edited here, only events"))
		return
	}

	f.Heading, f.ETag = "Edit event", res.obj.etag
	f.SaveURL = view.link("/~/events", url.Values{"name": {name}})
	f.DeleteURL = f.SaveURL
	f.Summary, f.Location, f.AllDay, f.Series = ev.summary, ev.location, ev.allDay, ev.repeats
	start, end := ev.start, ev.ends().In(ev.start.Location())
	if start.IsZero() {
		start, end = midnight(time.Now()), time.Time{}
	}
	f.Zone = ev.zone
	f.Date = start.Format("2006-01-02")
	if ev.allDay {
		end = end.AddDate(0, 0, -1)
	} else {
		f.Start = start.Format("15:04")
		if !ev.end.IsZero() {
			f.End = end.Format("15:04")
		}
	}
	// An end on the start's day stays empty, so the end follows when the date is moved.
	if end.After(start) && end.Format("2006-01-02") != f.Date {
		f.EndDate = end.Format("2006-01-02")
	}

	rule := map[string]string{}
	for _, part := range strings.Split(ev.rrule, ";") {
		if k, v, ok := strings.Cut(part, "="); ok {
			rule[strings.ToUpper(k)] = strings.ToUpper(v)
		}
	}
	f.Weekdays = weekdayBoxes(start, rule["BYDAY"])
	plain := true
	for k, v := range rule {
		switch k {
		case "FREQ":
			plain = plain && slices.Contains([]string{"DAILY", "WEEKLY", "MONTHLY", "YEARLY"}, v)
			f.Freq = v
		case "INTERVAL":
			n, err := strconv.Atoi(v)
			plain = plain && err == nil && n >= 1
			f.Interval = max(n, 1)
		case "BYDAY":
			plain = plain && rule["FREQ"] == "WEEKLY" && !slices.ContainsFunc(strings.Split(v, ","), func(d string) bool { return !slices.Contains(weekdayCodes, d) })
		case "COUNT":
			n, err := strconv.Atoi(v)
			plain = plain && err == nil && n >= 1
			f.Ends, f.Count = "count", n
		case "UNTIL":
			t, _, _ := parseTime(v, "")
			plain = plain && !t.IsZero() && rule["COUNT"] == ""
			f.Ends, f.Until = "until", t.In(start.Location()).Format("2006-01-02")
		case "WKST":
			plain = plain && v == "MO"
		default:
			plain = false
		}
	}
	if ev.rrule != "" && !plain {
		f.Freq, f.CustomRule = "KEEP", ev.rrule
	}
	render(w, "eventform", f)
}

// addDate is the date a new event starts with: today, unless the view shows
// other days.
func addDate(view uiView) time.Time {
	today := midnight(time.Now())
	from, to := view.span()
	switch {
	case (view.Mode == "day" || view.Mode == "week") && (today.Before(from) || !today.Before(to)),
		view.Mode == "month" && today.Format("2006-01") != view.Date.Format("2006-01"):
		return view.Date
	}
	return today
}

// weekdayBoxes are the weekly rule's days: those of BYDAY, or the start's.
func weekdayBoxes(start time.Time, byday string) []weekdayBox {
	days := strings.Split(byday, ",")
	if byday == "" {
		days = []string{weekdayCodes[(int(start.Weekday())+6)%7]}
	}
	var boxes []weekdayBox
	for i, code := range weekdayCodes {
		boxes = append(boxes, weekdayBox{Code: code, Label: time.Weekday((i + 1) % 7).String()[:3], On: slices.Contains(days, code)})
	}
	return boxes
}

func (s *server) uiAddEvent(w http.ResponseWriter, r *http.Request, user string, view uiView) {
	if err := r.ParseForm(); err != nil {
		uiError(w, http.StatusBadRequest, "E-UI-ADD-FORM", err)
		return
	}
	props, _, _, code, err := readEventForm(r, "", time.Local, "")
	if err != nil {
		uiError(w, http.StatusUnprocessableEntity, code, err)
		return
	}
	uid := rand.Text()
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//caldav-server//web ui//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\n")
	for _, p := range props {
		b.WriteString(foldLine(p))
	}
	b.WriteString("END:VEVENT\r\nEND:VCALENDAR\r\n")
	if status, code, err := s.insertEvent(r.Context(), user, uid+".ics", []byte(b.String())); err != nil {
		uiError(w, status, code, err)
		return
	}
	s.renderEvents(w, r.Context(), user, view, "E-UI-DB-ADD-EVENTS", clearError)
}

func (s *server) uiEditEvent(w http.ResponseWriter, r *http.Request, user string, view uiView) {
	name := r.URL.Query().Get("name")
	if !validName.MatchString(name) || !strings.HasSuffix(name, ".ics") {
		uiError(w, http.StatusBadRequest, "E-UI-EDIT-BAD-EVENT", fmt.Errorf("invalid event name %q", name))
		return
	}
	// Read the body before taking the lock, so a slow upload can't hold up every write.
	if err := r.ParseForm(); err != nil {
		uiError(w, http.StatusBadRequest, "E-UI-EDIT-FORM", err)
		return
	}
	if status, code, err := s.updateEvent(r.Context(), user, name, r); err != nil {
		uiError(w, status, code, err)
		return
	}
	s.renderEvents(w, r.Context(), user, view, "E-UI-DB-EDIT-EVENTS", clearError)
}

// updateEvent applies the form to the stored event if nobody changed it since
// the form was opened. The form is read under the lock because its times are
// read in the stored event's zone.
func (s *server) updateEvent(ctx context.Context, user, name string, r *http.Request) (int, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return http.StatusInternalServerError, "E-UI-DB-EDIT-BEGIN", err
	}
	defer tx.Rollback()
	var etag string
	var data []byte
	err = tx.QueryRowContext(ctx, `SELECT etag, data FROM objects WHERE user = ? AND cal = ? AND name = ?`, user, uiCal, name).Scan(&etag, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound, "E-UI-EDIT-GONE", errors.New("the event was deleted elsewhere in the meantime")
	} else if err != nil {
		return http.StatusInternalServerError, "E-UI-DB-EDIT-READ", err
	}
	if etag != r.FormValue("etag") {
		return http.StatusConflict, "E-UI-EDIT-CONFLICT", errors.New("the event was changed elsewhere in the meantime; close and reopen it to see the change")
	}
	ev := parseEvent(data)
	if ev.todo {
		return http.StatusUnprocessableEntity, "E-UI-EDIT-TODO", errors.New("tasks can't be edited here, only events")
	}
	zone, loc := ev.zone, ev.start.Location()
	if ev.allDay || ev.start.IsZero() {
		zone, loc = "", time.Local
	}
	props, start, allDay, code, err := readEventForm(r, zone, loc, ev.rrule)
	if err != nil {
		return http.StatusUnprocessableEntity, code, err
	}
	// Excluded dates keep their day but take the start's time of day and type:
	// an EXDATE must match an occurrence exactly. Moving them by the start's
	// shift would be wrong for rules whose days don't follow the start (BYDAY).
	repeats := strings.HasPrefix(props[len(props)-1], "RRULE:") || (ev.rrule == "" && ev.repeats)
	if repeats && !ev.start.IsZero() {
		for _, x := range ev.exdates {
			if x.IsZero() {
				continue
			}
			x = x.In(ev.start.Location())
			day := time.Date(x.Year(), x.Month(), x.Day(), start.Hour(), start.Minute(), 0, 0, start.Location())
			if allDay {
				props = append(props, "EXDATE;VALUE=DATE:"+day.Format("20060102"))
			} else {
				props = append(props, stampTime("EXDATE", zone, day))
			}
		}
	}
	// Apple's map pin would still point at the old place.
	locationChanged := strings.TrimSpace(r.FormValue("location")) != ev.location
	data, ok := rewriteEvent(data, props, locationChanged)
	if !ok {
		return http.StatusUnprocessableEntity, "E-UI-EDIT-NO-EVENT", errors.New("the calendar object has no event in it")
	}
	if repeats && !ev.start.IsZero() {
		data = moveRecurrenceIDs(data, start, zone, allDay)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE objects SET etag = ?, modified = ?, data = ? WHERE user = ? AND cal = ? AND name = ?`,
		etagOf(data), time.Now().Unix(), data, user, uiCal, name); err != nil {
		return http.StatusInternalServerError, "E-UI-DB-EDIT-WRITE", err
	}
	if err := bumpCtag(ctx, tx, user, uiCal); err != nil {
		return http.StatusInternalServerError, "E-UI-DB-EDIT-CTAG", err
	}
	if err := tx.Commit(); err != nil {
		return http.StatusInternalServerError, "E-UI-DB-EDIT-COMMIT", err
	}
	return 0, "", nil
}

// readEventForm turns the dialog's fields into the event's properties. Times
// are written in zone ("" floating, "UTC", or a TZID) and read in loc.
// keptRule is the event's RRULE, written back when the form keeps it.
func readEventForm(r *http.Request, zone string, loc *time.Location, keptRule string) (props []string, start time.Time, allDay bool, code string, err error) {
	fail := func(code string, err error) ([]string, time.Time, bool, string, error) {
		return nil, time.Time{}, false, code, err
	}
	summary := strings.TrimSpace(r.FormValue("summary"))
	if summary == "" {
		return fail("E-UI-EVENT-SUMMARY", errors.New("the event needs a title"))
	}
	date, err := time.ParseInLocation("2006-01-02", r.FormValue("date"), loc)
	if err != nil {
		return fail("E-UI-FORM-DATE", errors.New("the date is missing or invalid"))
	}
	endDate := date
	if v := r.FormValue("end_date"); v != "" {
		if endDate, err = time.ParseInLocation("2006-01-02", v, loc); err != nil {
			return fail("E-UI-FORM-END-DATE", errors.New("the end date is invalid"))
		}
	}

	allDay = r.FormValue("allday") != ""
	now := time.Now().UTC().Format("20060102T150405Z")
	props = []string{"DTSTAMP:" + now, "LAST-MODIFIED:" + now}
	if allDay {
		if endDate.Before(date) {
			return fail("E-UI-FORM-END-BEFORE", errors.New("the end date can't be before the start date"))
		}
		start = date
		props = append(props, "DTSTART;VALUE=DATE:"+date.Format("20060102"), "DTEND;VALUE=DATE:"+endDate.AddDate(0, 0, 1).Format("20060102"))
	} else {
		start, err = time.ParseInLocation("2006-01-02 15:04", date.Format("2006-01-02")+" "+r.FormValue("start"), loc)
		if err != nil {
			return fail("E-UI-FORM-START", errors.New("enter a start time, or tick all day"))
		}
		end := start.Add(time.Hour)
		if v := r.FormValue("end"); v != "" {
			end, err = time.ParseInLocation("2006-01-02 15:04", endDate.Format("2006-01-02")+" "+v, loc)
			if err != nil || !end.After(start) {
				return fail("E-UI-FORM-END", errors.New("the end must be after the start"))
			}
		} else if !endDate.Equal(date) {
			return fail("E-UI-FORM-END-TIME", errors.New("enter an end time for an event that ends on another day"))
		}
		props = append(props, stampTime("DTSTART", zone, start), stampTime("DTEND", zone, end))
	}
	props = append(props, "SUMMARY:"+escapeText(summary))
	if location := strings.TrimSpace(r.FormValue("location")); location != "" {
		props = append(props, "LOCATION:"+escapeText(location))
	}

	// UNTIL has DTSTART's type, and is in UTC when the start has a zone.
	until := func(day time.Time) string {
		switch {
		case allDay:
			return day.Format("20060102")
		case zone == "":
			return day.Format("20060102") + "T235959"
		}
		return day.AddDate(0, 0, 1).Add(-time.Second).UTC().Format("20060102T150405Z")
	}
	freq := r.FormValue("freq")
	switch {
	case freq == "":
		return props, start, allDay, "", nil
	case freq == "KEEP" && keptRule != "":
		// A switch between all day and timed changes the type UNTIL must have.
		parts := strings.Split(keptRule, ";")
		for i, part := range parts {
			k, v, _ := strings.Cut(part, "=")
			if strings.EqualFold(k, "UNTIL") && strings.Contains(v, "T") == allDay {
				t, _, _ := parseTime(v, "")
				if t.IsZero() {
					continue
				}
				t = t.In(loc)
				parts[i] = "UNTIL=" + until(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc))
			}
		}
		return append(props, "RRULE:"+strings.Join(parts, ";")), start, allDay, "", nil
	case !slices.Contains([]string{"DAILY", "WEEKLY", "MONTHLY", "YEARLY"}, freq):
		return fail("E-UI-FORM-FREQ", fmt.Errorf("unknown repeat %q", freq))
	}
	rule := "FREQ=" + freq
	if v := r.FormValue("interval"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 999 {
			return fail("E-UI-FORM-INTERVAL", errors.New("repeat every 1 to 999 periods"))
		}
		if n > 1 {
			rule += ";INTERVAL=" + strconv.Itoa(n)
		}
	}
	if freq == "WEEKLY" {
		days := r.Form["byday"]
		for _, d := range days {
			if !slices.Contains(weekdayCodes, d) {
				return fail("E-UI-FORM-DAY", fmt.Errorf("unknown weekday %q", d))
			}
		}
		var byday []string
		for _, code := range weekdayCodes {
			if slices.Contains(days, code) {
				byday = append(byday, code)
			}
		}
		if len(byday) > 0 {
			rule += ";BYDAY=" + strings.Join(byday, ",")
		}
	}
	switch r.FormValue("ends") {
	case "until":
		last, err := time.ParseInLocation("2006-01-02", r.FormValue("until"), loc)
		if err != nil || last.Before(date) {
			return fail("E-UI-FORM-UNTIL", errors.New("the repeat's last date is missing or before the start"))
		}
		rule += ";UNTIL=" + until(last)
	case "count":
		n, err := strconv.Atoi(r.FormValue("count"))
		if err != nil || n < 1 || n > 9999 {
			return fail("E-UI-FORM-COUNT", errors.New("repeat 1 to 9999 times"))
		}
		rule += ";COUNT=" + strconv.Itoa(n)
	}
	return append(props, "RRULE:"+rule), start, allDay, "", nil
}

// stampTime writes a time property in zone: "" floating, "UTC", or a TZID.
func stampTime(name, zone string, t time.Time) string {
	switch zone {
	case "":
		return name + ":" + t.Format("20060102T150405")
	case "UTC":
		return name + ":" + t.UTC().Format("20060102T150405Z")
	}
	tzid := zone
	if strings.ContainsAny(tzid, `:;,`) {
		tzid = `"` + tzid + `"`
	}
	return name + ";TZID=" + tzid + ":" + t.Format("20060102T150405")
}

// rewriteEvent replaces the form's properties in the first VEVENT, the one
// parseEvent shows, and keeps every other line.
func rewriteEvent(data []byte, props []string, locationChanged bool) ([]byte, bool) {
	unfolded := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(string(data))
	replaced := map[string]bool{"DTSTAMP": true, "LAST-MODIFIED": true, "DTSTART": true, "DTEND": true, "DURATION": true,
		"SUMMARY": true, "LOCATION": true, "RRULE": true, "EXDATE": true, "X-APPLE-STRUCTURED-LOCATION": locationChanged}
	var b strings.Builder
	inEvent, done, nested := false, false, 0
	for _, line := range strings.Split(unfolded, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		name, _, value, _ := splitProperty(line)
		switch {
		case !done && !inEvent && name == "BEGIN" && strings.EqualFold(value, "VEVENT"):
			// Properties come before the event's alarms.
			b.WriteString(foldLine(line))
			for _, p := range props {
				b.WriteString(foldLine(p))
			}
			inEvent = true
			continue
		case inEvent && name == "BEGIN":
			nested++
		case inEvent && name == "END" && nested > 0:
			nested--
		case inEvent && name == "END":
			inEvent, done = false, true
		case inEvent && nested == 0 && replaced[name]:
			continue
		}
		b.WriteString(foldLine(line))
	}
	return []byte(b.String()), done
}

// moveRecurrenceIDs gives the changed occurrences' RECURRENCE-IDs the series'
// new time of day, like the EXDATEs, so they still match an occurrence.
func moveRecurrenceIDs(data []byte, start time.Time, zone string, allDay bool) []byte {
	unfolded := strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(string(data))
	var b strings.Builder
	for _, line := range strings.Split(unfolded, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if name, params, value, ok := splitProperty(line); ok && name == "RECURRENCE-ID" {
			if x, _, _ := parseTime(value, params); !x.IsZero() {
				x = x.In(start.Location())
				day := time.Date(x.Year(), x.Month(), x.Day(), start.Hour(), start.Minute(), 0, 0, start.Location())
				if allDay {
					line = "RECURRENCE-ID;VALUE=DATE:" + day.Format("20060102")
				} else {
					line = stampTime("RECURRENCE-ID", zone, day)
				}
			}
		}
		b.WriteString(foldLine(line))
	}
	return []byte(b.String())
}

var _ = template.Must(uiTemplates.New("eventform").Parse(`
<div class="dialog-head"><h2>{{.Heading}}</h2><button type="button" class="close" aria-label="Close" onclick="this.closest('dialog').close()">✕</button></div>
<div class="error-slot"></div>
<div class="event-form" hx-on:htmx:after:request="if (event.detail.ctx.response?.status < 400) this.closest('dialog').close()">
<form id="event-form" class="edit" autocomplete="off" {{if .ETag}}hx-put="{{.SaveURL}}"{{else}}hx-post="{{.SaveURL}}"{{end}} hx-target="#events" hx-swap="outerHTML">
{{if .ETag}}<input type="hidden" name="etag" value="{{.ETag}}">{{end}}
<label class="wide">Title<input name="summary" required placeholder="What's happening?" value="{{.Summary}}"></label>
<label class="wide">Location<input name="location" placeholder="Optional" value="{{.Location}}"></label>
<label class="check wide"><input type="checkbox" name="allday"{{if .AllDay}} checked{{end}}> All day</label>
<label class="on-date">Date<input name="date" type="date" required value="{{.Date}}"></label>
<label class="at-time">Start<input name="start" type="time" value="{{.Start}}"></label>
<label class="on-date">End date<input name="end_date" type="date" value="{{.EndDate}}"></label>
<label class="at-time">End<input name="end" type="time" value="{{.End}}"></label>
<label>Repeats<select name="freq">
<option value=""{{if eq .Freq ""}} selected{{end}}>Never</option>
<option value="DAILY"{{if eq .Freq "DAILY"}} selected{{end}}>Daily</option>
<option value="WEEKLY"{{if eq .Freq "WEEKLY"}} selected{{end}}>Weekly</option>
<option value="MONTHLY"{{if eq .Freq "MONTHLY"}} selected{{end}}>Monthly</option>
<option value="YEARLY"{{if eq .Freq "YEARLY"}} selected{{end}}>Yearly</option>
{{if .CustomRule}}<option value="KEEP" selected>Custom: {{.CustomRule}}</option>{{end}}
</select></label>
<label class="repeat">Every<span class="every"><input name="interval" type="number" min="1" max="999" value="{{.Interval}}"><span class="unit DAILY">days</span><span class="unit WEEKLY">weeks</span><span class="unit MONTHLY">months</span><span class="unit YEARLY">years</span></span></label>
<fieldset class="repeat weekdays wide"><legend>On</legend>{{range .Weekdays}}<label><input type="checkbox" name="byday" value="{{.Code}}"{{if .On}} checked{{end}}>{{.Label}}</label>{{end}}</fieldset>
<fieldset class="repeat wide"><legend>Ends</legend>
<label><input type="radio" name="ends" value="never"{{if eq .Ends "never"}} checked{{end}}> Never</label>
<label><input type="radio" name="ends" value="until"{{if eq .Ends "until"}} checked{{end}}> On <input name="until" type="date" value="{{.Until}}"></label>
<label><input type="radio" name="ends" value="count"{{if eq .Ends "count"}} checked{{end}}> After <input name="count" type="number" min="1" max="9999" value="{{if .Count}}{{.Count}}{{end}}"> times</label>
</fieldset>
</form>
<div class="actions">
<span class="hint">{{if .Zone}}Times are in {{.Zone}}. {{end}}{{if .Series}}Changes apply to every occurrence.{{end}}</span>
{{if .DeleteURL}}<button type="button" class="danger" hx-delete="{{.DeleteURL}}" hx-target="#events" hx-swap="outerHTML" hx-confirm="Delete “{{.Summary}}”{{if .Series}} and all its occurrences{{end}}?">Delete</button>{{end}}
<button class="primary" form="event-form">{{if .ETag}}Save{{else}}Add event{{end}}</button>
</div>
</div>
`))
