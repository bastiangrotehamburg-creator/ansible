package main

import (
	"fmt"
	"html/template"
	"math"
	"strings"
	"time"
)

var (
	labels = map[string]string{"ok": "OK", "warning": "Warnung", "error": "Fehler", "unprotected": "Nicht geschützt",
		"missing": "Nicht gelaufen", "not_scheduled": "Nicht geplant", "unknown": "Unklar", "none": "Keine Sicherung",
		"running": "Läuft"}
	icons = map[string]template.HTML{"ok": "&#10004;", "warning": "!", "error": "&#10006;", "unprotected": "&#8211;",
		"missing": "?", "not_scheduled": "&#8211;", "unknown": "&#8211;", "none": "&#8211;", "running": "&#8635;"}
)

func mustRead(name string) string {
	b, err := templateFS.ReadFile("templates/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// templateFuncs werden von Bericht, E-Mail und Weboberfläche gemeinsam genutzt.
func templateFuncs(loc *time.Location) template.FuncMap {
	css := template.CSS(mustRead("style.css"))
	js := template.JS(mustRead("script.js"))
	return template.FuncMap{
		"css":      func() template.CSS { return css },
		"js":       func() template.JS { return js },
		"label":    func(s string) string { return labels[s] },
		"icon":     func(s string) template.HTML { return icons[s] },
		"hlabel":   func(s string) string { return resultLabel[s] },
		"nlabel":   func(s string) string { return nightLabel[s] },
		"statuses": func() []string { return []string{"ok", "warning", "error", "unprotected"} },
		"results":  func() []string { return []string{"ok", "warning", "error", "none"} },
		"segments": trendSegments,
		"bytes":    fmtBytes,
		"dur":      fmtDuration,
		"lower":    strings.ToLower,
		"add":      func(a, b int) int { return a + b },
		"ts": func(ts int64) string {
			if ts == 0 {
				return ""
			}
			return time.Unix(ts, 0).In(loc).Format("02.01.2006 15:04")
		},
		"count": func(s Summary, key string) int {
			return map[string]int{"ok": s.OK, "warning": s.Warning, "error": s.Error, "unprotected": s.Unprotected}[key]
		},
		"pct": func(part, total int) string {
			if total == 0 {
				return "0"
			}
			return fmt.Sprintf("%.2f", float64(part)*100/float64(total))
		},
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
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict: ungerade Anzahl")
			}
			m := map[string]any{}
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: Schlüssel muss Text sein")
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
	}
}

var reportTemplate = template.Must(template.New("report.html").Funcs(templateFuncs(time.Local)).
	ParseFS(templateFS, "templates/report.html", "templates/partials.html"))
