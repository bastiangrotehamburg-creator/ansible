package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------- Zeitpläne der Proxmox-Sicherungsjobs ----------------

// schedule ist eine vereinfachte Proxmox-Kalenderangabe ("mon..fri 01:00", "sat 02:00", "daily").
type schedule struct {
	days    [7]bool // nach time.Weekday
	hour    int
	minute  int
	anyTime bool // mehrere Zeitpunkte am Tag (z. B. "*/2:00") -> irgendwann am Tag
}

var (
	weekdayNames = map[string]time.Weekday{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}
	reSimpleTime = regexp.MustCompile(`^(\d{1,2}):(\d{2})(?::\d{2})?$`)
)

// jobSchedule liefert den Zeitplan eines Jobs; alte Jobs haben starttime + dow statt schedule.
func jobSchedule(j obj) string {
	if s := j.str("schedule"); s != "" {
		return s
	}
	s := j.str("starttime")
	if dow := j.str("dow"); dow != "" && s != "" {
		s = dow + " " + s
	}
	return s
}

// parseSchedule versteht die üblichen Formen. ok=false bei Angaben, die sich nicht sicher
// auswerten lassen (z. B. monatlich oder mit Datum) – dann wird die Nacht nicht bewertet.
func parseSchedule(spec string) (schedule, bool) {
	var s schedule
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "":
		return s, false
	case "daily":
		spec = "00:00"
	case "weekly":
		spec = "mon 00:00"
	case "hourly", "minutely":
		spec = "*:00"
	}
	daySet, timeSet := false, false
	for _, tok := range strings.Fields(spec) {
		switch {
		case strings.Contains(tok, ":"):
			if timeSet {
				return s, false
			}
			timeSet = true
			if m := reSimpleTime.FindStringSubmatch(tok); m != nil {
				s.hour, _ = strconv.Atoi(m[1])
				s.minute, _ = strconv.Atoi(m[2])
			} else {
				s.anyTime = true
			}
		case tok == "*-*-*":
			// jeder Tag
		case strings.ContainsAny(tok, "0123456789"):
			return s, false // Datumsangabe (monatlich o. ä.)
		default:
			if daySet {
				return s, false
			}
			daySet = true
			for _, part := range strings.Split(tok, ",") {
				from, to, isRange := strings.Cut(part, "..")
				a, okA := weekdayNames[from]
				if !okA {
					return s, false
				}
				b := a
				if isRange {
					var okB bool
					if b, okB = weekdayNames[to]; !okB {
						return s, false
					}
				}
				for d := a; ; d = (d + 1) % 7 {
					s.days[d] = true
					if d == b {
						break
					}
				}
			}
		}
	}
	if !daySet {
		for i := range s.days {
			s.days[i] = true
		}
	}
	return s, true
}

// scheduledIn: Fällt mindestens ein geplanter Lauf in [start, end)?
func (s schedule) scheduledIn(start, end time.Time) bool {
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, start.Location())
	for ; day.Before(end); day = day.AddDate(0, 0, 1) {
		if !s.days[day.Weekday()] {
			continue
		}
		if s.anyTime {
			if day.AddDate(0, 0, 1).After(start) {
				return true
			}
			continue
		}
		t := time.Date(day.Year(), day.Month(), day.Day(), s.hour, s.minute, 0, 0, day.Location())
		if !t.Before(start) && t.Before(end) {
			return true
		}
	}
	return false
}

// maxScheduleGap liefert die längste Pause zwischen zwei geplanten Läufen (über alle Zeitpläne
// zusammen, wochenweise betrachtet). ok=false, wenn ein Zeitplan nicht auswertbar ist.
func maxScheduleGap(specs []string) (time.Duration, bool) {
	const week = 7 * 24 * 60
	var runs []int // Minuten seit Sonntag 00:00
	for _, spec := range specs {
		s, ok := parseSchedule(spec)
		if !ok {
			return 0, false
		}
		for d := 0; d < 7; d++ {
			if !s.days[d] {
				continue
			}
			if s.anyTime {
				for h := 0; h < 24; h++ {
					runs = append(runs, d*1440+h*60)
				}
				continue
			}
			runs = append(runs, d*1440+s.hour*60+s.minute)
		}
	}
	if len(runs) == 0 {
		return 0, false
	}
	sort.Ints(runs)
	gap := runs[0] + week - runs[len(runs)-1] // über das Wochenende hinweg
	for i := 1; i < len(runs); i++ {
		if g := runs[i] - runs[i-1]; g > gap {
			gap = g
		}
	}
	return time.Duration(gap) * time.Minute, true
}

// ageLimit bestimmt die erlaubte Zeit seit der letzten erfolgreichen Sicherung in Stunden.
// base gilt für täglich gesicherte Gäste; bei selteneren Zeitplänen wird die längste Pause
// zwischen zwei Läufen plus derselbe Puffer (base - 24 h) erlaubt. fromSchedule meldet,
// ob die Grenze aus dem Zeitplan stammt.
func ageLimit(base int, specs []string, auto bool) (hours int, fromSchedule bool) {
	if !auto || len(specs) == 0 {
		return base, false
	}
	gap, ok := maxScheduleGap(specs)
	if !ok {
		return base, false
	}
	slack := base - 24
	if slack < 0 {
		slack = 0
	}
	h := int((gap+time.Hour-1)/time.Hour) + slack
	if h <= base {
		return base, false
	}
	return h, true
}

// ---------------- Nacht-Auswertung ----------------

// nightResult: ok | warning | error | missing (geplant, aber nicht gelaufen) |
// not_scheduled (laut Zeitplan nicht fällig) | unknown (Zeitplan nicht auswertbar, kein Lauf)
var nightLabel = map[string]string{
	"ok": "Erfolgreich", "warning": "Mit Warnungen", "error": "Fehlgeschlagen",
	"missing": "Nicht gelaufen", "not_scheduled": "Nicht geplant", "unknown": "Kein Lauf (Zeitplan unklar)",
	"running": "Läuft gerade",
}

// markRunning: Gäste, deren Sicherung gerade läuft, sind in der laufenden Nacht nicht "nicht gelaufen".
func (n *Night) markRunning(running map[string]bool) {
	if n.Complete {
		return
	}
	kept := n.Problems[:0]
	for _, p := range n.Problems {
		if p.Result == "missing" && running[historyKey(p.Cluster, p.VMID)] {
			n.Missing--
			n.Running++
			continue
		}
		kept = append(kept, p)
	}
	n.Problems = kept
	n.setState()
}

func (n *Night) setState() {
	switch {
	case n.Error+n.Missing > 0:
		n.State = "error"
	case n.Warning > 0:
		n.State = "warning"
	default:
		n.State = "ok"
	}
}

type NightGuest struct {
	Cluster string
	VMID    int
	Name    string
	Result  string
	Message string
	TS      int64
}

type Night struct {
	Label        string
	Start, End   time.Time
	Complete     bool // Fenster ist abgeschlossen
	OK           int
	Warning      int
	Error        int
	Missing      int
	NotScheduled int
	Unknown      int
	Running      int          // läuft gerade (nur für die aktuelle Nacht bekannt)
	State        string       // ok | warning | error
	Problems     []NightGuest // Fehler, nicht gelaufen, Warnungen
}

func (n Night) Expected() int { return n.OK + n.Warning + n.Error + n.Missing + n.Running }
func (n Night) Saved() int    { return n.OK + n.Warning }

// nightWindow liefert die letzte Nacht: vom gestrigen night_start bis zum heutigen night_start,
// solange dieser noch nicht erreicht ist, bis jetzt.
func nightWindow(now time.Time, startHour, startMinute int) (time.Time, time.Time) {
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), startHour, startMinute, 0, 0, now.Location())
	return todayStart.AddDate(0, 0, -1), todayStart
}

func nightLabelFor(start time.Time) string {
	end := start.AddDate(0, 0, 1)
	return fmt.Sprintf("Nacht %s %s/%s", weekdays[start.Weekday()], start.Format("02."), end.Format("02.01."))
}

// evaluateNight bewertet für jeden geschützten Gast das Ergebnis im Fenster [start, end).
func evaluateNight(guests []GuestRow, runs []RunRow, start, end, now time.Time) Night {
	n := Night{Label: nightLabelFor(start), Start: start, End: end, Complete: !now.Before(end)}
	type key struct {
		c string
		v int
	}
	best := map[key]*RunRow{}
	for i := range runs {
		r := &runs[i]
		if r.StartedAt < start.Unix() || r.StartedAt >= end.Unix() {
			continue
		}
		k := key{r.Cluster, r.VMID}
		cur := best[k]
		isTask := r.Source != "storage"
		switch {
		case cur == nil:
			best[k] = r
		case (cur.Source != "storage") != isTask:
			if isTask { // Task-Ergebnis hat Vorrang vor Backup-Datei
				best[k] = r
			}
		case r.StartedAt > cur.StartedAt:
			best[k] = r
		}
	}
	for _, g := range guests {
		if !g.Protected || g.FirstSeen > end.Unix() || g.LastSeen < start.Unix() {
			continue
		}
		ng := NightGuest{Cluster: g.Cluster, VMID: g.VMID, Name: g.Name}
		if r := best[key{g.Cluster, g.VMID}]; r != nil {
			ng.Result, ng.Message, ng.TS = r.Result, r.Message, r.StartedAt
		} else {
			// Im noch laufenden Fenster zählt nur, was bis jetzt hätte laufen sollen.
			until := end
			if now.Before(end) {
				until = now
			}
			ng.Result = "unknown"
			allKnown := len(g.Schedules) > 0
			for _, spec := range g.Schedules {
				s, ok := parseSchedule(spec)
				if !ok {
					allKnown = false
					continue
				}
				if s.scheduledIn(start, until) {
					ng.Result = "missing"
					break
				}
			}
			if ng.Result == "unknown" && allKnown {
				ng.Result = "not_scheduled"
			}
		}
		switch ng.Result {
		case "ok":
			n.OK++
		case "warning":
			n.Warning++
		case "error":
			n.Error++
		case "missing":
			n.Missing++
		case "not_scheduled":
			n.NotScheduled++
		default:
			n.Unknown++
		}
		if ng.Result == "error" || ng.Result == "missing" || ng.Result == "warning" {
			n.Problems = append(n.Problems, ng)
		}
	}
	order := map[string]int{"error": 0, "missing": 1, "warning": 2}
	sort.Slice(n.Problems, func(i, j int) bool {
		a, b := n.Problems[i], n.Problems[j]
		if order[a.Result] != order[b.Result] {
			return order[a.Result] < order[b.Result]
		}
		if a.Cluster != b.Cluster {
			return a.Cluster < b.Cluster
		}
		return a.VMID < b.VMID
	})
	n.setState()
	return n
}

// nights wertet die letzten count Nächte aus (neueste zuerst).
func (s *Store) nights(cfg *Config, now time.Time, count int, cluster string) ([]Night, error) {
	_, end := nightWindow(now, cfg.nightHour, cfg.nightMinute)
	first := end.AddDate(0, 0, -count)
	runs, err := s.runs(RunFilter{Since: first.Unix(), Until: end.Unix(), Cluster: cluster})
	if err != nil {
		return nil, err
	}
	guests, err := s.guests(cluster, 0)
	if err != nil {
		return nil, err
	}
	out := make([]Night, 0, count)
	for i := 0; i < count; i++ {
		e := end.AddDate(0, 0, -i)
		out = append(out, evaluateNight(guests, runs, e.AddDate(0, 0, -1), e, now))
	}
	return out, nil
}
