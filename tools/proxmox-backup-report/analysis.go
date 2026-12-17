package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// VMStat fasst die Sicherungen eines Gastes im Zeitraum zusammen. Gezählt wird pro Tag
// (letzter Lauf des Tages), wie in der Tagesleiste.
type VMStat struct {
	Cluster       string
	VMID          int
	Name          string
	Type          string
	Node          string
	Status        string // aktueller Status
	Protected     bool
	Days          int // Tage mit Sicherungslauf
	OK            int
	Warning       int
	Error         int
	Rate          float64 // Erfolgsquote in % (OK+Warnung / Tage mit Lauf)
	AvgDurationS  int64
	AvgSizeBytes  int64
	LastSuccessTS int64
	LastErrorTS   int64
	LastError     string
	History       []HistoryCell
}

func (v VMStat) RateText() string {
	if v.Days == 0 {
		return "–"
	}
	return fmt.Sprintf("%.0f %%", v.Rate)
}

type ClusterStat struct {
	Name    string
	VMs     int
	Days    int
	OK      int
	Warning int
	Error   int
}

func (c ClusterStat) RateText() string {
	if c.Days == 0 {
		return "–"
	}
	return fmt.Sprintf("%.1f %%", float64(c.OK+c.Warning)*100/float64(c.Days))
}

type Analysis struct {
	Days         int
	Cluster      string
	From, To     time.Time
	Total        ClusterStat
	AvgDurationS int64
	Clusters     []ClusterStat
	VMs          []VMStat
	Trend        []TrendDay
	Nights       []Night
}

func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// analyze wertet die gespeicherten Läufe der letzten days Tage aus.
func (s *Store) analyze(cfg *Config, now time.Time, days int, cluster string) (*Analysis, error) {
	from := dayStart(now).AddDate(0, 0, -(days - 1))
	runs, err := s.runs(RunFilter{Since: from.Unix(), Cluster: cluster})
	if err != nil {
		return nil, err
	}
	guests, err := s.guests(cluster, 0)
	if err != nil {
		return nil, err
	}
	a := &Analysis{Days: days, Cluster: cluster, From: from, To: now}

	// Tagesverlauf pro Gast + Rohdaten für Dauer/Größe/letzten Fehler
	hist := &History{Version: 1, Guests: map[string]*HistoryGuest{}}
	type acc struct {
		durSum, durN, sizeSum, sizeN int64
		lastOK, lastErr              int64
		lastErrMsg                   string
	}
	accs := map[string]*acc{}
	for _, r := range runs {
		key := historyKey(r.Cluster, r.VMID)
		hg := hist.Guests[key]
		if hg == nil {
			hg = &HistoryGuest{Cluster: r.Cluster, VMID: r.VMID, Days: map[string]*HistoryEntry{}}
			hist.Guests[key] = hg
		}
		hg.add(r.event(), s.loc)
		ac := accs[key]
		if ac == nil {
			ac = &acc{}
			accs[key] = ac
		}
		if r.Source == "task" && r.DurationS > 0 {
			ac.durSum += r.DurationS
			ac.durN++
		}
		if r.Source == "storage" && r.SizeBytes > 0 {
			ac.sizeSum += r.SizeBytes
			ac.sizeN++
		}
		if (r.Result == "ok" || r.Result == "warning") && r.StartedAt > ac.lastOK {
			ac.lastOK = r.StartedAt
		}
		if r.Result == "error" && r.StartedAt >= ac.lastErr {
			ac.lastErr, ac.lastErrMsg = r.StartedAt, r.Message
		}
	}

	columns := make([]TrendDay, days)
	for i := range columns {
		d := from.AddDate(0, 0, i)
		columns[i] = TrendDay{Date: d.Format("2006-01-02"), Label: fmt.Sprintf("%s %s", weekdays[d.Weekday()], d.Format("02.01."))}
	}
	a.Trend = append([]TrendDay(nil), columns...)
	clusters := map[string]*ClusterStat{}
	var durSum, durN int64
	for _, g := range guests {
		if g.LastSeen < from.Unix() {
			continue // Gast gab es im Zeitraum nicht mehr
		}
		key := historyKey(g.Cluster, g.VMID)
		v := VMStat{Cluster: g.Cluster, VMID: g.VMID, Name: g.Name, Type: g.Type, Node: g.Node, Status: g.Status,
			Protected: g.Protected}
		var days map[string]*HistoryEntry
		if hg := hist.Guests[key]; hg != nil {
			days = hg.Days
		}
		firstDay := time.Unix(g.FirstSeen, 0).In(s.loc).Format("2006-01-02")
		for i, col := range columns {
			e := days[col.Date]
			result := "none"
			if e != nil {
				result = e.Result
				v.Days++
				switch e.Result {
				case "ok":
					v.OK++
				case "warning":
					v.Warning++
				case "error":
					v.Error++
				}
			}
			// Trend nur für geschützte Gäste und erst ab dem Tag, an dem sie erfasst wurden
			if g.Protected && (e != nil || col.Date >= firstDay) {
				a.Trend[i].add(result)
			}
			if len(columns)-i <= 90 {
				v.History = append(v.History, HistoryCell{Date: col.Date, Result: result,
					Title: col.Label + ": " + resultLabel[result] + entryDetail(e, result)})
			}
		}
		if v.Days > 0 {
			v.Rate = float64(v.OK+v.Warning) * 100 / float64(v.Days)
		}
		if ac := accs[key]; ac != nil {
			if ac.durN > 0 {
				v.AvgDurationS = ac.durSum / ac.durN
				durSum += ac.durSum
				durN += ac.durN
			}
			if ac.sizeN > 0 {
				v.AvgSizeBytes = ac.sizeSum / ac.sizeN
			}
			v.LastSuccessTS, v.LastErrorTS, v.LastError = ac.lastOK, ac.lastErr, ac.lastErrMsg
		}
		a.VMs = append(a.VMs, v)

		cs := clusters[g.Cluster]
		if cs == nil {
			cs = &ClusterStat{Name: g.Cluster}
			clusters[g.Cluster] = cs
		}
		cs.VMs++
		cs.Days += v.Days
		cs.OK += v.OK
		cs.Warning += v.Warning
		cs.Error += v.Error
	}
	for _, name := range sortedKeys(clusters) {
		cs := *clusters[name]
		a.Clusters = append(a.Clusters, cs)
		a.Total.VMs += cs.VMs
		a.Total.Days += cs.Days
		a.Total.OK += cs.OK
		a.Total.Warning += cs.Warning
		a.Total.Error += cs.Error
	}
	if durN > 0 {
		a.AvgDurationS = durSum / durN
	}
	// Problemfälle zuerst: niedrigste Quote, dann meiste Fehler
	sort.SliceStable(a.VMs, func(i, j int) bool {
		x, y := a.VMs[i], a.VMs[j]
		if (x.Days == 0) != (y.Days == 0) {
			return x.Days != 0
		}
		if x.Rate != y.Rate {
			return x.Rate < y.Rate
		}
		if x.Error != y.Error {
			return x.Error > y.Error
		}
		if x.Cluster != y.Cluster {
			return x.Cluster < y.Cluster
		}
		return x.VMID < y.VMID
	})

	nightCount := days
	if nightCount > 60 {
		nightCount = 60
	}
	if a.Nights, err = s.nights(cfg, now, nightCount, cluster); err != nil {
		return nil, err
	}
	return a, nil
}

func entryDetail(e *HistoryEntry, result string) string {
	switch {
	case e == nil:
		return ""
	case e.Message != "" && result != "ok":
		return " – " + e.Message
	case e.Duration != "":
		return " (" + e.Duration + ")"
	}
	return ""
}

// ---------------- Häufigste Fehlermeldungen ----------------

type MessageCount struct {
	Message string
	Count   int
	VMs     int
	LastTS  int64
}

var reVolatile = regexp.MustCompile(`\b\d+\b|'[^']*'|"[^"]*"`)

// topMessages gruppiert Fehlermeldungen (Zahlen und Pfade in Anführungszeichen werden ignoriert).
func topMessages(runs []RunRow, limit int) []MessageCount {
	type agg struct {
		MessageCount
		vms map[string]bool
	}
	groups := map[string]*agg{}
	for _, r := range runs {
		if r.Result != "error" {
			continue
		}
		msg := strings.TrimSpace(r.Message)
		if msg == "" {
			msg = "(ohne Meldung)"
		}
		key := reVolatile.ReplaceAllString(strings.ToLower(msg), "…")
		g := groups[key]
		if g == nil {
			g = &agg{MessageCount: MessageCount{Message: msg}, vms: map[string]bool{}}
			groups[key] = g
		}
		g.Count++
		g.vms[historyKey(r.Cluster, r.VMID)] = true
		if r.StartedAt > g.LastTS {
			g.LastTS, g.Message = r.StartedAt, msg
		}
	}
	out := make([]MessageCount, 0, len(groups))
	for _, g := range groups {
		g.VMs = len(g.vms)
		out = append(out, g.MessageCount)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].LastTS > out[j].LastTS
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}
