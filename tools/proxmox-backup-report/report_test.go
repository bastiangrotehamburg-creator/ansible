package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

	r, err := runOnce(context.Background(), cfg, func(*Report) bool { return false })
	if err != nil {
		t.Fatal(err)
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

func TestServerHealth(t *testing.T) {
	s := &server{}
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
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Body.String() != "<html>" {
		t.Errorf("/: %q", rec.Body.String())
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
