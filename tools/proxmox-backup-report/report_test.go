package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseVzdumpLog(t *testing.T) {
	res := parseVzdumpLog([]string{
		"INFO: Starting Backup of VM 100 (qemu)",
		"INFO: transferred 32.00 GiB in 120 seconds (273.1 MiB/s)",
		"INFO: Finished Backup of VM 100 (00:02:01)",
		"INFO: Starting Backup of VM 101 (lxc)",
		"ERROR: Backup of VM 101 failed - No space left on device",
		"INFO: Starting Backup of VM 102 (qemu)",
		"WARN: guest-agent fs-freeze timed out",
		"INFO: Finished Backup of VM 102 (00:00:40)",
		"INFO: Starting Backup of VM 103 (qemu)",
	})
	check := func(id, result string) {
		t.Helper()
		if res[id] == nil || res[id].result != result {
			t.Errorf("VM %s: erwartet %s, bekommen %+v", id, result, res[id])
		}
	}
	check("100", "ok")
	check("101", "error")
	check("102", "warning")
	check("103", "running")
	if res["100"].size != "32.00 GiB" || res["100"].duration != "00:02:01" {
		t.Errorf("Größe/Dauer: %+v", res["100"])
	}
	if res["101"].message != "No space left on device" {
		t.Errorf("Meldung: %q", res["101"].message)
	}
}

func TestJobCovers(t *testing.T) {
	g := obj{"vmid": json.Number("105"), "node": "pve1", "pool": "db"}
	cases := []struct {
		job  obj
		want bool
	}{
		{obj{"all": json.Number("1")}, true},
		{obj{"all": json.Number("1"), "exclude": "100,105"}, false},
		{obj{"all": "1", "node": "pve2"}, false},
		{obj{"vmid": "100,105"}, true},
		{obj{"vmid": "100"}, false},
		{obj{"pool": "db"}, true},
		{obj{"pool": "web"}, false},
	}
	for i, c := range cases {
		if got := jobCovers(c.job, g); got != c.want {
			t.Errorf("Fall %d: erwartet %v", i, c.want)
		}
	}
}

// fakePVE simuliert die benötigten Endpunkte der Proxmox-API.
// logRequests zählt die Abrufe von Task-Logs beim simulierten Proxmox.
var logRequests atomic.Int64

func fakePVE(t *testing.T, now time.Time) *httptest.Server {
	n := now.Unix()
	const D = 86400
	type m = map[string]any
	logs := map[string][]string{}
	tasks := map[string][]m{"pve1": {}, "pve2": {}}
	addTask := func(node string, start int64, status string, id string, lines ...string) {
		upid := fmt.Sprintf("UPID:%s:%d:%x:vzdump:%s:root@pam:", node, len(logs), start, id)
		t := m{"upid": upid, "type": "vzdump", "starttime": start, "id": id}
		if status != "" {
			t["status"], t["endtime"] = status, start+600
		}
		tasks[node] = append(tasks[node], t)
		logs[upid] = lines
	}
	addTask("pve1", n-3*3600, "job errors", "",
		"INFO: Starting Backup of VM 100 (qemu)", "INFO: Finished Backup of VM 100 (00:02:01)",
		"INFO: Starting Backup of VM 101 (lxc)", "ERROR: Backup of VM 101 failed - No space left on device")
	addTask("pve1", n-27*3600, "OK", "",
		"INFO: Starting Backup of VM 100 (qemu)", "INFO: Finished Backup of VM 100 (00:02:10)",
		"INFO: Starting Backup of VM 101 (lxc)", "INFO: Finished Backup of VM 101 (00:00:15)")
	addTask("pve1", n-600, "", "104", "INFO: Starting Backup of VM 104 (qemu)")
	addTask("pve2", n-4*3600, "WARNINGS: 1", "",
		"INFO: Starting Backup of VM 200 (qemu)", "WARN: fs-freeze timed out", "INFO: Finished Backup of VM 200 (00:05:00)")

	vms := []m{
		{"vmid": 100, "name": "dc01", "type": "qemu", "node": "pve1", "status": "running"},
		{"vmid": 101, "name": "fileserver", "type": "lxc", "node": "pve1", "status": "running"},
		{"vmid": 103, "name": "test", "type": "qemu", "node": "pve1", "status": "stopped"},
		{"vmid": 104, "name": "sql01", "type": "qemu", "node": "pve1", "status": "running"},
		{"vmid": 200, "name": "web01", "type": "qemu", "node": "pve2", "status": "running"},
		{"vmid": 202, "name": "archiv", "type": "qemu", "node": "pve2", "status": "running"},
		{"vmid": 9000, "name": "tpl", "type": "qemu", "node": "pve2", "status": "stopped", "template": 1},
	}
	content := []m{
		{"volid": "pbs:vm/100/a", "vmid": 100, "ctime": n - 2*3600, "size": 1 << 30, "verification": m{"state": "ok"}},
		{"volid": "pbs:vm/104/a", "vmid": 104, "ctime": n - 30*3600, "size": 1 << 30},
		{"volid": "pbs:vm/104/b", "vmid": 104, "ctime": n - 20*D, "size": 1 << 30},
		{"volid": "pbs:vm/200/a", "vmid": 200, "ctime": n - 3*3600, "size": 1 << 30, "verification": m{"state": "failed"}},
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "PVEAPIToken=report@pve!t=secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/api2/json")
		parts := strings.Split(strings.Trim(p, "/"), "/")
		var data any
		switch {
		case p == "/cluster/resources" && r.URL.Query().Get("type") == "vm":
			data = vms
		case p == "/cluster/resources":
			data = []m{{"storage": "pbs", "node": "pve1", "content": "backup", "shared": 1, "plugintype": "pbs", "status": "available"},
				{"storage": "pbs", "node": "pve2", "content": "backup", "shared": 1, "plugintype": "pbs", "status": "available"}}
		case p == "/nodes":
			data = []m{{"node": "pve1", "status": "online"}, {"node": "pve2", "status": "online"}, {"node": "pve3", "status": "offline"}}
		case p == "/cluster/backup":
			data = []m{{"id": "daily", "enabled": 1, "all": 1, "exclude": "103,202", "storage": "pbs", "next-run": n + 3600},
				{"id": "archiv", "enabled": "0", "vmid": "202"}}
		case p == "/cluster/backup-info/not-backed-up":
			data = []m{{"vmid": 103}, {"vmid": 202}}
		case len(parts) == 3 && parts[2] == "tasks":
			data = tasks[parts[1]]
		case len(parts) == 5 && parts[2] == "tasks":
			logRequests.Add(1)
			var lines []m
			for i, l := range logs[parts[3]] {
				lines = append(lines, m{"n": i + 1, "t": l})
			}
			data = lines
		case len(parts) == 5 && parts[2] == "storage":
			data = content
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(m{"data": data})
	}))
}

func TestBuildReport(t *testing.T) {
	now := time.Now()
	srv := fakePVE(t, now)
	defer srv.Close()
	dir := t.TempDir()
	cfg := &Config{
		Clusters: []ClusterConfig{
			{Name: "Hamburg", APIURL: srv.URL, APITokenID: "report@pve!t", APITokenSecret: "secret"},
			{Name: "Kaputt", APIURL: "http://127.0.0.1:1", APITokenID: "x", APITokenSecret: "y"},
		},
		OutputDir: dir, TimeoutSeconds: 5,
	}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	// Vorhandener Verlauf: alter Fehler (bleibt) und Eintrag jenseits der Aufbewahrung (fällt weg)
	old := now.AddDate(0, 0, -40)
	tooOld := now.AddDate(0, 0, -100)
	h := &History{Version: 1, Guests: map[string]*HistoryGuest{"Hamburg|100": {Days: map[string]*HistoryEntry{
		old.Format("2006-01-02"):    {TS: old.Unix(), Result: "error"},
		tooOld.Format("2006-01-02"): {TS: tooOld.Unix(), Result: "ok"},
	}}}}
	raw, _ := json.Marshal(h)
	os.WriteFile(cfg.HistoryFile, raw, 0o644)

	store, err := openDatabase(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	logRequests.Store(0)
	r, err := runOnce(context.Background(), cfg, store, func(*Report) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if got := logRequests.Load(); got != 4 {
		t.Errorf("erster Lauf: %d Task-Logs gelesen, erwartet 4", got)
	}
	// zweiter Lauf: keine doppelten Einträge, nur das Log des laufenden Tasks wird erneut gelesen
	logRequests.Store(0)
	r2, err := runOnce(context.Background(), cfg, store, func(*Report) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if got := logRequests.Load(); got != 1 {
		t.Errorf("zweiter Lauf: %d Task-Logs gelesen, erwartet 1 (nur der laufende Task)", got)
	}
	if c := r2.Clusters[0]; c.logsRead != 1 || c.logsCached != 3 {
		t.Errorf("zweiter Lauf: gelesen %d, übernommen %d, erwartet 1/3", c.logsRead, c.logsCached)
	}
	// Ergebnis aus der Datenbank muss dem frisch gelesenen entsprechen
	for i, g := range r.Clusters[0].Guests {
		g2 := r2.Clusters[0].Guests[i]
		if g.VMID != g2.VMID || g.Status != g2.Status || g.Reason != g2.Reason || g.LastResult != g2.LastResult ||
			g.LastRun != g2.LastRun || g.Duration != g2.Duration || g.UPID != g2.UPID {
			t.Errorf("VM %d: erster Lauf %+v, zweiter Lauf %+v", g.VMID, *g, *g2)
		}
	}
	var n int
	store.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE source = 'task'`).Scan(&n)
	if n != 5 { // fakePVE: 100 und 101 je 2 Läufe, 200 ein Lauf (104 läuft noch)
		t.Errorf("Task-Einträge: %d, erwartet 5", n)
	}
	var dup int
	store.db.QueryRow(`SELECT COUNT(*) FROM (SELECT ref FROM runs GROUP BY cluster, vmid, source, ref HAVING COUNT(*) > 1)`).Scan(&dup)
	if dup != 0 {
		t.Errorf("doppelte Einträge: %d", dup)
	}
	var imported int
	store.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE source = 'import'`).Scan(&imported)
	if imported != 2 {
		t.Errorf("history.json nicht importiert: %d", imported)
	}
	want := map[int]string{100: "ok", 101: "error", 103: "unprotected", 104: "error", 200: "warning", 202: "unprotected"}
	got := map[int]*Guest{}
	for _, g := range r.Clusters[0].Guests {
		got[g.VMID] = g
	}
	if len(got) != len(want) {
		t.Errorf("Gäste: %d, erwartet %d (Template ausgeblendet)", len(got), len(want))
	}
	for id, st := range want {
		if got[id] == nil || got[id].Status != st {
			t.Errorf("VM %d: erwartet %s, bekommen %+v", id, st, got[id])
		}
	}
	if !strings.Contains(got[101].Reason, "No space left") {
		t.Errorf("101 Meldung: %s", got[101].Reason)
	}
	if !got[104].RunningNow || !strings.Contains(got[104].Reason, "30 h") {
		t.Errorf("104: %+v", got[104])
	}
	if !strings.Contains(got[200].Reason, "Verifizierung fehlgeschlagen") {
		t.Errorf("200: %s", got[200].Reason)
	}
	if got[202].Reason != "Nur in deaktiviertem Job" {
		t.Errorf("202: %s", got[202].Reason)
	}
	// Verlauf: heute Warnung (Task hat Vorrang vor Backup-Datei), 101 heute Fehler, gestern OK
	last := func(g *Guest, back int) string { return g.History[len(g.History)-1-back].Result }
	if last(got[200], 0) != "warning" || last(got[101], 0) != "error" || last(got[101], 1) != "ok" {
		t.Errorf("Verlauf: 200=%s 101=%s/%s", last(got[200], 0), last(got[101], 0), last(got[101], 1))
	}
	if r.Summary.ClusterErrors != 2 || r.Summary.State != "error" {
		t.Errorf("Summary: %+v", r.Summary)
	}
	if len(r.Clusters[1].Errors) != 1 || !strings.HasPrefix(r.Clusters[1].Errors[0], "API nicht erreichbar") {
		t.Errorf("Kaputt: %v", r.Clusters[1].Errors)
	}

	saved, err := loadHistory(cfg.HistoryFile)
	if err != nil {
		t.Fatal(err)
	}
	days := saved.Guests["Hamburg|100"].Days
	if days[old.Format("2006-01-02")] == nil || days[tooOld.Format("2006-01-02")] != nil {
		t.Errorf("Aufbewahrung im Verlauf falsch: %v", days)
	}
	for _, f := range []string{"index.html", "report.json", "history.json"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	html, _ := os.ReadFile(filepath.Join(dir, "index.html"))
	for _, s := range []string{"fileserver", "No space left on device", "Verlauf – letzte 14 Tage", `class="strip"`} {
		if !strings.Contains(string(html), s) {
			t.Errorf("HTML enthält %q nicht", s)
		}
	}
}

func newTestServer(t *testing.T) (*server, *Config, *Store) {
	t.Helper()
	now := time.Now()
	srv := fakePVE(t, now)
	t.Cleanup(srv.Close)
	cfg := &Config{
		Clusters:  []ClusterConfig{{Name: "Hamburg", APIURL: srv.URL, APITokenID: "report@pve!t", APITokenSecret: "secret"}},
		OutputDir: t.TempDir(), TimeoutSeconds: 5,
	}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	store, err := openDatabase(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return newServer(cfg, store), cfg, store
}

func TestServerHealth(t *testing.T) {
	s, _, _ := newTestServer(t)
	h := s.handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("vor erstem Bericht: %d", rec.Code)
	}
	s.last = &Report{Summary: Summary{State: "warning"}}
	s.out = &outputs{html: []byte("<html>")}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("Warnung: %d", rec.Code)
	}
	s.last.Summary.State = "error"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("Fehler: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/bericht.html", nil))
	if rec.Body.String() != "<html>" {
		t.Errorf("/bericht.html: %q", rec.Body.String())
	}
}

func TestWebPages(t *testing.T) {
	s, cfg, store := newTestServer(t)
	r, out, err := cycle(context.Background(), cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	s.last, s.out = r, out
	h := s.handler()
	for path, want := range map[string]string{
		"/":                                  "Letzte Nacht",
		"/auswertung?days=30":                "Erfolgsquote",
		"/auswertung?days=7&cluster=Hamburg": "fileserver",
		"/fehler?days=90":                    "No space left on device",
		"/vm?cluster=Hamburg&vmid=101":       "fileserver",
		"/export.csv?days=30":                "Erfolgsquote %",
		"/report.json":                       `"generated"`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: HTTP %d, enthält %q: %v", path, rec.Code, want, strings.Contains(rec.Body.String(), want))
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/vm?cluster=Hamburg&vmid=4711", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unbekannte VM: %d", rec.Code)
	}
	// Nacht: 101 fehlgeschlagen; 104 ohne abgeschlossenen Lauf in der Nacht (läuft noch / älter)
	nights, err := store.nights(cfg, time.Now(), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range nights[0].Problems {
		if p.VMID == 101 && p.Result == "error" {
			found = true
		}
	}
	if !found {
		t.Errorf("Nacht: 101 nicht als Fehler erkannt: %+v", nights[0])
	}
}

func TestWebAuth(t *testing.T) {
	s, cfg, _ := newTestServer(t)
	cfg.Web = WebConfig{Username: "admin", Password: "geheim"}
	h := s.handler()
	for _, c := range []struct {
		path, user, pass string
		code             int
	}{
		{"/fehler", "", "", http.StatusUnauthorized},
		{"/fehler", "admin", "falsch", http.StatusUnauthorized},
		{"/fehler", "admin", "geheim", http.StatusOK},
		{"/health", "", "", http.StatusServiceUnavailable}, // ohne Anmeldung erreichbar
	} {
		req := httptest.NewRequest("GET", c.path, nil)
		if c.user != "" {
			req.SetBasicAuth(c.user, c.pass)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%s %s: %d, erwartet %d", c.path, c.user, rec.Code, c.code)
		}
	}
}

func TestSchedule(t *testing.T) {
	loc := time.UTC
	// Nacht Freitag 18:00 -> Samstag 18:00 (2026-12-18 ist ein Freitag)
	start := time.Date(2026, 12, 18, 18, 0, 0, 0, loc)
	end := start.AddDate(0, 0, 1)
	cases := []struct {
		spec      string
		ok, inWin bool
	}{
		{"01:00", true, true},
		{"daily", true, true},
		{"mon..fri 01:00", true, false}, // Samstag 01:00 nicht geplant
		{"sat 02:00", true, true},
		{"fri 21:00", true, true},
		{"fri 17:00", true, false},
		{"mon,wed 01:00", true, false},
		{"fri..mon 03:00", true, true},
		{"*-*-* 01:30", true, true},
		{"*/2:00", true, true},
		{"weekly", true, false}, // Montag 00:00
		{"*-*-01 02:00", false, false},
		{"monthly", false, false},
	}
	for _, c := range cases {
		s, ok := parseSchedule(c.spec)
		if ok != c.ok {
			t.Errorf("%q: auswertbar=%v, erwartet %v", c.spec, ok, c.ok)
			continue
		}
		if ok && s.scheduledIn(start, end) != c.inWin {
			t.Errorf("%q: geplant=%v, erwartet %v", c.spec, !c.inWin, c.inWin)
		}
	}
	if jobSchedule(obj{"starttime": "02:00", "dow": "sat"}) != "sat 02:00" {
		t.Error("alter Job mit dow/starttime")
	}
}

func TestEvaluateNight(t *testing.T) {
	loc := time.UTC
	start := time.Date(2026, 12, 18, 18, 0, 0, 0, loc) // Fr 18:00
	end := start.AddDate(0, 0, 1)
	at := func(h int) int64 { return start.Add(time.Duration(h) * time.Hour).Unix() }
	g := func(id int, sched ...string) GuestRow {
		return GuestRow{Cluster: "C", VMID: id, Protected: true, Schedules: sched, FirstSeen: 0, LastSeen: end.Unix()}
	}
	guests := []GuestRow{
		g(1, "01:00"), g(2, "01:00"), g(3, "01:00"), g(4, "mon..fri 01:00"), g(5, "monthly"),
		{Cluster: "C", VMID: 6, Protected: false, LastSeen: end.Unix()},
	}
	runs := []RunRow{
		{Cluster: "C", VMID: 1, StartedAt: at(7), Result: "ok", Source: "task"},
		{Cluster: "C", VMID: 2, StartedAt: at(7), Result: "error", Source: "task", Message: "kaputt"},
		{Cluster: "C", VMID: 2, StartedAt: at(8), Result: "ok", Source: "storage"}, // Task hat Vorrang
	}
	n := evaluateNight(guests, runs, start, end, end.Add(time.Hour))
	if n.OK != 1 || n.Error != 1 || n.Missing != 1 || n.NotScheduled != 1 || n.Unknown != 1 || n.State != "error" {
		t.Errorf("Nacht: %+v", n)
	}
	if n.Saved() != 1 || n.Expected() != 3 {
		t.Errorf("gesichert %d/%d", n.Saved(), n.Expected())
	}
	// vor dem geplanten Zeitpunkt (Fr 20:00) ist VM 3 noch nicht "nicht gelaufen"
	n = evaluateNight(guests, nil, start, end, start.Add(2*time.Hour))
	if n.Missing != 0 {
		t.Errorf("laufende Nacht: %+v", n)
	}
}

func TestParseSizeDuration(t *testing.T) {
	if parseSize("32.00 GiB") != 32<<30 || parseSize("652MB") != 652e6 || parseSize("x") != 0 {
		t.Error("parseSize")
	}
	if parseDuration("01:02:03") != 3723 || fmtDuration(3723) != "01:02:03" {
		t.Error("Dauer")
	}
}

func TestConfigUnknownField(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("clusters:\n  - api_url: x\n    api_token_id: a\n    api_token_secret: ${PBR_TEST_SECRET}\n    validate_cert: false\n"), 0o600)
	if _, err := loadConfig(p); err == nil || !strings.Contains(err.Error(), "validate_cert") {
		t.Errorf("Tippfehler nicht erkannt: %v", err)
	}
	os.WriteFile(p, []byte("clusters:\n  - api_url: x\n    api_token_id: a\n    api_token_secret: ${PBR_TEST_SECRET}\nmail:\n  password: a$b\n"), 0o600)
	t.Setenv("PBR_TEST_SECRET", "geheim")
	cfg, err := loadConfig(p)
	if err != nil || cfg.Clusters[0].APITokenSecret != "geheim" || cfg.Mail.Password != "a$b" {
		t.Errorf("Umgebungsvariablen: %v %+v", err, cfg)
	}
}

func TestNightMarkRunning(t *testing.T) {
	n := Night{Missing: 1, Problems: []NightGuest{{Cluster: "C", VMID: 7, Result: "missing"}}}
	n.markRunning(map[string]bool{"C|7": true})
	if n.Missing != 0 || n.Running != 1 || len(n.Problems) != 0 || n.State != "ok" {
		t.Errorf("%+v", n)
	}
}

// Ältere Datenbanken bekommen die Spalte final; ihre Tasks gelten als unvollständig
// und werden einmal neu gelesen.
func TestMigrateFinal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alt.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE runs (id INTEGER PRIMARY KEY, cluster TEXT NOT NULL, vmid INTEGER NOT NULL,
		started_at INTEGER NOT NULL, result TEXT NOT NULL, message TEXT NOT NULL DEFAULT '', duration_s INTEGER NOT NULL DEFAULT 0,
		size_bytes INTEGER NOT NULL DEFAULT 0, source TEXT NOT NULL, ref TEXT NOT NULL, storage TEXT NOT NULL DEFAULT '',
		verification TEXT NOT NULL DEFAULT '', UNIQUE (cluster, vmid, source, ref));
		INSERT INTO runs (cluster, vmid, started_at, result, source, ref) VALUES ('A', 100, 1000, 'ok', 'task', 'UPID:x');`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	store, _, err := openStore(path, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	known, err := store.knownTasks(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(known) != 0 {
		t.Errorf("alte Einträge dürfen nicht als vollständig gelten: %v", known)
	}
	if err := insertRun(store.db, "A", 100, event{ts: 1000, result: "ok", source: "task", ref: "UPID:x", final: true}); err != nil {
		t.Fatal(err)
	}
	known, _ = store.knownTasks(0)
	if ev, ok := known["A"]["UPID:x"]["100"]; !ok || ev.result != "ok" {
		t.Errorf("nach erneutem Lesen erwartet vollständig: %v", known)
	}
}

// Grenze aus dem Zeitplan, mit den Zeitplänen aus einer echten Umgebung.
func TestAgeLimit(t *testing.T) {
	cases := []struct {
		specs []string
		want  int
		auto  bool
	}{
		{[]string{"21:00"}, 26, false},                           // täglich: Grundwert
		{[]string{"daily"}, 26, false},                           //
		{[]string{"sun..wed 21:00", "mon..thu 00:00"}, 95, true}, // Do 00:00 -> So 21:00 = 93 h
		{[]string{"mon..fri 00:00"}, 74, true},                   // Fr 00:00 -> Mo 00:00 = 72 h
		{[]string{"sun 01:00"}, 170, true},                       // wöchentlich = 168 h
		{[]string{"sat 01:00", "sun 23:00"}, 124, true},          // So 23:00 -> Sa 01:00 = 122 h
		{[]string{"mon..fri */2:00"}, 51, true},                  // stündlich Mo–Fr: Fr 23:00 -> Mo 00:00 = 49 h
		{[]string{"1st sat 02:00"}, 26, false},                   // monatlich: nicht auswertbar -> Grundwert
		{nil, 26, false},
	}
	for _, c := range cases {
		got, auto := ageLimit(26, c.specs, true)
		if got != c.want || auto != c.auto {
			t.Errorf("%v: %d (%v), erwartet %d (%v)", c.specs, got, auto, c.want, c.auto)
		}
	}
	if got, _ := ageLimit(26, []string{"sun 01:00"}, false); got != 26 {
		t.Errorf("abgeschaltet: %d, erwartet 26", got)
	}
	if got, _ := ageLimit(50, []string{"sun 01:00"}, true); got != 194 { // Puffer 26 h
		t.Errorf("Grundwert 50: %d, erwartet 194", got)
	}
}

// Wöchentlicher Job: Lauf vor 169 h liegt außerhalb von lookback_days 7, muss aber gefunden
// werden und ist OK; ein Pool mit Mo–Do-Plan ist nach 34 h noch OK.
func TestScheduleLimitsInCollect(t *testing.T) {
	now := time.Now()
	n := now.Unix()
	type m = map[string]any
	tasks := []m{
		{"upid": "UPID:pve1:1:a:vzdump::root@pam:", "type": "vzdump", "starttime": n - 169*3600, "endtime": n - 168*3600, "status": "OK"},
		{"upid": "UPID:pve1:2:b:vzdump::root@pam:", "type": "vzdump", "starttime": n - 34*3600, "endtime": n - 33*3600, "status": "OK"},
	}
	logs := map[string][]string{
		"UPID:pve1:1:a:vzdump::root@pam:": {"INFO: Starting Backup of VM 300 (qemu)", "INFO: Finished Backup of VM 300 (00:01:00)"},
		"UPID:pve1:2:b:vzdump::root@pam:": {"INFO: Starting Backup of VM 301 (qemu)", "INFO: Finished Backup of VM 301 (00:01:00)",
			"INFO: Starting Backup of VM 302 (qemu)", "INFO: Finished Backup of VM 302 (00:01:00)"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api2/json")
		parts := strings.Split(strings.Trim(p, "/"), "/")
		var data any
		switch {
		case p == "/cluster/resources" && r.URL.Query().Get("type") == "vm":
			data = []m{{"vmid": 300, "name": "dev1", "type": "qemu", "node": "pve1", "status": "running", "pool": "dev"},
				{"vmid": 301, "name": "srv1", "type": "qemu", "node": "pve1", "status": "running", "pool": "prod-server"},
				{"vmid": 302, "name": "daily1", "type": "qemu", "node": "pve1", "status": "running", "pool": "daily"}}
		case p == "/cluster/resources":
			data = []m{}
		case p == "/nodes":
			data = []m{{"node": "pve1", "status": "online"}}
		case p == "/cluster/backup":
			data = []m{{"id": "w", "enabled": 1, "pool": "dev", "schedule": "sun 01:00"},
				{"id": "p1", "enabled": 1, "pool": "prod-server", "schedule": "sun..wed 21:00"},
				{"id": "p2", "enabled": 1, "pool": "prod-server", "schedule": "mon..thu 00:00"},
				{"id": "d", "enabled": 1, "pool": "daily", "schedule": "21:00"}}
		case p == "/cluster/backup-info/not-backed-up":
			data = []m{}
		case len(parts) == 3 && parts[2] == "tasks":
			since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
			var out []m
			for _, t := range tasks {
				if t["starttime"].(int64) >= since { // wie Proxmox: "since" wird beachtet
					out = append(out, t)
				}
			}
			data = out
		case len(parts) == 5 && parts[2] == "tasks":
			var lines []m
			for i, l := range logs[parts[3]] {
				lines = append(lines, m{"n": i + 1, "t": l})
			}
			data = lines
		}
		json.NewEncoder(w).Encode(m{"data": data})
	}))
	defer srv.Close()
	cfg := &Config{Clusters: []ClusterConfig{{Name: "C", APIURL: srv.URL, APITokenID: "a!b", APITokenSecret: "x"}},
		OutputDir: t.TempDir(), TimeoutSeconds: 5}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	c := (&collector{cfg: cfg, now: now}).collect(context.Background(), cfg.Clusters[0])
	if len(c.Errors) > 0 {
		t.Fatal(c.Errors)
	}
	want := map[int]string{300: "ok", 301: "ok", 302: "error"}
	for _, g := range c.Guests {
		if g.Status != want[g.VMID] {
			t.Errorf("VM %d: %s (%s), erwartet %s", g.VMID, g.Status, g.Reason, want[g.VMID])
		}
		if g.VMID == 302 && !strings.Contains(g.Reason, "(Grenze 26 h)") {
			t.Errorf("VM 302: %s", g.Reason)
		}
	}
}
