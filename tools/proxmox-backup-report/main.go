// proxmox-backup-report: zentrale Übersicht der Proxmox-VE-Datensicherungen (OK/Warnung/Fehler)
// per API, mit Datenbank (SQLite), Weboberfläche und Auswertungen. Einmaliger Lauf (Cron) oder
// als Dienst mit eingebautem Webserver.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

const (
	exitOK          = 0
	exitFailure     = 1 // Konfigurations-, Datenbank- oder Schreibfehler
	exitBackupError = 2 // Sicherung fehlgeschlagen/überfällig (nur mit fail_on_error)
)

func main() {
	configPath := flag.String("config", "config.yaml", "Konfigurationsdatei (YAML)")
	serve := flag.Bool("serve", false, "als Dienst laufen: Weboberfläche + regelmäßige Abfrage")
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

	store, err := openDatabase(cfg)
	if err != nil {
		log.Print(err)
		os.Exit(exitFailure)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if *serve {
		err := runServer(ctx, cfg, store, *listen, *interval)
		stop()
		store.Close()
		if err != nil {
			log.Print(err)
			os.Exit(exitFailure)
		}
		return
	}

	r, err := runOnce(ctx, cfg, store, func(r *Report) bool {
		return !cfg.Mail.OnlyOnProblems || r.Summary.State != "ok"
	})
	stop()
	store.Close()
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

// openDatabase öffnet die Datenbank; ist sie neu, wird eine vorhandene history.json übernommen.
func openDatabase(cfg *Config) (*Store, error) {
	store, isNew, err := openStore(cfg.Database, cfg.location)
	if err != nil {
		return nil, err
	}
	if isNew {
		if _, err := os.Stat(cfg.HistoryFile); err == nil {
			h, err := loadHistory(cfg.HistoryFile)
			if err != nil {
				log.Printf("Verlauf nicht übernommen: %v", err)
			} else if n, err := store.importHistory(h); err != nil {
				log.Printf("Verlauf nicht übernommen: %v", err)
			} else {
				log.Printf("%d Tageswerte aus %s in die Datenbank übernommen", n, cfg.HistoryFile)
			}
		}
	}
	return store, nil
}

// runOnce fragt ab, speichert, schreibt Dateien und verschickt bei Bedarf die E-Mail.
func runOnce(ctx context.Context, cfg *Config, store *Store, shouldMail func(*Report) bool) (*Report, error) {
	r, _, err := cycle(ctx, cfg, store)
	if err != nil {
		return r, err
	}
	if cfg.Mail.Enabled && len(cfg.Mail.To) > 0 && shouldMail(r) {
		if err := mailReport(cfg, r); err != nil {
			return r, fmt.Errorf("E-Mail: %w", err)
		}
		log.Printf("E-Mail an %s gesendet", strings.Join(cfg.Mail.To, ", "))
	}
	return r, nil
}

func mailReport(cfg *Config, r *Report) error {
	html, err := renderHTML(r)
	if err != nil {
		return err
	}
	return sendMail(cfg.Mail, mailSubject(r.Summary), html)
}

func cycle(ctx context.Context, cfg *Config, store *Store) (*Report, *outputs, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	r, hist, err := buildReport(ctx, cfg, store)
	if err != nil {
		return nil, nil, err
	}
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
		fmt.Printf("  %s: %d Task-Logs gelesen, %d aus der Datenbank übernommen\n", c.Name, c.logsRead, c.logsCached)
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
