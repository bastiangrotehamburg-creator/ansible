package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// Format der history.json (Tageswerte pro Gast); wird weiterhin geschrieben und beim ersten Start importiert.

type HistoryEntry struct {
	TS       int64  `json:"t"`
	Result   string `json:"r"`
	Message  string `json:"m"`
	Duration string `json:"d"`
	Source   string `json:"s,omitempty"`
}

type HistoryGuest struct {
	Cluster string                   `json:"cluster"`
	VMID    int                      `json:"vmid"`
	Name    string                   `json:"name"`
	Days    map[string]*HistoryEntry `json:"days"`
}

type History struct {
	Version int                      `json:"version"`
	Updated string                   `json:"updated,omitempty"`
	Guests  map[string]*HistoryGuest `json:"guests"`
}

type TrendDay struct {
	Date    string `json:"date"`
	Label   string `json:"label"`
	OK      int    `json:"ok"`
	Warning int    `json:"warning"`
	Error   int    `json:"error"`
	None    int    `json:"none"`
}

func (t *TrendDay) add(result string) {
	switch result {
	case "ok":
		t.OK++
	case "warning":
		t.Warning++
	case "error":
		t.Error++
	default:
		t.None++
	}
}

func (t TrendDay) Total() int { return t.OK + t.Warning + t.Error + t.None }

var weekdays = []string{"So", "Mo", "Di", "Mi", "Do", "Fr", "Sa"}

var resultLabel = map[string]string{
	"ok": "Erfolgreich", "warning": "Mit Warnungen", "error": "Fehlgeschlagen", "none": "Keine Sicherung",
}

// loadHistory liest den gespeicherten Verlauf; fehlt die Datei oder ist sie kaputt, beginnt er leer.
func loadHistory(path string) (*History, error) {
	h := &History{Version: 1, Guests: map[string]*HistoryGuest{}}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(raw, h); err != nil {
		return &History{Version: 1, Guests: map[string]*HistoryGuest{}}, fmt.Errorf("%s: %w (Verlauf beginnt neu)", path, err)
	}
	if h.Guests == nil {
		h.Guests = map[string]*HistoryGuest{}
	}
	return h, nil
}

// add trägt ein Ereignis ein: pro Tag gilt der letzte Task-Lauf; eine Backup-Datei zählt nur
// für Tage ohne Task-Ergebnis (z. B. wenn das Task-Log gelöscht ist).
func (g *HistoryGuest) add(ev event, loc *time.Location) {
	day := time.Unix(ev.ts, 0).In(loc).Format("2006-01-02")
	if cur := g.Days[day]; cur != nil {
		curIsTask := cur.Source == "" || cur.Source == "task"
		newIsTask := ev.source == "task"
		if curIsTask && !newIsTask {
			return
		}
		if curIsTask == newIsTask && ev.ts < cur.TS {
			return
		}
	}
	g.Days[day] = &HistoryEntry{TS: ev.ts, Result: ev.result, Message: truncate(ev.message, 300),
		Duration: ev.duration, Source: ev.source}
}

func historyKey(cluster string, vmid int) string { return fmt.Sprintf("%s|%d", cluster, vmid) }

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// merge übernimmt die Ereignisse der aktuellen Abfrage. Pro Tag gilt der letzte Task-Lauf;
// eine Backup-Datei zählt nur für Tage ohne Task-Ergebnis (z. B. wenn das Task-Log gelöscht ist).
func (h *History) merge(clusters []*Cluster, loc *time.Location, retentionDays int, today time.Time) {
	for _, c := range clusters {
		for _, g := range c.Guests {
			key := historyKey(c.Name, g.VMID)
			entry := h.Guests[key]
			if entry == nil {
				entry = &HistoryGuest{Days: map[string]*HistoryEntry{}}
				h.Guests[key] = entry
			}
			if entry.Days == nil {
				entry.Days = map[string]*HistoryEntry{}
			}
			entry.Cluster, entry.VMID, entry.Name = c.Name, g.VMID, g.Name
			for _, ev := range g.events {
				entry.add(ev, loc)
			}
		}
	}
	cutoff := today.AddDate(0, 0, -retentionDays).Format("2006-01-02")
	for key, g := range h.Guests {
		for day := range g.Days {
			if day < cutoff {
				delete(g.Days, day)
			}
		}
		if len(g.Days) == 0 {
			delete(h.Guests, key)
		}
	}
}

// apply berechnet Tagesleiste und Erfolgsquote pro Gast sowie den Trend pro Cluster und gesamt.
func (h *History) apply(clusters []*Cluster, windowDays int, today time.Time) []TrendDay {
	overall := make([]TrendDay, windowDays)
	for i := range overall {
		d := today.AddDate(0, 0, i-windowDays+1)
		overall[i] = TrendDay{Date: d.Format("2006-01-02"),
			Label: fmt.Sprintf("%s %s", weekdays[d.Weekday()], d.Format("02.01."))}
	}
	for _, c := range clusters {
		trend := make([]TrendDay, windowDays)
		for i := range trend {
			trend[i] = TrendDay{Date: overall[i].Date, Label: overall[i].Label}
		}
		for _, g := range c.Guests {
			var days map[string]*HistoryEntry
			if hg := h.Guests[historyKey(c.Name, g.VMID)]; hg != nil {
				days = hg.Days
			}
			runs, good := 0, 0
			g.History = make([]HistoryCell, 0, windowDays)
			for i, col := range overall {
				e := days[col.Date]
				result := "none"
				if e != nil {
					result = e.Result
					runs++
					if result == "ok" || result == "warning" {
						good++
					}
				}
				title := col.Label + ": " + resultLabel[result]
				if e != nil && e.Message != "" && result != "ok" {
					title += " – " + e.Message
				} else if e != nil && e.Duration != "" {
					title += " (" + e.Duration + ")"
				}
				g.History = append(g.History, HistoryCell{Date: col.Date, Result: result, Title: title})
				if g.Status != "unprotected" {
					trend[i].add(result)
					overall[i].add(result)
				}
			}
			if runs > 0 {
				g.SuccessRate = fmt.Sprintf("%d/%d", good, runs)
			}
		}
		c.Trend = trend
	}
	return overall
}
