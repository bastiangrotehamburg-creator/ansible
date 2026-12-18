package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// server hält den letzten Bericht und liefert Weboberfläche, JSON und /health aus.
type server struct {
	cfg   *Config
	store *Store
	pages map[string]*template.Template

	mu      sync.RWMutex
	last    *Report
	out     *outputs
	lastErr string

	running atomic.Bool
	trigger chan struct{}
}

var allowedDays = []int{7, 14, 30, 90, 180, 365}

func newServer(cfg *Config, store *Store) *server {
	s := &server{cfg: cfg, store: store, pages: map[string]*template.Template{}, trigger: make(chan struct{}, 1)}
	base := template.Must(template.New("layout.html").Funcs(templateFuncs(cfg.location)).
		ParseFS(templateFS, "templates/web/layout.html", "templates/partials.html"))
	for _, p := range []string{"dashboard", "analysis", "failures", "vm"} {
		s.pages[p] = template.Must(template.Must(base.Clone()).ParseFS(templateFS, "templates/web/"+p+".html"))
	}
	return s
}

// page sind die Daten jeder Seite; Data enthält den seitenspezifischen Teil.
type page struct {
	Title     string
	Active    string
	Generated string
	LastError string
	Running   bool
	Clusters  []string
	Days      int
	DaysList  []int
	Cluster   string
	Data      any
}

func (s *server) basePage(r *http.Request, title, active string) page {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := page{Title: title, Active: active, LastError: s.lastErr, Running: s.running.Load(), DaysList: allowedDays}
	if s.last != nil {
		p.Generated = s.last.Generated
	}
	p.Clusters, _ = s.store.clusterNames()
	p.Days = 30
	if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil {
		for _, a := range allowedDays {
			if d == a {
				p.Days = d
			}
		}
	}
	p.Cluster = r.URL.Query().Get("cluster")
	return p
}

func (s *server) render(w http.ResponseWriter, name string, p page) {
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		log.Printf("Seite %s: %v", name, err)
		http.Error(w, "Interner Fehler beim Erzeugen der Seite", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(buf.Bytes())
}

func (s *server) fail(w http.ResponseWriter, err error) {
	log.Print(err)
	http.Error(w, "Fehler: "+err.Error(), http.StatusInternalServerError)
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /auswertung", s.analysis)
	mux.HandleFunc("GET /fehler", s.failures)
	mux.HandleFunc("GET /vm", s.vm)
	mux.HandleFunc("GET /export.csv", s.exportCSV)
	mux.HandleFunc("POST /aktualisieren", s.refresh)
	serveFile := func(contentType string, pick func(*outputs) []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			s.mu.RLock()
			out := s.out
			s.mu.RUnlock()
			if out == nil {
				http.Error(w, "Bericht wird erstellt …", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Cache-Control", "no-store")
			w.Write(pick(out))
		}
	}
	mux.HandleFunc("GET /bericht.html", serveFile("text/html; charset=utf-8", func(o *outputs) []byte { return o.html }))
	mux.HandleFunc("GET /report.json", serveFile("application/json", func(o *outputs) []byte { return o.json }))
	mux.HandleFunc("GET /history.json", serveFile("application/json", func(o *outputs) []byte { return o.history }))

	protected := s.auth(mux)
	root := http.NewServeMux()
	root.HandleFunc("GET /health", s.health) // ohne Anmeldung, für das Monitoring
	root.Handle("/", protected)
	return securityHeaders(root)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// auth: HTTP Basic Auth, wenn web.username/password gesetzt sind.
func (s *server) auth(next http.Handler) http.Handler {
	if s.cfg.Web.Username == "" {
		return next
	}
	wantUser := sha256.Sum256([]byte(s.cfg.Web.Username))
	wantPass := sha256.Sum256([]byte(s.cfg.Web.Password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		u := sha256.Sum256([]byte(user))
		p := sha256.Sum256([]byte(pass))
		if !ok || subtle.ConstantTimeCompare(u[:], wantUser[:])&subtle.ConstantTimeCompare(p[:], wantPass[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Proxmox-Datensicherungen", charset="UTF-8"`)
			http.Error(w, "Anmeldung erforderlich", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// /health: 200 bei OK/Warnung, 503 bei Fehlern – für Uptime Kuma, Icinga, Zabbix …
func (s *server) health(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	rep := s.last
	s.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	if rep == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"state":"pending"}` + "\n"))
		return
	}
	if rep.Summary.State == "error" {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(struct {
		Summary
		Generated string `json:"generated"`
	}{rep.Summary, rep.Generated})
}

func (s *server) refresh(w http.ResponseWriter, r *http.Request) {
	// nur aus der eigenen Oberfläche (einfacher Schutz gegen fremde Formulare)
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host && origin != "https://"+r.Host {
		http.Error(w, "Ungültige Herkunft", http.StatusForbidden)
		return
	}
	select {
	case s.trigger <- struct{}{}:
	default: // läuft bereits oder ist angefordert
	}
	time.Sleep(200 * time.Millisecond) // damit die Seite "Abfrage läuft" zeigt
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------------- Seiten ----------------

type dashboardData struct {
	Report *Report
	Night  Night
	Nights []Night
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	p := s.basePage(r, "Übersicht", "dashboard")
	s.mu.RLock()
	d := dashboardData{Report: s.last}
	s.mu.RUnlock()
	nights, err := s.store.nights(s.cfg, time.Now().In(s.cfg.location), 7, "")
	if err != nil {
		s.fail(w, err)
		return
	}
	if d.Report != nil {
		running := map[string]bool{}
		for _, c := range d.Report.Clusters {
			for _, g := range c.Guests {
				if g.RunningNow {
					running[historyKey(c.Name, g.VMID)] = true
				}
			}
		}
		nights[0].markRunning(running)
	}
	d.Night, d.Nights = nights[0], nights
	p.Data = d
	s.render(w, "dashboard", p)
}

func (s *server) analysis(w http.ResponseWriter, r *http.Request) {
	p := s.basePage(r, "Auswertung", "analysis")
	a, err := s.store.analyze(s.cfg, time.Now().In(s.cfg.location), p.Days, p.Cluster)
	if err != nil {
		s.fail(w, err)
		return
	}
	p.Data = a
	s.render(w, "analysis", p)
}

type failuresData struct {
	Runs      []RunRow
	Top       []MessageCount
	Errors    int
	Warnings  int
	Truncated bool
}

func (s *server) failures(w http.ResponseWriter, r *http.Request) {
	p := s.basePage(r, "Fehler", "failures")
	since := dayStart(time.Now().In(s.cfg.location)).AddDate(0, 0, -(p.Days - 1)).Unix()
	runs, err := s.store.runs(RunFilter{Since: since, Cluster: p.Cluster, Results: []string{"error", "warning"},
		Desc: true, Limit: 2001})
	if err != nil {
		s.fail(w, err)
		return
	}
	d := failuresData{Top: topMessages(runs, 10)}
	if len(runs) > 2000 {
		runs, d.Truncated = runs[:2000], true
	}
	for _, r := range runs {
		if r.Result == "error" {
			d.Errors++
		} else {
			d.Warnings++
		}
	}
	d.Runs = runs
	p.Data = d
	s.render(w, "failures", p)
}

type vmData struct {
	Guest     GuestRow
	Stat      VMStat
	Runs      []RunRow
	Durations []durationBar
	Current   *Guest
}

type durationBar struct {
	Label  string
	Height string
	Result string
}

func (s *server) vm(w http.ResponseWriter, r *http.Request) {
	p := s.basePage(r, "VM", "")
	vmid, _ := strconv.Atoi(r.URL.Query().Get("vmid"))
	guests, err := s.store.guests(p.Cluster, vmid)
	if err != nil {
		s.fail(w, err)
		return
	}
	if p.Cluster == "" || vmid == 0 || len(guests) == 0 {
		http.NotFound(w, r)
		return
	}
	now := time.Now().In(s.cfg.location)
	a, err := s.store.analyze(s.cfg, now, p.Days, p.Cluster)
	if err != nil {
		s.fail(w, err)
		return
	}
	d := vmData{Guest: guests[0]}
	for _, v := range a.VMs {
		if v.VMID == vmid {
			d.Stat = v
		}
	}
	since := dayStart(now).AddDate(0, 0, -(p.Days - 1)).Unix()
	if d.Runs, err = s.store.runs(RunFilter{Since: since, Cluster: p.Cluster, VMID: vmid, Desc: true, Limit: 1000}); err != nil {
		s.fail(w, err)
		return
	}
	// Dauer der letzten 60 Task-Läufe (älteste links)
	var tasks []RunRow
	for _, run := range d.Runs {
		if run.Source == "task" && run.DurationS > 0 {
			tasks = append(tasks, run)
			if len(tasks) == 60 {
				break
			}
		}
	}
	var maxDur int64 = 1
	for _, t := range tasks {
		if t.DurationS > maxDur {
			maxDur = t.DurationS
		}
	}
	for i := len(tasks) - 1; i >= 0; i-- {
		t := tasks[i]
		d.Durations = append(d.Durations, durationBar{
			Label:  time.Unix(t.StartedAt, 0).In(s.cfg.location).Format("02.01. 15:04") + ": " + fmtDuration(t.DurationS),
			Height: fmt.Sprintf("%.2f", float64(t.DurationS)*100/float64(maxDur)), Result: t.Result})
	}
	s.mu.RLock()
	if s.last != nil {
		for _, c := range s.last.Clusters {
			for _, g := range c.Guests {
				if c.Name == p.Cluster && g.VMID == vmid {
					d.Current = g
				}
			}
		}
	}
	s.mu.RUnlock()
	p.Title = fmt.Sprintf("%d %s", vmid, d.Guest.Name)
	p.Data = d
	s.render(w, "vm", p)
}

func (s *server) exportCSV(w http.ResponseWriter, r *http.Request) {
	p := s.basePage(r, "", "")
	a, err := s.store.analyze(s.cfg, time.Now().In(s.cfg.location), p.Days, p.Cluster)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="proxmox-sicherungen-%dtage.csv"`, p.Days))
	w.Write([]byte("\ufeff")) // BOM, damit Excel Umlaute richtig liest
	cw := csv.NewWriter(w)
	cw.Comma = ';'
	cw.Write([]string{"Cluster", "VMID", "Name", "Typ", "Node", "Status aktuell", "Tage mit Lauf", "OK", "Warnung",
		"Fehler", "Erfolgsquote %", "Ø Dauer", "Ø Größe (Bytes)", "Letzte erfolgreiche", "Letzter Fehler", "Fehlermeldung"})
	f := templateFuncs(s.cfg.location)["ts"].(func(int64) string)
	for _, v := range a.VMs {
		rate := ""
		if v.Days > 0 {
			rate = strconv.FormatFloat(v.Rate, 'f', 1, 64)
		}
		cw.Write([]string{v.Cluster, strconv.Itoa(v.VMID), v.Name, v.Type, v.Node, labels[v.Status],
			strconv.Itoa(v.Days), strconv.Itoa(v.OK), strconv.Itoa(v.Warning), strconv.Itoa(v.Error), rate,
			fmtDuration(v.AvgDurationS), strconv.FormatInt(v.AvgSizeBytes, 10), f(v.LastSuccessTS), f(v.LastErrorTS), v.LastError})
	}
	cw.Flush()
}

// ---------------- Dienst ----------------

func runServer(ctx context.Context, cfg *Config, store *Store, listen string, interval time.Duration) error {
	s := newServer(cfg, store)
	srv := &http.Server{Addr: listen, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("Weboberfläche auf %s, Abfrage alle %s, Datenbank %s", listen, interval, cfg.Database)
		if cfg.Web.Username == "" {
			log.Printf("Hinweis: Weboberfläche ohne Anmeldung (web.username/web.password setzen)")
		}
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	prevState := ""
	run := func() {
		s.running.Store(true)
		defer s.running.Store(false)
		r, out, err := cycle(ctx, cfg, store)
		s.mu.Lock()
		if out != nil {
			s.last, s.out = r, out
		}
		s.lastErr = ""
		if err != nil {
			s.lastErr = err.Error()
		}
		s.mu.Unlock()
		if err != nil {
			log.Print(err)
		}
		if r == nil {
			return
		}
		log.Printf("Abfrage: %s – %d OK, %d Warnung, %d Fehler, %d nicht geschützt, %d Cluster-Probleme",
			r.Summary.State, r.Summary.OK, r.Summary.Warning, r.Summary.Error, r.Summary.Unprotected, r.Summary.ClusterErrors)
		for _, c := range r.Clusters {
			log.Printf("  %s: %d Task-Logs gelesen, %d aus der Datenbank übernommen", c.Name, c.logsRead, c.logsCached)
			for _, e := range c.Errors {
				log.Printf("  %s: %s", c.Name, e)
			}
		}
		// Im Dienst nur bei Statuswechsel mailen (bzw. beim Start, wenn es Probleme gibt).
		changed := r.Summary.State != prevState && (prevState != "" || r.Summary.State != "ok")
		prevState = r.Summary.State
		if cfg.Mail.Enabled && len(cfg.Mail.To) > 0 && changed {
			if err := mailReport(cfg, r); err != nil {
				log.Printf("E-Mail: %v", err)
			}
		}
	}

	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return srv.Shutdown(shutdownCtx)
		case err := <-errCh:
			return err
		case <-ticker.C:
			run()
		case <-s.trigger:
			run()
			ticker.Reset(interval)
		}
	}
}
