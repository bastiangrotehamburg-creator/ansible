// proxmox-backup-report: zentrale Übersicht der Proxmox-VE-Datensicherungen (OK/Warnung/Fehler)
// per API, mit Verlauf. Einmaliger Lauf (Cron) oder als Dienst mit eingebautem Webserver.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

var version = "dev"

const (
	exitOK          = 0
	exitFailure     = 1 // Konfigurations- oder Schreibfehler
	exitBackupError = 2 // Sicherung fehlgeschlagen/überfällig (nur mit fail_on_error)
)

func main() {
	configPath := flag.String("config", "config.yaml", "Konfigurationsdatei (YAML)")
	serve := flag.Bool("serve", false, "als Dienst laufen: Webserver + regelmäßige Abfrage")
	listen := flag.String("listen", ":8080", "Adresse des Webservers (mit -serve)")
	interval := flag.Duration("interval", time.Hour, "Abfrageintervall (mit -serve)")
	failOnError := flag.Bool("fail-on-error", false, "Exit-Code 2, wenn eine Sicherung fehlgeschlagen/überfällig ist")
	noMail := flag.Bool("no-mail", false, "keine E-Mail senden")
	showVersion := flag.Bool("version", false, "Version anzeigen")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	log.SetFlags(log.LstdFlags)

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Printf("Konfiguration: %v", err)
		os.Exit(exitFailure)
	}
	if *failOnError {
		cfg.FailOnError = true
	}
	if *noMail {
		cfg.Mail.Enabled = false
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *serve {
		if err := runServer(ctx, cfg, *listen, *interval); err != nil {
			log.Print(err)
			os.Exit(exitFailure)
		}
		return
	}

	r, err := runOnce(ctx, cfg, func(r *Report) bool {
		return !cfg.Mail.OnlyOnProblems || r.Summary.State != "ok"
	})
	if r != nil {
		printSummary(r)
	}
	if err != nil {
		log.Print(err)
		os.Exit(exitFailure)
	}
	if cfg.FailOnError && r.Summary.State == "error" {
		os.Exit(exitBackupError)
	}
	os.Exit(exitOK)
}

// runOnce fragt ab, schreibt Dateien und verschickt bei Bedarf die E-Mail.
func runOnce(ctx context.Context, cfg *Config, shouldMail func(*Report) bool) (*Report, error) {
	r, _, err := cycle(ctx, cfg)
	if err != nil {
		return r, err
	}
	if cfg.Mail.Enabled && len(cfg.Mail.To) > 0 && shouldMail(r) {
		html, err := renderHTML(r)
		if err == nil {
			err = sendMail(cfg.Mail, mailSubject(r.Summary), html)
		}
		if err != nil {
			return r, fmt.Errorf("E-Mail: %w", err)
		}
		log.Printf("E-Mail an %s gesendet", strings.Join(cfg.Mail.To, ", "))
	}
	return r, nil
}

func cycle(ctx context.Context, cfg *Config) (*Report, *outputs, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	hist, err := loadHistory(cfg.HistoryFile)
	if err != nil {
		log.Printf("Verlauf: %v", err)
	}
	r := buildReport(ctx, cfg, hist)
	out, err := renderAll(r, hist)
	if err != nil {
		return r, nil, err
	}
	if err := writeOutputs(cfg, r, out); err != nil {
		return r, out, fmt.Errorf("Ausgabe schreiben: %w", err)
	}
	return r, out, nil
}

func printSummary(r *Report) {
	s := r.Summary
	fmt.Printf("Gesamt: %d Gäste | OK: %d | Warnung: %d | Fehler: %d | Nicht geschützt: %d | Cluster-Probleme: %d\n",
		s.Total, s.OK, s.Warning, s.Error, s.Unprotected, s.ClusterErrors)
	for _, c := range r.Clusters {
		for _, e := range c.Errors {
			fmt.Printf("  %s: %s\n", c.Name, e)
		}
		for _, g := range c.Guests {
			if g.Status != "ok" {
				fmt.Printf("  %s / %d %s [%s] %s\n", c.Name, g.VMID, g.Name, g.Status, g.Reason)
			}
		}
	}
}

// ---------------- Server-Modus ----------------

type server struct {
	mu   sync.RWMutex
	last *Report
	out  *outputs
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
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
	mux.HandleFunc("GET /{$}", serveFile("text/html; charset=utf-8", func(o *outputs) []byte { return o.html }))
	mux.HandleFunc("GET /report.json", serveFile("application/json", func(o *outputs) []byte { return o.json }))
	mux.HandleFunc("GET /history.json", serveFile("application/json", func(o *outputs) []byte { return o.history }))
	// /health: 200 bei OK/Warnung, 503 bei Fehlern – für Uptime-Kuma, Nagios/Icinga, Zabbix …
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, req *http.Request) {
		s.mu.RLock()
		r := s.last
		s.mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		if r == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"state":"pending"}` + "\n"))
			return
		}
		if r.Summary.State == "error" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		json.NewEncoder(w).Encode(struct {
			Summary
			Generated string `json:"generated"`
		}{r.Summary, r.Generated})
	})
	return mux
}

func runServer(ctx context.Context, cfg *Config, listen string, interval time.Duration) error {
	s := &server{}
	srv := &http.Server{Addr: listen, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("Webserver auf %s, Abfrage alle %s", listen, interval)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	prevState := ""
	run := func() {
		r, out, err := cycle(ctx, cfg)
		if err != nil {
			log.Print(err)
		}
		if out != nil {
			s.mu.Lock()
			s.last, s.out = r, out
			s.mu.Unlock()
		}
		if r == nil {
			return
		}
		log.Printf("Bericht: %s – %d OK, %d Warnung, %d Fehler, %d nicht geschützt, %d Cluster-Probleme",
			r.Summary.State, r.Summary.OK, r.Summary.Warning, r.Summary.Error, r.Summary.Unprotected, r.Summary.ClusterErrors)
		// Im Dienst nur bei Statuswechsel mailen (bzw. beim Start, wenn es Probleme gibt).
		changed := r.Summary.State != prevState && (prevState != "" || r.Summary.State != "ok")
		prevState = r.Summary.State
		if cfg.Mail.Enabled && len(cfg.Mail.To) > 0 && changed {
			html, err := renderHTML(r)
			if err == nil {
				err = sendMail(cfg.Mail, mailSubject(r.Summary), html)
			}
			if err != nil {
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
		}
	}
}
