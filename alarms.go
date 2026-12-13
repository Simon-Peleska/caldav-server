package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"net/http"
	"strings"
	"time"
)

// push_devices and settings (the VAPID key) are left over from Web Push.
const alarmSchema = `
DROP TABLE IF EXISTS push_devices;
DROP TABLE IF EXISTS settings;
DROP TABLE IF EXISTS push_sent;
CREATE TABLE IF NOT EXISTS alarms_sent (
	user TEXT NOT NULL,
	cal  TEXT NOT NULL,
	name TEXT NOT NULL,
	at   INTEGER NOT NULL,
	PRIMARY KEY (user, cal, name, at)
);`

// Alarms that fell due while the server was down are still sent if they are
// at most this old; older ones would only be noise.
const alarmCatchUp = 10 * time.Minute

func (s *server) alarmLoop() {
	for range time.Tick(30 * time.Second) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		s.notifyDue(ctx, time.Now())
		cancel()
	}
}

// notifyDue posts every alarm of the messages user that fell due within
// alarmCatchUp before now to the Signal notify group, once: alarms_sent
// remembers what was sent, so a moved event alarms again.
func (s *server) notifyDue(ctx context.Context, now time.Time) {
	if s.msg == nil || s.msg.notifyGroup == "" {
		return
	}
	began := time.Now()
	user := s.msg.user

	type due struct {
		cal, name string
		at        time.Time
		ev        eventInfo
	}
	var dues []due
	rows, err := s.db.QueryContext(ctx, `SELECT cal, name, data FROM objects WHERE user = ?`, user)
	if err != nil {
		log.Printf("E-PUSH-DUE-EVENTS-QUERY reading %s's events: %v", user, err)
		return
	}
	for rows.Next() {
		var cal, name string
		var data []byte
		if err := rows.Scan(&cal, &name, &data); err != nil {
			log.Printf("E-PUSH-DUE-EVENTS-SCAN reading %s's events: %v", user, err)
			break
		}
		ev := parseEvent(data)
		for _, at := range ev.alarms() {
			if at.After(now) || !at.After(now.Add(-alarmCatchUp)) {
				continue
			}
			dues = append(dues, due{cal: cal, name: name, at: at, ev: ev})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		log.Printf("E-PUSH-DUE-EVENTS-ROWS reading %s's events: %v", user, err)
	}

	for _, d := range dues {
		// Marked before sending so a slow send can't overlap a second one;
		// forgotten again if the send fails, so the next tick retries it.
		s.mu.Lock()
		res, err := s.db.ExecContext(ctx, `INSERT INTO alarms_sent (user, cal, name, at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			user, d.cal, d.name, d.at.Unix())
		s.mu.Unlock()
		if err != nil {
			log.Printf("E-PUSH-DUE-MARK marking the alarm for %s/%s/%s: %v", user, d.cal, d.name, err)
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		log.Printf("alarm: %s/%s/%s at %s", user, d.cal, d.name, d.at.Format(time.RFC3339))
		ts, code, err := s.sendToGroup(ctx, alarmText(d.ev, now))
		if err == nil {
			log.Printf("signal: sent alarm to %q (%d)", s.msg.notifyGroup, ts)
			continue
		}
		log.Printf("%s signal: sending alarm to %q: %v", code, s.msg.notifyGroup, err)
		s.msg.signal.set(func(st *sourceStatus) { st.err, st.errAt = code+" "+err.Error(), time.Now() })
		// A lost alarm beats one repeated every tick.
		if errors.Is(err, errMaybeSent) {
			continue
		}
		// ctx may have run out by now.
		unmarkCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.mu.Lock()
		_, err = s.db.ExecContext(unmarkCtx, `DELETE FROM alarms_sent WHERE user = ? AND cal = ? AND name = ? AND at = ?`, user, d.cal, d.name, d.at.Unix())
		s.mu.Unlock()
		cancel()
		if err != nil {
			log.Printf("E-ALARM-UNMARK forgetting the failed alarm for %s/%s/%s: %v", user, d.cal, d.name, err)
		}
	}

	s.mu.Lock()
	_, err = s.db.ExecContext(ctx, `DELETE FROM alarms_sent WHERE at < ?`, now.Add(-48*time.Hour).Unix())
	s.mu.Unlock()
	if err != nil {
		log.Printf("E-PUSH-DUE-CLEANUP forgetting old alarms: %v", err)
	}
	if took := time.Since(began); took > time.Second {
		log.Printf("alarm: checking alarms took %s", took)
	}
}

func alarmText(ev eventInfo, now time.Time) string {
	label, _, _ := dayLabel(ev.start, now)
	clock, detail := ev.times()
	when := label + " · " + clock
	if detail != "" {
		when += " · " + detail
	}
	return "⏰ " + truncate(cmp.Or(ev.summary, "(no title)"), 200) + "\n" + when
}

// alarms lists when to notify about an event: its VALARM triggers, or else
// its start (9:00 on the day for all-day events). Recurrences aren't expanded.
func (ev eventInfo) alarms() []time.Time {
	if ev.start.IsZero() {
		return nil
	}
	var out []time.Time
	for _, tr := range ev.triggers {
		params := strings.ToUpper(tr.params)
		if strings.Contains(params, "VALUE=DATE-TIME") {
			if t, _, _ := parseTime(tr.value, ""); !t.IsZero() {
				out = append(out, t)
			}
			continue
		}
		d, ok := parseDuration(tr.value)
		if !ok {
			continue
		}
		if strings.Contains(params, "RELATED=END") {
			out = append(out, ev.ends().Add(d))
		} else {
			out = append(out, ev.start.Add(d))
		}
	}
	if len(out) > 0 {
		return out
	}
	if ev.allDay {
		y, m, d := ev.start.Date()
		return []time.Time{time.Date(y, m, d, 9, 0, 0, 0, ev.start.Location())}
	}
	return []time.Time{ev.start}
}

// parseDuration reads an RFC 5545 duration such as -PT15M or P1DT2H30M.
func parseDuration(s string) (time.Duration, bool) {
	sign := time.Duration(1)
	if rest, ok := strings.CutPrefix(s, "-"); ok {
		sign, s = -1, rest
	} else {
		s = strings.TrimPrefix(s, "+")
	}
	s, ok := strings.CutPrefix(s, "P")
	if !ok || s == "" {
		return 0, false
	}
	units := map[byte]time.Duration{'W': 7 * 24 * time.Hour, 'D': 24 * time.Hour, 'H': time.Hour, 'M': time.Minute, 'S': time.Second}
	var d time.Duration
	n, parts := -1, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == 'T':
		case c >= '0' && c <= '9':
			n = max(n, 0)*10 + int(c-'0')
		default:
			unit, ok := units[c]
			if !ok || n < 0 {
				return 0, false
			}
			d += time.Duration(n) * unit
			n = -1
			parts++
		}
	}
	return sign * d, n < 0 && parts > 0
}

// ── home-screen app ──────────────────────────────────────────────────────────

const manifestJSON = `{
  "name": "Calendar", "short_name": "Calendar", "id": "/~/", "start_url": "/~/", "scope": "/~/",
  "display": "standalone", "background_color": "#f6f6f4", "theme_color": "#2f6fdf",
  "icons": [{"src": "/~/icon.png", "sizes": "512x512", "type": "image/png", "purpose": "any"}]
}`

var iconPNG = func() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	fill := func(x0, y0, x1, y1 int, c color.Color) {
		draw.Draw(img, image.Rect(x0, y0, x1, y1), &image.Uniform{c}, image.Point{}, draw.Src)
	}
	blue, white := color.RGBA{0x2f, 0x6f, 0xdf, 0xff}, color.RGBA{0xff, 0xff, 0xff, 0xff}
	fill(0, 0, 512, 512, blue)
	fill(112, 128, 400, 400, white)
	fill(112, 128, 400, 192, color.RGBA{0x1d, 0x4f, 0xaf, 0xff})
	for row := range 3 {
		for col := range 4 {
			x, y := 140+col*66, 216+row*60
			fill(x, y, x+38, y+36, blue)
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}()

func serveStatic(w http.ResponseWriter, contentType, cacheControl string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	_, _ = w.Write(body)
}
