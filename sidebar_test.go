package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSidebarMonths(t *testing.T) {
	ts := newTestServer(t, t.TempDir())

	page := do(t, ts, "alice", "GET", "/~/?view=week&date=2030-01-16", "").body
	months := regexp.MustCompile(`class="mini[^"]*" data-month="([0-9-]+)"`).FindAllStringSubmatch(page, -1)
	if len(months) != 12 || months[0][1] != "2029-10" || months[11][1] != "2030-09" {
		t.Fatalf("the page's sidebar has months %v, want 2029-10 to 2030-09", months)
	}
	if !strings.Contains(page, `<div class="mini current" data-month="2030-01">`) {
		t.Error("the shown month isn't marked current")
	}
	// The week of 16 January 2030 is 14–20, and its days open the week view.
	for day := 14; day <= 20; day++ {
		want := fmt.Sprintf(`<a href="/~/?date=2030-01-%02d&amp;view=week" class="shown">%d</a>`, day, day)
		if !strings.Contains(page, want) {
			t.Errorf("the sidebar lacks %s", want)
		}
	}
	if n := len(regexp.MustCompile(`class="[^"]*shown"`).FindAllString(page, -1)); n != 7 {
		t.Errorf("%d days are marked shown, want 7", n)
	}

	more := do(t, ts, "alice", "GET", "/~/months?from=2026-12&view=month&date=2027-01-05", "")
	expectStatus(t, "months", more, http.StatusOK)
	months = regexp.MustCompile(`data-month="([0-9-]+)"`).FindAllStringSubmatch(more.body, -1)
	if len(months) != monthsPerFetch || months[0][1] != "2026-12" || months[5][1] != "2027-05" {
		t.Fatalf("fetched months %v, want 2026-12 to 2027-05", months)
	}
	// The month view shows only January's days, not the weeks around it; 1 January 2027 is a Friday in week 53.
	if n := len(regexp.MustCompile(`class="[^"]*shown"`).FindAllString(more.body, -1)); n != 31 {
		t.Errorf("%d days are marked shown in the month view, want 31", n)
	}
	if !strings.Contains(more.body, `<span class="wk">53</span><span></span><span></span><span></span><span></span><a href="/~/?date=2027-01-01&amp;view=month"`) {
		t.Errorf("January 2027 doesn't start on the Friday of week 53:\n%s", more.body)
	}

	// The list has no day to open, so its days open the day view; today is marked.
	list := do(t, ts, "alice", "GET", "/~/?view=list", "").body
	want := `<a href="/~/?date=` + time.Now().Format("2006-01-02") + `&amp;view=day" class="today">`
	if !strings.Contains(list, want) || regexp.MustCompile(`class="[^"]*shown"`).MatchString(list) {
		t.Errorf("the list's sidebar lacks %s or marks days as shown", want)
	}

	for _, bad := range []string{"", "2026-13", "1800-01", "x"} {
		r := do(t, ts, "alice", "GET", "/~/months?from="+bad+"&view=week", "")
		expectStatus(t, "months from "+bad, r, http.StatusBadRequest)
		if !strings.Contains(r.body, "E-UI-MONTHS-FROM") {
			t.Errorf("months from %q: %s", bad, r.body)
		}
	}
}
