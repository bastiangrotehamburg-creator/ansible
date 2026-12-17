package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

//go:embed templates/report.html
var templateFS embed.FS

type Summary struct {
	Total         int    `json:"total"`
	OK            int    `json:"ok"`
	Warning       int    `json:"warning"`
	Error         int    `json:"error"`
	Unprotected   int    `json:"unprotected"`
	ClusterErrors int    `json:"cluster_errors"`
	State         string `json:"state"`
}

type Report struct {
	Generated   string     `json:"generated"`
	GeneratedTS int64      `json:"generated_ts"`
	MaxAgeHours int        `json:"max_age_hours"`
	Summary     Summary    `json:"summary"`
	HistoryDays int        `json:"history_days"`
	Trend       []TrendDay `json:"trend"`
	Clusters    []*Cluster `json:"clusters"`
}

func summarize(guests []*Guest, errors int) Summary {
	s := Summary{Total: len(guests), ClusterErrors: errors}
	for _, g := range guests {
		switch g.Status {
		case "ok":
			s.OK++
		case "warning":
			s.Warning++
		case "error":
			s.Error++
		case "unprotected":
			s.Unprotected++
		}
	}
	switch {
	case s.Error > 0 || errors > 0:
		s.State = "error"
	case s.Warning > 0 || s.Unprotected > 0:
		s.State = "warning"
	default:
		s.State = "ok"
	}
	return s
}

// buildReport fragt alle Cluster parallel ab und führt sie mit dem Verlauf zusammen.
func buildReport(ctx context.Context, cfg *Config, hist *History) *Report {
	now := time.Now().In(cfg.location)
	col := &collector{cfg: cfg, now: now}
	clusters := make([]*Cluster, len(cfg.Clusters))
	var wg sync.WaitGroup
	for i, cc := range cfg.Clusters {
		wg.Add(1)
		go func(i int, cc ClusterConfig) {
			defer wg.Done()
			clusters[i] = col.collect(ctx, cc)
		}(i, cc)
	}
	wg.Wait()

	hist.merge(clusters, cfg.location, cfg.HistoryRetentionDays, now)
	trend := hist.apply(clusters, cfg.HistoryDays, now)

	var all []*Guest
	errs := 0
	for _, c := range clusters {
		c.Summary = summarize(c.Guests, len(c.Errors))
		all = append(all, c.Guests...)
		errs += len(c.Errors)
	}
	hist.Updated = now.Format("02.01.2006 15:04")
	return &Report{
		Generated: now.Format("02.01.2006 15:04"), GeneratedTS: now.Unix(), MaxAgeHours: cfg.MaxAgeHours,
		Summary: summarize(all, errs), HistoryDays: cfg.HistoryDays, Trend: trend, Clusters: clusters,
	}
}

var (
	labels = map[string]string{"ok": "OK", "warning": "Warnung", "error": "Fehler", "unprotected": "Nicht geschützt"}
	icons  = map[string]template.HTML{"ok": "&#10004;", "warning": "!", "error": "&#10006;", "unprotected": "&#8211;"}
)

var reportTemplate = template.Must(template.New("report.html").Funcs(template.FuncMap{
	"label":    func(s string) string { return labels[s] },
	"icon":     func(s string) template.HTML { return icons[s] },
	"hlabel":   func(s string) string { return resultLabel[s] },
	"statuses": func() []string { return []string{"ok", "warning", "error", "unprotected"} },
	"results":  func() []string { return []string{"ok", "warning", "error", "none"} },
	"count": func(s Summary, key string) int {
		return map[string]int{"ok": s.OK, "warning": s.Warning, "error": s.Error, "unprotected": s.Unprotected}[key]
	},
	"pct": func(part, total int) string {
		if total == 0 {
			return "0"
		}
		return fmt.Sprintf("%.2f", float64(part)*100/float64(total))
	},
	"segments": trendSegments,
	"showLabel": func(trend []TrendDay, i int) bool {
		step := int(math.Ceil(float64(len(trend)) / 14))
		return (len(trend)-1-i)%step == 0
	},
	"reverse": func(t []TrendDay) []TrendDay {
		out := make([]TrendDay, len(t))
		for i := range t {
			out[len(t)-1-i] = t[i]
		}
		return out
	},
	"dayTitle": func(d TrendDay) string {
		return fmt.Sprintf("%s\nErfolgreich: %d\nMit Warnungen: %d\nFehlgeschlagen: %d\nKeine Sicherung: %d",
			d.Label, d.OK, d.Warning, d.Error, d.None)
	},
}).ParseFS(templateFS, "templates/report.html"))

type segment struct {
	Class  string
	Height string
}

// trendSegments liefert die gestapelten Abschnitte einer Tagessäule (unten -> oben).
func trendSegments(d TrendDay, trend []TrendDay) []segment {
	maxTotal := 1
	for _, t := range trend {
		if t.Total() > maxTotal {
			maxTotal = t.Total()
		}
	}
	var out []segment
	for _, s := range []struct {
		class string
		n     int
	}{{"error", d.Error}, {"warning", d.Warning}, {"ok", d.OK}, {"none", d.None}} {
		if s.n > 0 {
			out = append(out, segment{s.class, fmt.Sprintf("%.2f", float64(s.n)*100/float64(maxTotal))})
		}
	}
	return out
}

func renderHTML(r *Report) ([]byte, error) {
	var buf bytes.Buffer
	err := reportTemplate.Execute(&buf, r)
	return buf.Bytes(), err
}

// writeAtomic schreibt erst in eine temporäre Datei und benennt sie dann um,
// damit ein Webserver nie eine halb geschriebene Datei ausliefert.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type outputs struct {
	html, json, history []byte
}

func renderAll(r *Report, h *History) (*outputs, error) {
	html, err := renderHTML(r)
	if err != nil {
		return nil, fmt.Errorf("HTML: %w", err)
	}
	js, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	hist, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	return &outputs{html: html, json: append(js, '\n'), history: append(hist, '\n')}, nil
}

func writeOutputs(cfg *Config, r *Report, o *outputs) error {
	files := map[string][]byte{
		filepath.Join(cfg.OutputDir, "index.html"):  o.html,
		filepath.Join(cfg.OutputDir, "report.json"): o.json,
		cfg.HistoryFile: o.history,
	}
	if cfg.KeepHistory {
		day := time.Unix(r.GeneratedTS, 0).In(cfg.location).Format("2006-01-02")
		files[filepath.Join(cfg.OutputDir, "backup-report-"+day+".html")] = o.html
	}
	for path, data := range files {
		if err := writeAtomic(path, data); err != nil {
			return err
		}
	}
	return nil
}
