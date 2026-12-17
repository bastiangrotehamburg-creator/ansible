package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // reines Go, keine C-Abhängigkeit
)

// Store speichert alle Sicherungsläufe, Backup-Dateien und Prüfungen dauerhaft in SQLite.
type Store struct {
	db  *sql.DB
	loc *time.Location
}

const schema = `
CREATE TABLE IF NOT EXISTS runs (
	id           INTEGER PRIMARY KEY,
	cluster      TEXT    NOT NULL,
	vmid         INTEGER NOT NULL,
	started_at   INTEGER NOT NULL,
	result       TEXT    NOT NULL,   -- ok | warning | error
	message      TEXT    NOT NULL DEFAULT '',
	duration_s   INTEGER NOT NULL DEFAULT 0,
	size_bytes   INTEGER NOT NULL DEFAULT 0,
	source       TEXT    NOT NULL,   -- task | storage | import
	ref          TEXT    NOT NULL,   -- UPID bzw. volid
	storage      TEXT    NOT NULL DEFAULT '',
	verification TEXT    NOT NULL DEFAULT '',
	UNIQUE (cluster, vmid, source, ref)
);
CREATE INDEX IF NOT EXISTS runs_vm   ON runs (cluster, vmid, started_at);
CREATE INDEX IF NOT EXISTS runs_time ON runs (started_at);

CREATE TABLE IF NOT EXISTS guests (
	cluster      TEXT    NOT NULL,
	vmid         INTEGER NOT NULL,
	name         TEXT    NOT NULL DEFAULT '',
	type         TEXT    NOT NULL DEFAULT '',
	node         TEXT    NOT NULL DEFAULT '',
	status       TEXT    NOT NULL DEFAULT '',
	reason       TEXT    NOT NULL DEFAULT '',
	protected    INTEGER NOT NULL DEFAULT 0,
	limit_hours  INTEGER NOT NULL DEFAULT 0,
	schedules    TEXT    NOT NULL DEFAULT '[]',
	first_seen   INTEGER NOT NULL,
	last_seen    INTEGER NOT NULL,
	PRIMARY KEY (cluster, vmid)
);

CREATE TABLE IF NOT EXISTS checks (
	id             INTEGER PRIMARY KEY,
	ts             INTEGER NOT NULL,
	cluster        TEXT    NOT NULL,
	total          INTEGER NOT NULL,
	ok             INTEGER NOT NULL,
	warning        INTEGER NOT NULL,
	error          INTEGER NOT NULL,
	unprotected    INTEGER NOT NULL,
	cluster_errors INTEGER NOT NULL,
	errors         TEXT    NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS checks_ts ON checks (ts);
`

func openStore(path string, loc *time.Location) (*Store, bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	_, statErr := os.Stat(path)
	isNew := os.IsNotExist(statErr)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, false, err
	}
	db.SetMaxOpenConns(1) // SQLite: ein Schreiber; Abfragen sind kurz
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, false, fmt.Errorf("Datenbank %s: %w", path, err)
	}
	return &Store{db: db, loc: loc}, isNew, nil
}

func (s *Store) Close() error { return s.db.Close() }

// saveCycle speichert eine Abfrage: Prüfung pro Cluster, Stammdaten der Gäste, alle Läufe/Backups.
func (s *Store) saveCycle(clusters []*Cluster, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // nach Commit wirkungslos
	ts := now.Unix()
	for _, c := range clusters {
		errs, _ := json.Marshal(c.Errors)
		sm := summarize(c.Guests, len(c.Errors))
		if _, err := tx.Exec(`INSERT INTO checks (ts, cluster, total, ok, warning, error, unprotected, cluster_errors, errors)
			VALUES (?,?,?,?,?,?,?,?,?)`, ts, c.Name, sm.Total, sm.OK, sm.Warning, sm.Error, sm.Unprotected, sm.ClusterErrors, string(errs)); err != nil {
			return err
		}
		for _, g := range c.Guests {
			sched, _ := json.Marshal(g.schedules)
			if _, err := tx.Exec(`INSERT INTO guests (cluster, vmid, name, type, node, status, reason, protected, limit_hours, schedules, first_seen, last_seen)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT (cluster, vmid) DO UPDATE SET name=excluded.name, type=excluded.type, node=excluded.node,
					status=excluded.status, reason=excluded.reason, protected=excluded.protected,
					limit_hours=excluded.limit_hours, schedules=excluded.schedules, last_seen=excluded.last_seen`,
				c.Name, g.VMID, g.Name, g.Type, g.Node, g.Status, g.Reason, boolInt(g.protected), g.limitHours,
				string(sched), ts, ts); err != nil {
				return err
			}
			for _, ev := range g.events {
				if err := insertRun(tx, c.Name, g.VMID, ev); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertRun(tx execer, cluster string, vmid int, ev event) error {
	_, err := tx.Exec(`INSERT INTO runs (cluster, vmid, started_at, result, message, duration_s, size_bytes, source, ref, storage, verification)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (cluster, vmid, source, ref) DO UPDATE SET result=excluded.result, message=excluded.message,
			duration_s=excluded.duration_s, verification=excluded.verification,
			size_bytes=CASE WHEN excluded.size_bytes > 0 THEN excluded.size_bytes ELSE runs.size_bytes END`,
		cluster, vmid, ev.ts, ev.result, truncate(ev.message, 1000), parseDuration(ev.duration), ev.sizeBytes,
		ev.source, ev.ref, ev.storage, ev.verification)
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// importHistory übernimmt einmalig eine vorhandene history.json (Verlauf aus der Zeit vor der Datenbank).
func (s *Store) importHistory(h *History) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	n := 0
	for key, g := range h.Guests {
		cluster, vmid := g.Cluster, g.VMID
		if cluster == "" || vmid == 0 { // ältere Einträge: nur im Schlüssel "Cluster|VMID"
			if i := strings.LastIndex(key, "|"); i > 0 {
				cluster = key[:i]
				vmid, _ = strconv.Atoi(key[i+1:])
			}
		}
		if cluster == "" || vmid == 0 {
			continue
		}
		for day, e := range g.Days {
			source := e.Source
			if source == "" {
				source = "task"
			}
			ev := event{ts: e.TS, result: e.Result, message: e.Message, duration: e.Duration,
				source: "import", ref: day + "/" + source}
			if err := insertRun(tx, cluster, vmid, ev); err != nil {
				return 0, err
			}
			n++
		}
	}
	return n, tx.Commit()
}

func (s *Store) prune(retentionDays int, now time.Time) error {
	cutoff := now.AddDate(0, 0, -retentionDays).Unix()
	if _, err := s.db.Exec(`DELETE FROM runs WHERE started_at < ?`, cutoff); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM checks WHERE ts < ?`, cutoff)
	return err
}

// ---------------- Abfragen ----------------

// RunRow ist ein gespeicherter Lauf bzw. eine Backup-Datei.
type RunRow struct {
	Cluster      string
	VMID         int
	Name         string
	StartedAt    int64
	Result       string
	Message      string
	DurationS    int64
	SizeBytes    int64
	Source       string
	Storage      string
	Verification string
}

func (r RunRow) event() event {
	src := r.Source
	if src == "import" {
		// importierte Tageswerte verhalten sich wie Task-Ergebnisse
		src = "task"
	}
	return event{ts: r.StartedAt, result: r.Result, message: r.Message, duration: fmtDuration(r.DurationS),
		source: src, sizeBytes: r.SizeBytes, storage: r.Storage, verification: r.Verification}
}

type RunFilter struct {
	Since, Until int64
	Cluster      string
	VMID         int
	Results      []string // leer = alle
	Source       string   // leer = alle
	Limit        int
	Desc         bool
}

func (s *Store) runs(f RunFilter) ([]RunRow, error) {
	q := `SELECT r.cluster, r.vmid, COALESCE(g.name, ''), r.started_at, r.result, r.message, r.duration_s, r.size_bytes,
		r.source, r.storage, r.verification
		FROM runs r LEFT JOIN guests g ON g.cluster = r.cluster AND g.vmid = r.vmid WHERE r.started_at >= ?`
	args := []any{f.Since}
	if f.Until > 0 {
		q += ` AND r.started_at < ?`
		args = append(args, f.Until)
	}
	if f.Cluster != "" {
		q += ` AND r.cluster = ?`
		args = append(args, f.Cluster)
	}
	if f.VMID > 0 {
		q += ` AND r.vmid = ?`
		args = append(args, f.VMID)
	}
	if len(f.Results) > 0 {
		q += ` AND r.result IN (?` + strings.Repeat(",?", len(f.Results)-1) + `)`
		for _, r := range f.Results {
			args = append(args, r)
		}
	}
	if f.Source != "" {
		q += ` AND r.source = ?`
		args = append(args, f.Source)
	}
	if f.Desc {
		q += ` ORDER BY r.started_at DESC`
	} else {
		q += ` ORDER BY r.started_at`
	}
	if f.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, f.Limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunRow
	for rows.Next() {
		var r RunRow
		if err := rows.Scan(&r.Cluster, &r.VMID, &r.Name, &r.StartedAt, &r.Result, &r.Message, &r.DurationS,
			&r.SizeBytes, &r.Source, &r.Storage, &r.Verification); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GuestRow sind die zuletzt gesehenen Stammdaten eines Gastes.
type GuestRow struct {
	Cluster    string
	VMID       int
	Name       string
	Type       string
	Node       string
	Status     string
	Reason     string
	Protected  bool
	LimitHours int
	Schedules  []string
	FirstSeen  int64
	LastSeen   int64
}

func (s *Store) guests(cluster string, vmid int) ([]GuestRow, error) {
	// first_seen: frühester Zeitpunkt aus Erfassung und gespeicherten Läufen (z. B. nach Import
	// oder wenn Proxmox ältere Task-Logs/Backups liefert, als die Datenbank alt ist)
	q := `SELECT cluster, vmid, name, type, node, status, reason, protected, limit_hours, schedules,
		MIN(first_seen, COALESCE((SELECT MIN(r.started_at) FROM runs r WHERE r.cluster = g.cluster AND r.vmid = g.vmid), first_seen)),
		last_seen
		FROM guests g WHERE 1=1`
	var args []any
	if cluster != "" {
		q += ` AND cluster = ?`
		args = append(args, cluster)
	}
	if vmid > 0 {
		q += ` AND vmid = ?`
		args = append(args, vmid)
	}
	q += ` ORDER BY cluster, vmid`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GuestRow
	for rows.Next() {
		var g GuestRow
		var prot int
		var sched string
		if err := rows.Scan(&g.Cluster, &g.VMID, &g.Name, &g.Type, &g.Node, &g.Status, &g.Reason, &prot,
			&g.LimitHours, &sched, &g.FirstSeen, &g.LastSeen); err != nil {
			return nil, err
		}
		g.Protected = prot == 1
		_ = json.Unmarshal([]byte(sched), &g.Schedules)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) clusterNames() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT cluster FROM guests UNION SELECT DISTINCT cluster FROM checks ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// historySince baut den Tagesverlauf aus den gespeicherten Läufen (gleiche Regeln wie history.json).
func (s *Store) historySince(since int64) (*History, error) {
	rows, err := s.runs(RunFilter{Since: since})
	if err != nil {
		return nil, err
	}
	h := &History{Version: 1, Guests: map[string]*HistoryGuest{}}
	for _, r := range rows {
		key := historyKey(r.Cluster, r.VMID)
		g := h.Guests[key]
		if g == nil {
			g = &HistoryGuest{Cluster: r.Cluster, VMID: r.VMID, Name: r.Name, Days: map[string]*HistoryEntry{}}
			h.Guests[key] = g
		}
		g.add(r.event(), s.loc)
	}
	return h, nil
}

// sortedKeys hilft bei deterministischer Ausgabe.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
