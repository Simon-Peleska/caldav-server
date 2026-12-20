package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeModel stands in for the inference API: it answers each request with the
// next queued content and records the prompts it was sent.
type fakeModel struct {
	mu      sync.Mutex
	answers []string
	prompts []string
	ts      *httptest.Server
}

func (f *fakeModel) answer(content string) {
	f.mu.Lock()
	f.answers = append(f.answers, content)
	f.mu.Unlock()
}

func (f *fakeModel) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.prompts...)
}

func (f *fakeModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role, Content string
		} `json:"messages"`
		ResponseFormat struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}
	if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "bad path or token", http.StatusUnauthorized)
		return
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || req.ResponseFormat.Type != "json_schema" || req.Model != "test-model" {
		http.Error(w, fmt.Sprintf("unexpected request: %v %+v", err, req), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.prompts = append(f.prompts, req.Messages[1].Content)
	content := `{"items": []}`
	if len(f.answers) > 0 {
		content, f.answers = f.answers[0], f.answers[1:]
	}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
		"message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}}})
}

func newMsgTestServer(t *testing.T) (*server, *httptest.Server, *fakeModel) {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "caldav.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := &server{db: db}
	model := &fakeModel{}
	model.ts = httptest.NewServer(model)
	s.msg = &msgConfig{user: "alice", url: model.ts.URL + "/v1", model: "test-model", token: "test-token",
		minConfidence: 0.7, hoursFrom: 9 * time.Hour, hoursTo: 21 * time.Hour, client: model.ts.Client()}
	ts := httptest.NewServer(s)
	t.Cleanup(func() {
		ts.Close()
		model.ts.Close()
		db.Close()
	})
	// The first request creates alice's calendar.
	expectStatus(t, "page", do(t, ts, "alice", "GET", "/~/", ""), http.StatusOK)
	return s, ts, model
}

func store(t *testing.T, s *server, chat, id, sender, text string, fromMe bool) {
	t.Helper()
	m := chatMessage{Source: "signal", Chat: chat, ChatName: "Anna", ID: id, At: time.Now(), Sender: sender, FromMe: fromMe, Text: text}
	if err := s.storeMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
}

func item(kind, title, start, due string, source int, replaces string) string {
	b, _ := json.Marshal(modelItem{Kind: kind, Title: title, Start: start, Due: due, EstMinutes: 45, Confidence: 0.9, SourceMessage: source, Replaces: replaces})
	return string(b)
}

func items(list ...string) string { return `{"items": [` + strings.Join(list, ",") + `]}` }

func suggestionsIn(t *testing.T, s *server, where string, args ...any) []suggestion {
	t.Helper()
	list, err := s.loadSuggestions(context.Background(), where, args...)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func form(t *testing.T, ts *httptest.Server, path string, values url.Values) reply {
	t.Helper()
	return do(t, ts, "alice", "POST", path, values.Encode(), "Content-Type", "application/x-www-form-urlencoded")
}

func calendarObject(t *testing.T, s *server, name string) string {
	t.Helper()
	var data string
	if err := s.db.QueryRow(`SELECT data FROM objects WHERE user = 'alice' AND cal = ? AND name = ?`, uiCal, name).Scan(&data); err != nil {
		t.Fatalf("object %s: %v", name, err)
	}
	return data
}

func TestMessagesBecomeCalendarEntriesAfterApproval(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")

	store(t, s, "anna", "1", "Anna", "Zahnarzt morgen um 15 Uhr passt dir?", false)
	store(t, s, "anna", "2", "me", "ja passt, und ich schick dir noch die Fotos", true)
	store(t, s, "anna", "2", "me", "ja passt, und ich schick dir noch die Fotos", true) // re-delivered

	s.processChats(ctx, time.Now().Add(time.Minute))
	if n := len(model.calls()); n != 0 {
		t.Fatalf("a chat that isn't quiet yet was read (%d calls)", n)
	}

	model.answer(items(item("event", "Zahnarzt", tomorrow+"T15:00", "", 2, ""), item("task", "Fotos an Anna schicken", "", "", 2, "")))
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	calls := model.calls()
	if len(calls) != 1 {
		t.Fatalf("model called %d times, want 1", len(calls))
	}
	for _, want := range []string{"[1] NEW", "[2] NEW", "me (the user): ja passt", "Anna: Zahnarzt", `Chat: "Anna" on Signal`} {
		if !strings.Contains(calls[0], want) {
			t.Errorf("prompt lacks %q:\n%s", want, calls[0])
		}
	}
	if strings.Count(calls[0], "ja passt") != 1 {
		t.Errorf("re-delivered message is in the prompt twice:\n%s", calls[0])
	}

	open := suggestionsIn(t, s, `state = 'open' ORDER BY created, uid`)
	if len(open) != 2 {
		t.Fatalf("%d open suggestions, want 2: %+v", len(open), open)
	}
	if open[0].UID == open[1].UID {
		t.Fatalf("two items from one message share uid %s", open[0].UID)
	}

	// Not in the calendar yet, but on the page.
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM objects WHERE user = 'alice'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d calendar objects before approval", n)
	}
	page := do(t, ts, "alice", "GET", "/~/?view=list", "")
	for _, want := range []string{"Suggested from your messages", "Zahnarzt", "Fotos an Anna schicken", "Signal · Anna", "Task, about 45 min"} {
		if !strings.Contains(page.body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(do(t, ts, "bob", "GET", "/~/", "").body, "Zahnarzt") {
		t.Error("another user sees alice's suggestions")
	}

	// Nothing new: the chat isn't read again.
	s.processChats(ctx, time.Now().Add(10*time.Minute))
	if n := len(model.calls()); n != 1 {
		t.Fatalf("model called %d times after nothing new, want 1", n)
	}

	var event, task suggestion
	for _, sg := range open {
		if sg.Kind == "event" {
			event = sg
		} else {
			task = sg
		}
	}
	// The user moves the appointment before approving.
	r := do(t, ts, "alice", "POST", "/~/suggestions/approve", url.Values{"uid": {event.UID}, "summary": {"Zahnarzt Dr. Weber"}, "date": {tomorrow}, "start": {"15:30"}, "end": {"16:15"}}.Encode(),
		"Content-Type", "application/x-www-form-urlencoded", "HX-Current-URL", ts.URL+"/~/?view=list")
	expectStatus(t, "approve event", r, http.StatusOK)
	if !strings.Contains(r.body, `id="events"`) || !strings.Contains(r.body, "Zahnarzt Dr. Weber") {
		t.Errorf("approve doesn't refresh the event list:\n%s", r.body)
	}
	data := calendarObject(t, s, event.UID+".ics")
	for _, want := range []string{"UID:" + event.UID, "DTSTART:" + strings.ReplaceAll(tomorrow, "-", "") + "T153000", "SUMMARY:Zahnarzt Dr. Weber", "DESCRIPTION:Suggested from Signal (Anna)"} {
		if !strings.Contains(data, want) {
			t.Errorf("event lacks %q:\n%s", want, data)
		}
	}
	if strings.Contains(data, "X-COACH-FLEXIBLE") {
		t.Error("an appointment is marked flexible")
	}

	day := time.Now().AddDate(0, 0, 2).Format("2006-01-02")
	// Approved from the week view: the refreshed section stays a week.
	r = do(t, ts, "alice", "POST", "/~/suggestions/approve", url.Values{"uid": {task.UID}, "summary": {task.Title}, "date": {day}, "start": {"10:00"}, "end": {"10:45"}}.Encode(),
		"Content-Type", "application/x-www-form-urlencoded", "HX-Current-URL", ts.URL+"/~/?view=week&date="+day)
	expectStatus(t, "approve task", r, http.StatusOK)
	if !strings.Contains(r.body, `<div class="week" style="--days:7">`) || !strings.Contains(r.body, task.Title) {
		t.Errorf("approving from the week view doesn't answer with the week:\n%s", r.body)
	}
	if data := calendarObject(t, s, task.UID+".ics"); !strings.Contains(data, "X-COACH-FLEXIBLE:TRUE") {
		t.Errorf("task isn't marked flexible:\n%s", data)
	}

	approved := suggestionsIn(t, s, `state = 'approved'`)
	if len(approved) != 2 || approved[0].Quote != "" {
		t.Errorf("approved suggestions should keep no message text: %+v", approved)
	}
	r = form(t, ts, "/~/suggestions/approve", url.Values{"uid": {task.UID}, "summary": {"again"}, "date": {day}})
	expectStatus(t, "approving twice", r, http.StatusNotFound)
	if !strings.Contains(r.body, "E-MSG-UI-APPROVE-GONE") {
		t.Errorf("no error code: %s", r.body)
	}
}

func TestMessageSuggestionsCanBeRejected(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	store(t, s, "anna", "1", "Anna", "Kino morgen 20 Uhr?", false)
	model.answer(items(item("event", "Kino", tomorrow+"T20:00", "", 1, "")))
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	open := suggestionsIn(t, s, `state = 'open'`)
	if len(open) != 1 {
		t.Fatalf("%d open suggestions, want 1", len(open))
	}

	poll := do(t, ts, "alice", "GET", "/~/?view=list", "")
	version := strings.Split(strings.Split(poll.body, `/~/suggestions?v=`)[1], `"`)[0]
	expectStatus(t, "unchanged poll", do(t, ts, "alice", "GET", "/~/suggestions?v="+version, ""), http.StatusNoContent)

	r := form(t, ts, "/~/suggestions/reject?uid="+open[0].UID, url.Values{})
	expectStatus(t, "reject", r, http.StatusOK)
	if strings.Contains(r.body, "Kino") {
		t.Errorf("rejected suggestion still listed:\n%s", r.body)
	}
	rejected := suggestionsIn(t, s, `state = 'rejected'`)
	if len(rejected) != 1 || rejected[0].Quote != "" {
		t.Errorf("rejected suggestion: %+v", rejected)
	}
	expectStatus(t, "poll after reject", do(t, ts, "alice", "GET", "/~/suggestions?v="+version, ""), http.StatusOK)
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM objects WHERE user = 'alice'`).Scan(&n)
	if n != 0 {
		t.Errorf("%d calendar objects after a rejection", n)
	}
}

func TestMessageChangesUpdateSuggestions(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	now := time.Now()

	store(t, s, "anna", "1", "Anna", "Treffen morgen 15 Uhr?", false)
	model.answer(items(item("event", "Treffen mit Anna", tomorrow+"T15:00", "", 1, "")))
	s.processChats(ctx, now.Add(3*time.Minute))
	first := suggestionsIn(t, s, `state = 'open'`)[0]

	// Changed while still open: the same suggestion changes.
	store(t, s, "anna", "2", "Anna", "doch lieber 16 Uhr", false)
	model.answer(items(item("event", "Treffen mit Anna", tomorrow+"T16:00", "", 2, first.UID)))
	s.processChats(ctx, now.Add(6*time.Minute))
	if prompt := model.calls()[1]; !strings.Contains(prompt, "id "+first.UID) || !strings.Contains(prompt, "[2] NEW") || strings.Contains(prompt, "[1] NEW") {
		t.Errorf("second prompt should list the earlier suggestion and mark only message 2 new:\n%s", prompt)
	}
	open := suggestionsIn(t, s, `state = 'open'`)
	if len(open) != 1 || open[0].UID != first.UID || open[0].Start != tomorrow+"T16:00" {
		t.Fatalf("open suggestion wasn't updated in place: %+v", open)
	}

	expectStatus(t, "approve", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {first.UID}, "summary": {"Treffen mit Anna"}, "date": {tomorrow}, "start": {"16:00"}}), http.StatusOK)

	// Changed after approval: a new suggestion that moves the entry.
	store(t, s, "anna", "3", "Anna", "sorry, 17 Uhr?", false)
	model.answer(items(item("event", "Treffen mit Anna", tomorrow+"T17:00", "", 3, first.UID)))
	s.processChats(ctx, now.Add(9*time.Minute))
	open = suggestionsIn(t, s, `state = 'open'`)
	if len(open) != 1 || open[0].Replaces != first.UID {
		t.Fatalf("want one suggestion replacing %s: %+v", first.UID, open)
	}
	if page := do(t, ts, "alice", "GET", "/~/", ""); !strings.Contains(page.body, "Change:") {
		t.Error("the move isn't shown as a change")
	}
	expectStatus(t, "approve move", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {open[0].UID}, "summary": {"Treffen mit Anna"}, "date": {tomorrow}, "start": {"17:00"}}), http.StatusOK)

	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM objects WHERE user = 'alice'`).Scan(&n)
	if n != 1 {
		t.Errorf("%d calendar objects, want the one entry moved", n)
	}
	if data := calendarObject(t, s, first.UID+".ics"); !strings.Contains(data, "T170000") {
		t.Errorf("entry wasn't moved:\n%s", data)
	}
	if replaced := suggestionsIn(t, s, `state = 'replaced'`); len(replaced) != 1 || replaced[0].UID != first.UID {
		t.Errorf("old suggestion should be marked replaced: %+v", replaced)
	}
}

func TestMessageItemsAreChecked(t *testing.T) {
	s, _, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	store(t, s, "anna", "1", "Anna", "old", false)
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	store(t, s, "anna", "2", "Anna", "new", false)

	low := item("event", "Low confidence", tomorrow+"T10:00", "", 2, "")
	low = strings.Replace(low, `"confidence":0.9`, `"confidence":0.3`, 1)
	model.answer(items(
		item("event", "From an old message", tomorrow+"T10:00", "", 1, ""),
		item("event", "Invented message", tomorrow+"T10:00", "", 7, ""),
		low,
		item("event", "Past", yesterday+"T10:00", "", 2, ""),
		item("event", "No time", "next week", "", 2, ""),
		item("meeting", "Bad kind", tomorrow+"T10:00", "", 2, ""),
		item("event", "   ", tomorrow+"T10:00", "", 2, ""),
		item("task", "Overdue", "", yesterday, 2, ""),
		item("event", "Unknown replaces", tomorrow, "", 2, "nonexistent"),
	))
	s.processChats(ctx, time.Now().Add(6*time.Minute))
	open := suggestionsIn(t, s, `state = 'open'`)
	if len(open) != 1 || open[0].Title != "Unknown replaces" || open[0].Replaces != "" || open[0].Start != tomorrow {
		t.Fatalf("want only the all-day event, without its bogus replaces: %+v", open)
	}
}

func TestEventsAlreadyInTheCalendarAreNotSuggested(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	tomorrow := time.Now().AddDate(0, 0, 1)
	at := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 15, 0, 0, 0, time.Local)
	putTimed(t, ts, "mosaic", "MOSAIC Großgruppentreffen", at, at.Add(150*time.Minute))
	day := at.Format("2006-01-02")

	store(t, s, "anna", "1", "Anna", "Erinnerung: Großgruppentreffen morgen 15 Uhr, und Kino um 20 Uhr?", false)
	model.answer(items(
		item("event", "Mosaic großgruppentreffen", day+"T15:00", "", 1, ""),
		item("event", "Großgruppentreffen", day+"T16:00", "", 1, ""),
		item("event", "Kino", day+"T20:00", "", 1, ""),
	))
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	var titles []string
	for _, sg := range suggestionsIn(t, s, `state = 'open' ORDER BY starts`) {
		titles = append(titles, sg.Title)
	}
	if strings.Join(titles, ", ") != "Großgruppentreffen, Kino" {
		t.Fatalf("open suggestions %q, want only the moved one and Kino", titles)
	}

	// The model "moves" an approved entry to where it already is.
	kino := suggestionsIn(t, s, `title = 'Kino'`)[0]
	expectStatus(t, "approve", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {kino.UID}, "summary": {"Kino"}, "date": {day}, "start": {"20:00"}}), http.StatusOK)
	store(t, s, "anna", "2", "Anna", "nicht vergessen, Kino um 20 Uhr!", false)
	model.answer(items(item("event", "Kino", day+"T20:00", "", 2, kino.UID)))
	s.processChats(context.Background(), time.Now().Add(6*time.Minute))
	if open := suggestionsIn(t, s, `state = 'open' AND title = 'Kino'`); len(open) != 0 {
		t.Fatalf("an approved entry was suggested again unchanged: %+v", open)
	}
}

func TestBrokenModelAnswersAreRetriedThenSkipped(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	now := time.Now()
	store(t, s, "anna", "1", "Anna", "Treffen morgen?", false)

	model.answer("Sure! Here are the items: none")
	s.processChats(ctx, now.Add(3*time.Minute))
	s.processChats(ctx, now.Add(4*time.Minute)) // still waiting to retry
	if n := len(model.calls()); n != 1 {
		t.Fatalf("model called %d times before the retry is due, want 1", n)
	}
	if page := do(t, ts, "alice", "GET", "/~/", ""); !strings.Contains(page.body, "E-MSG-LLM-JSON") {
		t.Error("the failure isn't shown on the page")
	}

	model.answer("```json\n{\"items\": \"no\"}\n```")
	s.processChats(ctx, now.Add(9*time.Minute))
	model.answer("{")
	s.processChats(ctx, now.Add(20*time.Minute))
	if n := len(model.calls()); n != 3 {
		t.Fatalf("model called %d times, want 3", n)
	}
	s.processChats(ctx, now.Add(time.Hour))
	if n := len(model.calls()); n != 3 {
		t.Fatalf("chat read again after giving up (%d calls)", n)
	}
	if page := do(t, ts, "alice", "GET", "/~/", ""); !strings.Contains(page.body, "gave up on these messages") {
		t.Error("giving up isn't shown on the page")
	}

	// A fenced, valid answer is fine, and success clears the error.
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	store(t, s, "anna", "2", "Anna", "Treffen morgen 12 Uhr", false)
	model.answer("```json\n" + items(item("event", "Treffen", tomorrow+"T12:00", "", 2, "")) + "\n```")
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	if open := suggestionsIn(t, s, `state = 'open'`); len(open) != 1 {
		t.Fatalf("%d open suggestions after a fenced answer, want 1", len(open))
	}
	if page := do(t, ts, "alice", "GET", "/~/", ""); strings.Contains(page.body, "E-MSG-LLM") {
		t.Error("the old error is still shown after a success")
	}
}

func TestOldMessagesAndSuggestionsAreRemoved(t *testing.T) {
	s, _, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	store(t, s, "anna", "1", "Anna", "Kino morgen 20 Uhr?", false)
	model.answer(items(item("event", "Kino", tomorrow+"T20:00", "", 1, "")))
	s.processChats(ctx, time.Now().Add(3*time.Minute))

	s.processChats(ctx, time.Now().Add(8*24*time.Hour))
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM chat_messages`).Scan(&n)
	if n != 0 {
		t.Errorf("%d messages kept after 8 days", n)
	}
	expired := suggestionsIn(t, s, `state = 'expired'`)
	if len(expired) != 1 || expired[0].Quote != "" {
		t.Errorf("past suggestion not expired: %+v", expired)
	}
}

func TestPlaceTask(t *testing.T) {
	at := func(s string) time.Time {
		t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
		if err != nil {
			panic(err)
		}
		return t
	}
	hour := time.Hour
	cases := []struct {
		name       string
		busy       []interval
		now, due   string
		dueHasTime bool
		est        time.Duration
		want       string
		fits       bool
	}{
		{"now, rounded up", nil, "2026-03-02 10:07", "", false, hour, "2026-03-02 10:15", true},
		{"before task hours", nil, "2026-03-02 06:00", "", false, hour, "2026-03-02 09:00", true},
		{"after task hours", nil, "2026-03-02 20:30", "", false, hour, "2026-03-03 09:00", true},
		{"after a busy block", []interval{{at("2026-03-02 10:00"), at("2026-03-02 11:20")}}, "2026-03-02 10:00", "", false, hour, "2026-03-02 11:30", true},
		{"gap too small", []interval{{at("2026-03-02 09:00"), at("2026-03-02 10:00")}, {at("2026-03-02 10:30"), at("2026-03-02 12:00")}}, "2026-03-02 08:00", "", false, hour, "2026-03-02 12:00", true},
		{"gap just fits", []interval{{at("2026-03-02 09:00"), at("2026-03-02 10:00")}, {at("2026-03-02 11:00"), at("2026-03-02 12:00")}}, "2026-03-02 08:00", "", false, hour, "2026-03-02 10:00", true},
		{"day full, next day", []interval{{at("2026-03-02 09:00"), at("2026-03-02 21:00")}}, "2026-03-02 08:00", "", false, hour, "2026-03-03 09:00", true},
		{"no room before deadline", []interval{{at("2026-03-02 09:00"), at("2026-03-03 21:00")}}, "2026-03-02 08:00", "2026-03-03 00:00", false, hour, "2026-03-03 20:00", false},
		{"deadline with time", []interval{{at("2026-03-02 09:00"), at("2026-03-02 21:00")}}, "2026-03-02 08:00", "2026-03-02 14:00", true, hour, "2026-03-02 13:00", false},
		{"deadline with time fits", nil, "2026-03-02 08:00", "2026-03-02 14:00", true, hour, "2026-03-02 09:00", true},
		{"due today, already too late", nil, "2026-03-02 22:10", "2026-03-02 00:00", false, hour, "2026-03-02 22:15", false},
	}
	for _, c := range cases {
		var due time.Time
		if c.due != "" {
			due = at(c.due)
		}
		got, fits := placeTask(c.busy, at(c.now), due, c.dueHasTime, c.est, 9*hour, 21*hour)
		if got.Format("2006-01-02 15:04") != c.want || fits != c.fits {
			t.Errorf("%s: got %s fits=%v, want %s fits=%v", c.name, got.Format("2006-01-02 15:04"), fits, c.want, c.fits)
		}
	}
}

func TestOpenTasksDontShareASlot(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	store(t, s, "anna", "1", "Anna", "kannst du die Bohrmaschine zurückbringen und den Kuchen backen?", false)
	model.answer(items(item("task", "Bohrmaschine zurückbringen", "", "", 1, ""), item("task", "Kuchen backen", "", "", 1, "")))
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	page := do(t, ts, "alice", "GET", "/~/", "").body
	starts := strings.Split(page, `name="start" type="time" value="`)
	if len(starts) != 3 { // the add form's start has no value attribute
		t.Fatalf("want two suggestion forms with a start:\n%s", page)
	}
	a, b := strings.Split(starts[1], `"`)[0], strings.Split(starts[2], `"`)[0]
	if a == "" || a == b {
		t.Errorf("both tasks proposed at %q / %q", a, b)
	}
}

func TestMoveAndNewItemFromOneMessageAreBothKept(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	now := time.Now()
	store(t, s, "anna", "1", "Anna", "Zahnarzt morgen 15 Uhr", false)
	model.answer(items(item("event", "Zahnarzt", tomorrow+"T15:00", "", 1, "")))
	s.processChats(ctx, now.Add(3*time.Minute))
	first := suggestionsIn(t, s, `state = 'open'`)[0]
	expectStatus(t, "approve", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {first.UID}, "summary": {"Zahnarzt"}, "date": {tomorrow}, "start": {"15:00"}}), http.StatusOK)

	// The new task comes first, then the move, both from message 2.
	store(t, s, "anna", "2", "Anna", "Zahnarzt doch 16 Uhr, und schick mir die Fotos", false)
	model.answer(items(item("task", "Fotos schicken", "", "", 2, ""), item("event", "Zahnarzt", tomorrow+"T16:00", "", 2, first.UID)))
	s.processChats(ctx, now.Add(6*time.Minute))
	open := suggestionsIn(t, s, `state = 'open'`)
	if len(open) != 2 {
		t.Fatalf("want the task and the move: %+v", open)
	}
}

func TestApprovingAMoveKeepsTheUsersEdits(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	now := time.Now()
	store(t, s, "anna", "1", "Anna", "Zahnarzt morgen 15 Uhr", false)
	model.answer(items(item("event", "Zahnarzt", tomorrow+"T15:00", "", 1, "")))
	s.processChats(ctx, now.Add(3*time.Minute))
	first := suggestionsIn(t, s, `state = 'open'`)[0]
	expectStatus(t, "approve", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {first.UID}, "summary": {"Zahnarzt"}, "date": {tomorrow}, "start": {"15:00"}}), http.StatusOK)

	// The user adds an alarm and a note in their calendar app.
	path := "/alice/calendar/" + first.UID + ".ics"
	edited := strings.Replace(calendarObject(t, s, first.UID+".ics"), "END:VEVENT",
		"LOCATION:Praxis Weber\r\nBEGIN:VALARM\r\nTRIGGER:-PT1H\r\nACTION:DISPLAY\r\nDESCRIPTION:Zahnarzt\r\nEND:VALARM\r\nEND:VEVENT", 1)
	expectStatus(t, "edit over CalDAV", do(t, ts, "alice", "PUT", path, edited, "Content-Type", "text/calendar"), http.StatusNoContent)

	store(t, s, "anna", "2", "Anna", "doch 17 Uhr", false)
	model.answer(items(item("event", "Zahnarzt", tomorrow+"T17:00", "", 2, first.UID)))
	s.processChats(ctx, now.Add(6*time.Minute))
	move := suggestionsIn(t, s, `state = 'open'`)[0]
	if page := do(t, ts, "alice", "GET", "/~/", "").body; !strings.Contains(page, "Moves “Zahnarzt” from") {
		t.Errorf("the card doesn't say what the change moves:\n%s", page)
	}
	expectStatus(t, "approve move", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {move.UID}, "summary": {"Zahnarzt"}, "date": {tomorrow}, "start": {"17:00"}}), http.StatusOK)
	data := calendarObject(t, s, first.UID+".ics")
	for _, want := range []string{"T170000", "LOCATION:Praxis Weber", "TRIGGER:-PT1H", "UID:" + first.UID} {
		if !strings.Contains(data, want) {
			t.Errorf("moved entry lacks %q:\n%s", want, data)
		}
	}
	if strings.Contains(data, "X-COACH-FLEXIBLE") {
		t.Error("a moved appointment became flexible")
	}
	if retimed := string(retimeEvent([]byte(data), "DTSTART:20300101T100000", "DTEND:20300101T110000", "x", true)); strings.Count(retimed, "X-COACH-FLEXIBLE:TRUE") != 1 {
		t.Errorf("a task's entry should be flexible once:\n%s", retimed)
	}
	if strings.Count(data, "DTSTART") != 1 || strings.Contains(data, "T150000") {
		t.Errorf("old time left in the entry:\n%s", data)
	}
}

func TestADeletedEntryIsNotMovedBack(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	now := time.Now()
	store(t, s, "anna", "1", "Anna", "Zahnarzt morgen 15 Uhr", false)
	model.answer(items(item("event", "Zahnarzt", tomorrow+"T15:00", "", 1, "")))
	s.processChats(ctx, now.Add(3*time.Minute))
	first := suggestionsIn(t, s, `state = 'open'`)[0]
	expectStatus(t, "approve", form(t, ts, "/~/suggestions/approve", url.Values{"uid": {first.UID}, "summary": {"Zahnarzt"}, "date": {tomorrow}, "start": {"15:00"}}), http.StatusOK)
	expectStatus(t, "delete", do(t, ts, "alice", "DELETE", "/alice/calendar/"+first.UID+".ics", ""), http.StatusNoContent)

	store(t, s, "anna", "2", "Anna", "doch 17 Uhr", false)
	model.answer(items(item("event", "Zahnarzt", tomorrow+"T17:00", "", 2, first.UID)))
	s.processChats(ctx, now.Add(6*time.Minute))
	if prompt := model.calls()[1]; strings.Contains(prompt, first.UID) {
		t.Errorf("the model was told about a deleted entry:\n%s", prompt)
	}
	if deleted := suggestionsIn(t, s, `state = 'deleted'`); len(deleted) != 1 {
		t.Errorf("deleted entry's suggestion not marked: %+v", deleted)
	}
	if open := suggestionsIn(t, s, `state = 'open'`); len(open) != 1 || open[0].Replaces != "" {
		t.Errorf("want a plain new suggestion, not a move: %+v", open)
	}
}

func TestMessageTextGoesAfterAWeek(t *testing.T) {
	s, ts, model := newMsgTestServer(t)
	ctx := context.Background()
	store(t, s, "anna", "1", "Anna", "schick mir mal die Fotos", false)
	model.answer(items(item("task", "Fotos schicken", "", "", 1, "")))
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	store(t, s, "bob", "1", "Bob", "secret plans", false)
	model.answer(`not json: "secret plans"`)
	s.processChats(ctx, time.Now().Add(3*time.Minute))
	model.answer(`not json: "secret plans"`)
	s.processChats(ctx, time.Now().Add(9*time.Minute))
	model.answer(`not json: "secret plans"`)
	s.processChats(ctx, time.Now().Add(20*time.Minute)) // gives up; only cleanup can clear the error now

	s.processChats(ctx, time.Now().Add(8*24*time.Hour))
	open := suggestionsIn(t, s, `state = 'open'`)
	if len(open) != 1 || open[0].Quote != "" {
		t.Errorf("an open task without a deadline keeps its message text: %+v", open)
	}
	var errs int
	_ = s.db.QueryRow(`SELECT count(*) FROM chat_state WHERE error != ''`).Scan(&errs)
	if errs != 0 {
		t.Errorf("%d errors (which may quote the model) kept after a week", errs)
	}
	if page := do(t, ts, "alice", "GET", "/~/", "").body; strings.Contains(page, "secret plans") || strings.Contains(page, "schick mir") {
		t.Error("old message text still on the page")
	}
}

func TestModelAPIErrorsAreShown(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	s.msg.token = "wrong"
	store(t, s, "anna", "1", "Anna", "hi", false)
	s.processChats(context.Background(), time.Now().Add(3*time.Minute))
	if page := do(t, ts, "alice", "GET", "/~/", "").body; !strings.Contains(page, "E-MSG-LLM-HTTP") || !strings.Contains(page, "401") {
		t.Errorf("HTTP error not shown:\n%s", page)
	}

	s.msg.url = "http://127.0.0.1:1/v1"
	s.processChats(context.Background(), time.Now().Add(time.Hour))
	if page := do(t, ts, "alice", "GET", "/~/", "").body; !strings.Contains(page, "E-MSG-LLM-UNREACHABLE") {
		t.Errorf("unreachable API not shown:\n%s", page)
	}
}

func TestSourceStatusShowsOnlyCurrentProblems(t *testing.T) {
	s, ts, _ := newMsgTestServer(t)
	s.msg.signal = &sourceStatus{name: "Signal", since: time.Now()}
	page := func() string { return do(t, ts, "alice", "GET", "/~/", "").body }
	if p := page(); strings.Contains(p, "Signal:") {
		t.Fatalf("a source that hasn't tried to connect yet is shown:\n%s", p)
	}

	s.msg.signal.failed("E-SIGNAL-CONNECT", errors.New("signal-cli is not reachable"))
	if p := page(); !strings.Contains(p, `msg-status msg-error">Signal: not connected since`) {
		t.Fatalf("a down source isn't shown as an error:\n%s", p)
	}

	s.msg.signal.ok()
	if p := page(); strings.Contains(p, "Signal:") {
		t.Fatalf("an error from before the reconnect is still shown:\n%s", p)
	}

	s.msg.signal.set(func(st *sourceStatus) { st.err, st.errAt = "E-SIGNAL-STORE disk full", time.Now() })
	if p := page(); !strings.Contains(p, `<p class="msg-status">Signal: connected since`) || !strings.Contains(p, "E-SIGNAL-STORE disk full") {
		t.Fatalf("an error while connected isn't shown:\n%s", p)
	}
}
