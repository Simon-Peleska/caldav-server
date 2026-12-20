package main

// The sidebar's mini calendar: a column of small months whose days open the
// current view on that day. The page renders a year around the shown date;
// the script fetches more from GET /~/months as the column is scrolled.

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"time"
)

type miniMonth struct {
	Month   string // 2006-01, for the script to know where to continue
	Title   string
	Current bool // holds the date the page shows; the sidebar opens scrolled to it
	Weeks   []miniWeek
}

type miniWeek struct {
	Num  int       // ISO week
	Days []miniDay // Monday to Sunday
}

type miniDay struct {
	Num          int // 0: a blank before the 1st or after the last
	Link         string
	Today, Shown bool
}

const monthsPerFetch = 6

// miniMonths builds n months starting with first's. The list has no day of
// its own to open, so its days open the day view.
func miniMonths(first time.Time, n int, view uiView, now time.Time) []miniMonth {
	mode := view.Mode
	if mode == "list" {
		mode = "day"
	}
	var shownFrom, shownTo time.Time
	if view.Mode != "list" {
		shownFrom, shownTo = view.span()
	}
	today := midnight(now)
	var months []miniMonth
	for i := range n {
		start := time.Date(first.Year(), first.Month()+time.Month(i), 1, 0, 0, 0, 0, time.Local)
		end := start.AddDate(0, 1, 0)
		m := miniMonth{Month: start.Format("2006-01"), Title: start.Format("January 2006"),
			Current: start.Year() == view.Date.Year() && start.Month() == view.Date.Month()}
		for monday := mondayOf(start); monday.Before(end); monday = monday.AddDate(0, 0, 7) {
			_, num := monday.ISOWeek()
			w := miniWeek{Num: num}
			for d := range 7 {
				day := monday.AddDate(0, 0, d)
				if day.Month() != start.Month() {
					w.Days = append(w.Days, miniDay{})
					continue
				}
				// The month view's span includes the weeks around it; only its own days are shown.
				shown := !day.Before(shownFrom) && day.Before(shownTo) && (view.Mode != "month" || day.Month() == view.Date.Month())
				w.Days = append(w.Days, miniDay{Num: day.Day(), Link: pageURL(mode, day), Today: day.Equal(today), Shown: shown})
			}
			m.Weeks = append(m.Weeks, w)
		}
		months = append(months, m)
	}
	return months
}

type sideView struct {
	URL    string // where the script fetches more months, without "from"
	Months []miniMonth
}

func newSideView(view uiView, now time.Time) sideView {
	first := time.Date(view.Date.Year(), view.Date.Month()-3, 1, 0, 0, 0, 0, time.Local)
	return sideView{URL: view.link("/~/months", url.Values{}), Months: miniMonths(first, 12, view, now)}
}

// uiMonths answers the script's request for the months starting at "from".
func (s *server) uiMonths(w http.ResponseWriter, r *http.Request, view uiView) {
	first, err := time.ParseInLocation("2006-01", r.URL.Query().Get("from"), time.Local)
	if err != nil || first.Year() < 1900 || first.Year() > 2200 {
		uiError(w, http.StatusBadRequest, "E-UI-MONTHS-FROM", errors.New("the month to show is missing or out of range"))
		return
	}
	render(w, "months", miniMonths(first, monthsPerFetch, view, time.Now()))
}

var _ = template.Must(uiTemplates.Parse(`
{{define "side"}}<aside id="side" data-url="{{.URL}}" aria-label="Months">
<div class="months">{{template "months" .Months}}</div>
</aside>{{end}}

{{define "months"}}{{range .}}<div class="mini{{if .Current}} current{{end}}" data-month="{{.Month}}">
<h3>{{.Title}}</h3>
<div class="mini-grid"><span class="wk">Wk</span><span>M</span><span>T</span><span>W</span><span>T</span><span>F</span><span>S</span><span>S</span>
{{range .Weeks}}<span class="wk">{{.Num}}</span>{{range .Days}}{{if .Num}}<a href="{{.Link}}"{{if .Today}} class="today{{if .Shown}} shown{{end}}"{{else if .Shown}} class="shown"{{end}}>{{.Num}}</a>{{else}}<span></span>{{end}}{{end}}{{end}}
</div></div>
{{end}}{{end}}
`))
