package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ClusterConfig beschreibt einen Proxmox-VE-Cluster oder Einzelhost.
type ClusterConfig struct {
	Name           string      `yaml:"name"`
	APIURL         string      `yaml:"api_url"`
	APITokenID     string      `yaml:"api_token_id"`
	APITokenSecret string      `yaml:"api_token_secret"`
	ValidateCerts  *bool       `yaml:"validate_certs"`
	CAFile         string      `yaml:"ca_file"`
	MaxAgeHours    int         `yaml:"max_age_hours"`
	MaxAgeHoursVM  map[int]int `yaml:"max_age_hours_vm"`
	IgnoreVMIDs    []int       `yaml:"ignore_vmids"`
}

// MailConfig für den Versand des Berichts.
type MailConfig struct {
	Enabled        bool     `yaml:"enabled"`
	OnlyOnProblems bool     `yaml:"only_on_problems"`
	To             []string `yaml:"to"`
	From           string   `yaml:"from"`
	Host           string   `yaml:"host"`
	Port           int      `yaml:"port"`
	Security       string   `yaml:"security"` // starttls | try | tls | none
	Username       string   `yaml:"username"`
	Password       string   `yaml:"password"`
}

// Config ist die gesamte Konfiguration (YAML, ${VAR} wird aus der Umgebung ersetzt).
type Config struct {
	Clusters             []ClusterConfig `yaml:"clusters"`
	MaxAgeHours          int             `yaml:"max_age_hours"`
	MaxAgeFromSchedule   *bool           `yaml:"max_age_from_schedule"`
	LookbackDays         int             `yaml:"lookback_days"`
	IncludeTemplates     bool            `yaml:"include_templates"`
	IncludeStopped       *bool           `yaml:"include_stopped"`
	CheckStorage         *bool           `yaml:"check_storage"`
	TimeoutSeconds       int             `yaml:"timeout_seconds"`
	Timezone             string          `yaml:"timezone"`
	OutputDir            string          `yaml:"output_dir"`
	HistoryFile          string          `yaml:"history_file"`
	HistoryDays          int             `yaml:"history_days"`
	HistoryRetentionDays int             `yaml:"history_retention_days"`
	KeepHistory          bool            `yaml:"keep_history"`
	FailOnError          bool            `yaml:"fail_on_error"`
	Mail                 MailConfig      `yaml:"mail"`

	// Datenbank (SQLite) und Weboberfläche
	Database              string    `yaml:"database"`
	DatabaseRetentionDays int       `yaml:"database_retention_days"`
	NightStart            string    `yaml:"night_start"` // Beginn der "Nacht" für die Nacht-Prüfung, z. B. 18:00
	Web                   WebConfig `yaml:"web"`

	location               *time.Location
	nightHour, nightMinute int
}

// WebConfig: Anmeldung an der Weboberfläche (HTTP Basic Auth). Leer = ohne Anmeldung.
type WebConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv ersetzt nur ${VAR} (nicht $VAR), damit "$" in Passwörtern erhalten bleibt.
func expandEnv(s string) string {
	return envPattern.ReplaceAllStringFunc(s, func(m string) string {
		return os.Getenv(envPattern.FindStringSubmatch(m)[1])
	})
}

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	dec := yaml.NewDecoder(strings.NewReader(expandEnv(string(raw))))
	dec.KnownFields(true) // Tippfehler in Optionen nicht stillschweigend ignorieren
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, cfg.normalize()
}

func (c *Config) normalize() error {
	if len(c.Clusters) == 0 {
		return fmt.Errorf("keine Cluster konfiguriert (clusters)")
	}
	for i, cl := range c.Clusters {
		if cl.APIURL == "" || cl.APITokenID == "" || cl.APITokenSecret == "" {
			return fmt.Errorf("cluster %d (%s): api_url, api_token_id und api_token_secret sind Pflicht (bei ${VAR}: Umgebungsvariable gesetzt?)", i+1, cl.Name)
		}
		if cl.Name == "" {
			c.Clusters[i].Name = cl.APIURL
		}
	}
	setInt := func(v *int, def int) {
		if *v <= 0 {
			*v = def
		}
	}
	setInt(&c.MaxAgeHours, 26)
	setInt(&c.LookbackDays, 7)
	setInt(&c.TimeoutSeconds, 30)
	setInt(&c.HistoryDays, 14)
	setInt(&c.HistoryRetentionDays, 90)
	if c.HistoryRetentionDays < c.HistoryDays {
		c.HistoryRetentionDays = c.HistoryDays
	}
	if c.OutputDir == "" {
		c.OutputDir = "reports"
	}
	if c.HistoryFile == "" {
		c.HistoryFile = filepath.Join(c.OutputDir, "history.json")
	}
	if c.Database == "" {
		c.Database = filepath.Join(c.OutputDir, "backups.db")
	}
	setInt(&c.DatabaseRetentionDays, 730)
	if c.NightStart == "" {
		c.NightStart = "18:00"
	}
	m := reSimpleTime.FindStringSubmatch(c.NightStart)
	if m == nil {
		return fmt.Errorf("night_start: %q ist keine Uhrzeit (HH:MM)", c.NightStart)
	}
	c.nightHour, _ = strconv.Atoi(m[1])
	c.nightMinute, _ = strconv.Atoi(m[2])
	if c.nightHour > 23 || c.nightMinute > 59 {
		return fmt.Errorf("night_start: %q ist keine Uhrzeit (HH:MM)", c.NightStart)
	}
	if (c.Web.Username == "") != (c.Web.Password == "") {
		return fmt.Errorf("web: username und password nur zusammen setzen")
	}
	if c.Mail.Port == 0 {
		c.Mail.Port = 25
	}
	if c.Mail.Security == "" {
		c.Mail.Security = "try"
	}
	if c.Mail.From == "" {
		host, _ := os.Hostname()
		c.Mail.From = "proxmox-backup-report@" + host
	}
	c.location = time.Local
	if c.Timezone != "" {
		loc, err := time.LoadLocation(c.Timezone)
		if err != nil {
			return fmt.Errorf("timezone: %w", err)
		}
		c.location = loc
	}
	return nil
}
