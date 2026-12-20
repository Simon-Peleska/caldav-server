package main

// Day, week and month views of the UI calendar. Unlike the list they expand
// repeating events: a work week that shows only the series' first day is
// useless in a grid.

import (
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// uiView is what the event section shows, carried in the URL of the page and
// of every request the section makes.
type uiView struct {
	Past bool      // list: include past events
	Mode string    // "list", "day", "week" or "month"
	Date time.Time // day, week and month: a day in the one shown, local midnight
}

// defaultMode is the view of a page URL that names none: a phone has room
// for one day only.
func defaultMode(r *http.Request) string {
	if strings.Contains(r.UserAgent(), "Mobi") {
		return "day"
	}
	return "week"
}

func viewOf(q url.Values, fallback string) uiView {
	v := uiView{Past: q.Get("past") == "1", Mode: fallback}
	if m := q.Get("view"); m == "list" || m == "day" || m == "week" || m == "month" {
		v.Mode = m
	}
	day, err := time.ParseInLocation("2006-01-02", q.Get("date"), time.Local)
	// Far-off years would make monthly and yearly series step through every period to get there.
	if err != nil || day.Year() < 1900 || day.Year() > 2200 {
		day = midnight(time.Now())
	}
	v.Date = day
	return v
}

// pageViewOf reads the view of the page an htmx request came from, for answers
// to requests whose own URL doesn't carry it (approving a suggestion).
func pageViewOf(currentURL, fallback string) uiView {
	u, err := url.Parse(currentURL)
	if err != nil {
		return viewOf(nil, fallback)
	}
	return viewOf(u.Query(), fallback)
}

// link is the URL for a request the event section or its dialog makes. It
// always names the view, so the answer doesn't depend on which device asks.
func (v uiView) link(path string, q url.Values) string {
	if v.Past {
		q.Set("past", "1")
	}
	q.Set("view", v.Mode)
	if v.Mode != "list" {
		q.Set("date", v.Date.Format("2006-01-02"))
	}
	return path + "?" + q.Encode()
}

func pageURL(mode string, day time.Time) string {
	if mode == "list" {
		return "/~/?view=list"
	}
	return "/~/?" + url.Values{"view": {mode}, "date": {day.Format("2006-01-02")}}.Encode()
}

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func mondayOf(day time.Time) time.Time {
	return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
}

// span is the days the view shows, [from, to): a day, a week, or the whole
// weeks around a month.
func (v uiView) span() (from, to time.Time) {
	switch v.Mode {
	case "day":
		return v.Date, v.Date.AddDate(0, 0, 1)
	case "week":
		from = mondayOf(v.Date)
		return from, from.AddDate(0, 0, 7)
	}
	first := time.Date(v.Date.Year(), v.Date.Month(), 1, 0, 0, 0, 0, time.Local)
	last := first.AddDate(0, 1, -1)
	return mondayOf(first), mondayOf(last).AddDate(0, 0, 7)
}

// ── repeating events ─────────────────────────────────────────────────────────

// occurrences lists the starts of ev whose time overlaps [from, to). RRULEs
// with parts it doesn't follow (BYSETPOS, "2TU", …) give only the first
// start, like the list shows. RDATE is ignored.
func occurrences(ev eventInfo, from, to time.Time) []time.Time {
	overlaps := func(t time.Time) bool {
		e := occurrenceEnd(ev, t)
		return t.Before(to) && (e.After(from) || t.Equal(from))
	}
	first := func() []time.Time {
		if overlaps(ev.start) {
			return []time.Time{ev.start}
		}
		return nil
	}
	if ev.rrule == "" {
		return first()
	}
	rule := map[string]string{}
	for _, part := range strings.Split(ev.rrule, ";") {
		k, val, _ := strings.Cut(part, "=")
		rule[strings.ToUpper(k)] = strings.ToUpper(val)
	}
	start := ev.start
	freq := rule["FREQ"]
	interval, _ := strconv.Atoi(rule["INTERVAL"])
	interval = max(interval, 1)
	for k, val := range rule {
		switch {
		case k == "FREQ" || k == "INTERVAL" || k == "COUNT" || k == "UNTIL":
		case k == "BYDAY" && freq == "WEEKLY":
		// Weeks are counted from Monday, which only matters for every other week and so on.
		case k == "WKST" && (val == "MO" || interval == 1):
		// Outlook and others spell out what the plain rule means anyway.
		case k == "BYMONTHDAY" && (freq == "MONTHLY" || freq == "YEARLY") && val == strconv.Itoa(start.Day()):
		case k == "BYMONTH" && freq == "YEARLY" && val == strconv.Itoa(int(start.Month())):
		default:
			return first()
		}
	}
	count, _ := strconv.Atoi(rule["COUNT"]) // 0: no limit
	var until time.Time
	if u := rule["UNTIL"]; u != "" {
		params := ""
		if ev.zone != "" {
			params = "TZID=" + ev.zone
		}
		t, allDay, _ := parseTime(u, params)
		if allDay {
			t = t.AddDate(0, 0, 1).Add(-time.Second)
		}
		until = t
	}
	weekdays := map[string]int{"MO": 0, "TU": 1, "WE": 2, "TH": 3, "FR": 4, "SA": 5, "SU": 6}
	var offsets []int // days after Monday
	for _, d := range strings.Split(rule["BYDAY"], ",") {
		if d == "" {
			continue
		}
		off, ok := weekdays[d]
		if !ok {
			return first()
		}
		offsets = append(offsets, off)
	}
	sort.Ints(offsets)
	if len(offsets) == 0 {
		offsets = []int{(int(start.Weekday()) + 6) % 7}
	}

	// Without COUNT, skip the periods that end before the view: an old daily
	// series would otherwise be stepped through day by day on every render.
	// One period of slack covers occurrences that started earlier and still go on.
	skip := 0
	if count == 0 {
		days := int(from.Sub(occurrenceEnd(ev, start)).Hours() / 24)
		switch freq {
		case "DAILY":
			skip = days/interval - 1
		case "WEEKLY":
			skip = days/7/interval - 1
		}
		skip = max(skip, 0)
	}

	var out []time.Time
	n := 0
	add := func(t time.Time) bool {
		if !t.Before(to) || (!until.IsZero() && t.After(until)) || (count > 0 && n >= count) {
			return false
		}
		n++
		if overlaps(t) && !slices.ContainsFunc(ev.exdates, func(x time.Time) bool { return x.Equal(t) }) {
			out = append(out, t)
		}
		return true
	}
	// DTSTART is always the first occurrence, even off the rule's days.
	if skip == 0 && freq == "WEEKLY" && !slices.Contains(offsets, (int(start.Weekday())+6)%7) && !add(start) {
		return out
	}
	for period := skip; period < skip+40000; period++ {
		var candidates []time.Time
		switch freq {
		case "DAILY":
			candidates = []time.Time{start.AddDate(0, 0, period*interval)}
		case "WEEKLY":
			monday := mondayOf(start).AddDate(0, 0, 7*period*interval)
			for _, off := range offsets {
				candidates = append(candidates, monday.AddDate(0, 0, off))
			}
		case "MONTHLY", "YEARLY":
			t := start.AddDate(0, period*interval, 0)
			if freq == "YEARLY" {
				t = start.AddDate(period*interval, 0, 0)
			}
			// The 31st or 29 February: months without that day are skipped.
			if t.Day() == start.Day() {
				candidates = []time.Time{t}
			}
		default:
			return first()
		}
		for _, t := range candidates {
			if !t.Before(start) && !add(t) {
				return out
			}
		}
	}
	return out
}

// occurrenceEnd is when the occurrence starting at t ends. All-day events last
// whole days, which aren't always 24 hours long.
func occurrenceEnd(ev eventInfo, t time.Time) time.Time {
	if ev.allDay {
		days := int(ev.ends().Sub(ev.start).Hours()/24 + 0.5)
		return t.AddDate(0, 0, days)
	}
	return t.Add(ev.ends().Sub(ev.start))
}

// ── grid ─────────────────────────────────────────────────────────────────────

type gridItem struct {
	Summary, Time, Title, EditURL string
	Past                          bool
	Top, Height                   float64 // week: percent of the day
	Left, Width                   float64 // week: percent of the column, for overlaps
	start, end                    time.Time
	lane                          int
}

type gridDay struct {
	date           time.Time
	Weekday, Link  string
	Date           string
	Num            int
	Today, Outside bool // Outside: in the month view, a day of the month before or after
	AllDay, Timed  []gridItem
	Items          []gridItem // month: what fits in the cell
	More           int        // month: entries that don't
	ShowNow        bool
	NowTop         float64
}

type gridView struct {
	Days     []gridDay
	Hours    []string
	Weekdays []string
}

const monthCellItems = 4

func buildGrid(v uiView, objs []resource, now time.Time) gridView {
	from, to := v.span()
	g := gridView{Weekdays: []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}}
	for h := range 24 {
		g.Hours = append(g.Hours, strconv.Itoa(h)+":00")
	}
	index := map[string]int{}
	for d := from; d.Before(to); d = d.AddDate(0, 0, 1) {
		index[d.Format("2006-01-02")] = len(g.Days)
		g.Days = append(g.Days, gridDay{date: d, Weekday: d.Format("Mon"), Date: d.Format("2006-01-02"), Num: d.Day(), Link: pageURL("day", d),
			Today: d.Equal(midnight(now)), Outside: v.Mode == "month" && d.Month() != v.Date.Month()})
	}

	for _, o := range objs {
		ev := parseEvent(o.obj.data)
		if ev.start.IsZero() {
			continue
		}
		editURL := v.link("/~/event", url.Values{"name": {o.segs[2]}})
		// A changed occurrence is shown at its new time instead of the one the rule gives.
		versions := []eventInfo{ev}
		for _, x := range ev.overrides {
			versions[0].exdates = append(versions[0].exdates, x.recurrenceID)
			if !x.cancelled {
				versions = append(versions, x)
			}
		}
		for _, ev := range versions {
			summary := ev.summary
			if summary == "" {
				summary = "(no title)"
			}
			for _, s := range occurrences(ev, from, to) {
				e := occurrenceEnd(ev, s).In(time.Local)
				s = s.In(time.Local)
				occ := ev
				occ.start, occ.end = s, e
				clock, _ := occ.times()
				title := clock + " " + summary
				if ev.location != "" {
					title += " · " + ev.location
				}
				// Each day the occurrence touches gets its own piece.
				for d := later(midnight(s), from); d.Before(to) && (d.Before(e) || d.Equal(s)); d = d.AddDate(0, 0, 1) {
					day := &g.Days[index[d.Format("2006-01-02")]]
					item := gridItem{Summary: summary, Title: title, EditURL: editURL, Past: e.Before(now)}
					if ev.allDay {
						day.AllDay = append(day.AllDay, item)
						continue
					}
					next := d.AddDate(0, 0, 1)
					item.start, item.end = later(s, d), earlier(e, next)
					if item.start.Equal(s) {
						item.Time = s.Format("15:04")
					}
					// Short and zero-length events still need room for a line of text.
					item.end = earlier(later(item.end, item.start.Add(30*time.Minute)), next)
					item.Top = dayPercent(item.start)
					// From the duration, not the clock: the hour repeated when DST ends would go negative.
					item.Height = min(item.end.Sub(item.start).Minutes()/(24*60)*100, 100-item.Top)
					day.Timed = append(day.Timed, item)
				}
			}
		}
	}

	for i := range g.Days {
		day := &g.Days[i]
		sort.SliceStable(day.AllDay, func(a, b int) bool { return day.AllDay[a].Summary < day.AllDay[b].Summary })
		sort.SliceStable(day.Timed, func(a, b int) bool { return day.Timed[a].start.Before(day.Timed[b].start) })
		layOut(day.Timed)
		if day.Today {
			day.ShowNow, day.NowTop = true, dayPercent(now)
		}
		all := append(append([]gridItem(nil), day.AllDay...), day.Timed...)
		if len(all) > monthCellItems {
			day.Items, day.More = all[:monthCellItems-1], len(all)-(monthCellItems-1)
		} else {
			day.Items = all
		}
	}
	return g
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func dayPercent(t time.Time) float64 {
	return float64(t.Hour()*60+t.Minute()) / (24 * 60) * 100
}

// layOut puts overlapping events side by side: each takes the first lane free
// at its start, and a group of events that overlap one another shares the
// column's width between its lanes. items must be sorted by start.
func layOut(items []gridItem) {
	var group []int
	var laneEnds []time.Time
	var groupEnd time.Time
	flush := func() {
		for _, i := range group {
			items[i].Width = 100 / float64(len(laneEnds))
			items[i].Left = float64(items[i].lane) * items[i].Width
		}
		group, laneEnds = nil, nil
	}
	for i := range items {
		if len(group) > 0 && !items[i].start.Before(groupEnd) {
			flush()
		}
		lane := slices.IndexFunc(laneEnds, func(end time.Time) bool { return !end.After(items[i].start) })
		if lane < 0 {
			lane = len(laneEnds)
			laneEnds = append(laneEnds, items[i].end)
		} else {
			laneEnds[lane] = items[i].end
		}
		items[i].lane = lane
		group = append(group, i)
		if len(group) == 1 || items[i].end.After(groupEnd) {
			groupEnd = items[i].end
		}
	}
	flush()
}

// gridTitle names what the view shows, and where ‹ and › go.
func gridTitle(v uiView) (title string, prev, next time.Time) {
	if v.Mode == "day" {
		return v.Date.Format("Monday, 2 January 2006"), v.Date.AddDate(0, 0, -1), v.Date.AddDate(0, 0, 1)
	}
	if v.Mode == "week" {
		from, _ := v.span()
		last := from.AddDate(0, 0, 6)
		switch {
		case from.Year() != last.Year():
			title = from.Format("2 Jan 2006") + " – " + last.Format("2 Jan 2006")
		case from.Month() != last.Month():
			title = from.Format("2 Jan") + " – " + last.Format("2 Jan 2006")
		default:
			title = from.Format("2") + " – " + last.Format("2 Jan 2006")
		}
		return title, v.Date.AddDate(0, 0, -7), v.Date.AddDate(0, 0, 7)
	}
	first := time.Date(v.Date.Year(), v.Date.Month(), 1, 0, 0, 0, 0, time.Local)
	return first.Format("January 2006"), first.AddDate(0, -1, 0), first.AddDate(0, 1, 0)
}
