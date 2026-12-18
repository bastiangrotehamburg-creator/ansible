package main

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var statusOrder = map[string]int{"error": 0, "warning": 1, "unprotected": 2, "ok": 3}

var (
	reStart  = regexp.MustCompile(`Starting Backup of VM (\d+)`)
	reFinish = regexp.MustCompile(`Finished Backup of VM (\d+) \(([^)]*)\)`)
	reFailed = regexp.MustCompile(`Backup of VM (\d+) failed - (.*)`)
	reSize   = regexp.MustCompile(`(?:archive file size:|transferred) ([\d.]+ ?[KMGTP]?i?B)`)
)

// event ist ein Sicherungsergebnis für den Verlauf (aus Task-Log oder Backup-Datei).
type event struct {
	ts           int64
	result       string
	message      string
	duration     string
	source       string // task | storage
	ref          string // UPID bzw. volid – eindeutig pro Gast und Quelle
	sizeBytes    int64
	storage      string
	verification string
	final        bool // Task-Ergebnis: Task beendet und Log vollständig gelesen
}

type HistoryCell struct {
	Date   string `json:"date"`
	Result string `json:"r"`
	Title  string `json:"title"`
}

type Guest struct {
	VMID          int           `json:"vmid"`
	Name          string        `json:"name"`
	Type          string        `json:"type"`
	Node          string        `json:"node"`
	Power         string        `json:"power"`
	Status        string        `json:"status"`
	Reason        string        `json:"reason"`
	RunningNow    bool          `json:"running_now"`
	LastRun       string        `json:"last_run"`
	LastRunTS     int64         `json:"last_run_ts"`
	LastResult    string        `json:"last_result"`
	Duration      string        `json:"duration"`
	LastSuccess   string        `json:"last_success"`
	LastSuccessTS int64         `json:"last_success_ts"`
	Age           string        `json:"age"`
	Size          string        `json:"size"`
	ArchiveCount  int           `json:"archive_count"`
	Storage       string        `json:"storage"`
	Verification  string        `json:"verification"`
	NextRun       string        `json:"next_run"`
	Jobs          string        `json:"jobs"`
	UPID          string        `json:"upid"`
	History       []HistoryCell `json:"history"`
	SuccessRate   string        `json:"success_rate"`

	events     []event
	protected  bool
	limitHours int
	schedules  []string // Zeitpläne der aktiven Jobs, die den Gast sichern
}

type JobInfo struct {
	ID        string `json:"id"`
	Enabled   bool   `json:"enabled"`
	Schedule  string `json:"schedule"`
	Storage   string `json:"storage"`
	Comment   string `json:"comment"`
	NextRun   string `json:"next_run"`
	Selection string `json:"selection"`
}

type Cluster struct {
	Name    string     `json:"name"`
	APIURL  string     `json:"api_url"`
	Errors  []string   `json:"errors"`
	Guests  []*Guest   `json:"guests"`
	Jobs    []JobInfo  `json:"jobs"`
	Summary Summary    `json:"summary"`
	Trend   []TrendDay `json:"trend"`

	logsRead, logsCached int // Task-Logs bei Proxmox gelesen bzw. aus der Datenbank übernommen
}

// vmResult ist das Ergebnis einer VM innerhalb eines vzdump-Task-Logs.
type vmResult struct {
	result, message, duration, size string
	warnings                        []string
}

func parseVzdumpLog(lines []string) map[string]*vmResult {
	results := map[string]*vmResult{}
	current := ""
	get := func(id string) *vmResult {
		if r, ok := results[id]; ok {
			return r
		}
		r := &vmResult{}
		results[id] = r
		return r
	}
	for _, text := range lines {
		if m := reStart.FindStringSubmatch(text); m != nil {
			current = m[1]
			results[current] = &vmResult{result: "running"}
			continue
		}
		if m := reFinish.FindStringSubmatch(text); m != nil {
			r := get(m[1])
			r.result = "ok"
			if len(r.warnings) > 0 {
				r.result = "warning"
			}
			r.duration = m[2]
			current = ""
			continue
		}
		if m := reFailed.FindStringSubmatch(text); m != nil {
			r := get(m[1])
			r.result = "error"
			r.message = strings.TrimSpace(m[2])
			current = ""
			continue
		}
		if current == "" {
			continue
		}
		if m := reSize.FindStringSubmatch(text); m != nil {
			results[current].size = m[1]
		} else if strings.HasPrefix(text, "WARN:") || strings.HasPrefix(text, "WARNING:") {
			results[current].warnings = append(results[current].warnings,
				strings.TrimSpace(strings.SplitN(text, ":", 2)[1]))
		}
	}
	return results
}

// taskResult wandelt den Status eines vzdump-Tasks in ok/warning/error/running.
func taskResult(status string, finished bool) string {
	switch {
	case !finished || status == "":
		return "running"
	case status == "OK":
		return "ok"
	case strings.HasPrefix(status, "WARNINGS"):
		return "warning"
	default:
		return "error"
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func jobCovers(job, guest obj) bool {
	if job.has("node") && job.str("node") != guest.str("node") {
		return false
	}
	vmid := guest.str("vmid")
	if job.str("all") == "1" {
		return !contains(splitList(job.str("exclude")), vmid)
	}
	if job.has("pool") {
		return job.str("pool") == guest.str("pool")
	}
	return contains(splitList(job.str("vmid")), vmid)
}

func jobEnabled(job obj) bool { return job.str("enabled") != "0" }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

type collector struct {
	cfg *Config
	now time.Time
	// known: bereits vollständig gespeicherte Tasks, Cluster -> UPID -> VMID -> Ergebnis
	known map[string]map[string]map[string]event
}

func (c *collector) fmtTS(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).In(c.cfg.location).Format("02.01.2006 15:04")
}

func fmtAge(seconds int64) string {
	h := seconds / 3600
	if h < 48 {
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d Tage", h/24)
}

var reSizeParts = regexp.MustCompile(`^([\d.]+) ?([KMGTP]?)(i?)B$`)

// parseSize wandelt "32.00 GiB" / "652MB" aus dem Task-Log in Bytes.
func parseSize(s string) int64 {
	m := reSizeParts.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	base := 1000.0
	if m[3] == "i" {
		base = 1024
	}
	for i := 0; i < strings.Index("KMGTP", m[2])+1 && m[2] != ""; i++ {
		f *= base
	}
	return int64(f)
}

// parseDuration wandelt "00:02:01" in Sekunden.
func parseDuration(s string) int64 {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 3 {
		return 0
	}
	var total int64
	for _, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return 0
		}
		total = total*60 + n
	}
	return total
}

func fmtDuration(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%02d:%02d:%02d", sec/3600, sec/60%60, sec%60)
}

func fmtBytes(n int64) string {
	if n <= 0 {
		return ""
	}
	f := float64(n)
	for _, unit := range []string{"B", "KiB", "MiB", "GiB", "TiB"} {
		if f < 1024 || unit == "TiB" {
			if unit == "B" {
				return fmt.Sprintf("%.0f %s", f, unit)
			}
			return fmt.Sprintf("%.1f %s", f, unit)
		}
		f /= 1024
	}
	return ""
}

// taskEvents liest das Log eines vzdump-Tasks und liefert ein Ergebnis pro VM.
// VMs, deren Sicherung noch läuft, landen in running statt im Ergebnis.
func (c *collector) taskEvents(ctx context.Context, api *Client, node string, t obj, status string,
	running map[string]bool, errorf func(string, ...any)) map[string]event {
	start := t.num("starttime")
	upid := t.str("upid")
	// final: Task beendet und Log gelesen – dann muss das Log nie wieder geholt werden
	final := status != "running"
	perVM := map[string]*vmResult{}
	logLines, err := api.list(ctx, "/nodes/"+seg(node)+"/tasks/"+seg(upid)+"/log", url.Values{"limit": {"100000"}})
	if err != nil {
		errorf("Task-Log %s nicht lesbar: %v", upid, err)
		final = false
	} else {
		lines := make([]string, len(logLines))
		for i, l := range logLines {
			lines[i] = l.str("t")
		}
		perVM = parseVzdumpLog(lines)
	}
	if len(perVM) == 0 && t.has("id") {
		perVM[t.str("id")] = &vmResult{result: status, message: t.str("status")}
	}
	evs := map[string]event{}
	for vmid, res := range perVM {
		result := res.result
		if result == "running" && status != "running" {
			// Task beendet, VM aber ohne Abschluss-Zeile -> Status des Tasks übernehmen
			result = status
			if res.message == "" {
				res.message = t.str("status")
			}
		}
		if result == "running" {
			running[vmid] = true
			continue
		}
		msg := res.message
		if msg == "" && len(res.warnings) > 0 {
			w := res.warnings
			if len(w) > 3 {
				w = w[:3]
			}
			msg = strings.Join(w, "; ")
		}
		evs[vmid] = event{ts: start, result: result, message: msg, duration: res.duration, source: "task",
			ref: upid, sizeBytes: parseSize(res.size), final: final}
	}
	return evs
}

func (c *collector) collect(ctx context.Context, cc ClusterConfig) *Cluster {
	out := &Cluster{Name: cc.Name, APIURL: cc.APIURL, Errors: []string{}, Guests: []*Guest{}, Jobs: []JobInfo{}}
	if err := c.collectInto(ctx, cc, out); err != nil {
		out.Errors = append(out.Errors, "API nicht erreichbar oder Zugriff verweigert: "+err.Error())
	}
	return out
}

func (c *collector) collectInto(ctx context.Context, cc ClusterConfig, out *Cluster) error {
	api, err := newClient(cc, time.Duration(c.cfg.TimeoutSeconds)*time.Second)
	if err != nil {
		return err
	}
	errorf := func(format string, a ...any) { out.Errors = append(out.Errors, fmt.Sprintf(format, a...)) }

	maxAge := c.cfg.MaxAgeHours
	if cc.MaxAgeHours > 0 {
		maxAge = cc.MaxAgeHours
	}
	ignore := map[string]bool{}
	for _, id := range cc.IgnoreVMIDs {
		ignore[strconv.Itoa(id)] = true
	}

	resources, err := api.list(ctx, "/cluster/resources", url.Values{"type": {"vm"}})
	if err != nil {
		return err
	}
	nodes, err := api.list(ctx, "/nodes", nil)
	if err != nil {
		return err
	}
	online := map[string]bool{}
	var onlineNodes []string
	for _, n := range nodes {
		if n.str("status") == "online" {
			online[n.str("node")] = true
			onlineNodes = append(onlineNodes, n.str("node"))
		} else {
			st := n.str("status")
			if st == "" {
				st = "unbekannt"
			}
			errorf("Node %s ist nicht erreichbar (%s)", n.str("node"), st)
		}
	}
	sort.Strings(onlineNodes)

	// ---- Sicherungsjobs ----
	jobs, err := api.list(ctx, "/cluster/backup", nil)
	if err != nil {
		errorf("Sicherungsjobs nicht lesbar: %v", err)
	}
	for _, j := range jobs {
		schedule := jobSchedule(j)
		selection := j.str("vmid")
		if j.str("all") == "1" {
			selection = "alle"
		} else if j.has("pool") {
			selection = "Pool " + j.str("pool")
		}
		out.Jobs = append(out.Jobs, JobInfo{
			ID: j.str("id"), Enabled: jobEnabled(j), Schedule: schedule, Storage: j.str("storage"),
			Comment: j.str("comment"), NextRun: c.fmtTS(j.num("next-run")), Selection: selection,
		})
	}

	// Zeitraum der Tasks: mindestens so lang wie die größte erlaubte Pause, sonst fiele z. B. bei
	// wöchentlichen Jobs der letzte Lauf kurz vor dem nächsten aus dem Blick.
	lookbackHours := c.cfg.LookbackDays * 24
	for _, j := range jobs {
		if jobEnabled(j) {
			if h, _ := ageLimit(maxAge, []string{jobSchedule(j)}, boolDefault(c.cfg.MaxAgeFromSchedule, true)); h+24 > lookbackHours {
				lookbackHours = h + 24
			}
		}
	}
	for _, h := range cc.MaxAgeHoursVM {
		if h+24 > lookbackHours {
			lookbackHours = h + 24
		}
	}
	since := c.now.Add(-time.Duration(lookbackHours) * time.Hour).Unix()

	// ---- vzdump-Tasks + Logs ----
	type run struct {
		time                            int64
		result, message, duration, size string
		upid                            string
	}
	lastRun := map[string]*run{}
	lastOK := map[string]int64{}
	events := map[string][]event{}
	running := map[string]bool{}
	for _, node := range onlineNodes {
		tasks, err := api.list(ctx, "/nodes/"+seg(node)+"/tasks", url.Values{
			"typefilter": {"vzdump"}, "since": {strconv.FormatInt(since, 10)}, "limit": {"1000"}, "source": {"all"}})
		if err != nil {
			errorf("Tasks von Node %s nicht lesbar: %v", node, err)
			continue
		}
		for _, t := range tasks {
			if t.str("type") != "vzdump" {
				continue
			}
			start := t.num("starttime")
			if start < since {
				continue // außerhalb des Zeitraums (falls die API "since" nicht beachtet)
			}
			upid := t.str("upid")
			status := taskResult(t.str("status"), t.has("endtime"))
			evs, cached := c.known[cc.Name][upid]
			if cached && status != "running" {
				// beendeter Task, schon vollständig in der Datenbank: Log nicht erneut lesen
				out.logsCached++
			} else {
				evs = c.taskEvents(ctx, api, node, t, status, running, errorf)
				out.logsRead++
			}
			for vmid, ev := range evs {
				if ev.result == "ok" || ev.result == "warning" {
					if start > lastOK[vmid] {
						lastOK[vmid] = start
					}
				}
				events[vmid] = append(events[vmid], ev)
				if r, ok := lastRun[vmid]; !ok || start > r.time {
					lastRun[vmid] = &run{start, ev.result, ev.message, ev.duration, fmtBytes(ev.sizeBytes), upid}
				}
			}
		}
	}

	// ---- Backup-Dateien auf den Storages ----
	type archive struct {
		latest, size            int64
		count                   int
		verification, storageID string
	}
	archives := map[string]*archive{}
	if boolDefault(c.cfg.CheckStorage, true) {
		storages, err := api.list(ctx, "/cluster/resources", url.Values{"type": {"storage"}})
		if err != nil {
			errorf("Storages nicht lesbar: %v", err)
		}
		doneShared := map[string]bool{}
		seen := map[string]bool{}
		for _, st := range storages {
			if !contains(splitList(st.str("content")), "backup") || st.str("status") != "available" || !online[st.str("node")] {
				continue
			}
			sid, node := st.str("storage"), st.str("node")
			shared := st.str("shared") == "1" || st.str("plugintype") == "pbs"
			if shared {
				if doneShared[sid] {
					continue
				}
				doneShared[sid] = true
			}
			content, err := api.list(ctx, "/nodes/"+seg(node)+"/storage/"+seg(sid)+"/content", url.Values{"content": {"backup"}})
			if err != nil {
				errorf("Storage %s auf %s nicht lesbar: %v", sid, node, err)
				continue
			}
			for _, item := range content {
				key := item.str("volid")
				if !shared {
					key = node + "|" + key
				}
				if seen[key] || !item.has("vmid") {
					continue
				}
				seen[key] = true
				vmid := item.str("vmid")
				a := archives[vmid]
				if a == nil {
					a = &archive{}
					archives[vmid] = a
				}
				a.count++
				ctime := item.num("ctime")
				if ctime > a.latest {
					a.latest, a.size, a.storageID = ctime, item.num("size"), sid
					a.verification = item.sub("verification").str("state")
				}
				if ctime > 0 {
					events[vmid] = append(events[vmid], event{ts: ctime, result: "ok",
						message: fmt.Sprintf("Backup auf %s (%s)", sid, fmtBytes(item.num("size"))), source: "storage",
						ref: item.str("volid"), sizeBytes: item.num("size"), storage: sid,
						verification: item.sub("verification").str("state")})
				}
			}
		}
	}

	// ---- Ungesicherte Gäste laut Proxmox (ab PVE 6.4; fehlt -> eigene Auswertung) ----
	var notBackedUp map[string]bool
	if list, err := api.list(ctx, "/cluster/backup-info/not-backed-up", nil); err == nil {
		notBackedUp = map[string]bool{}
		for _, g := range list {
			notBackedUp[g.str("vmid")] = true
		}
	}

	// ---- Status pro Gast ----
	for _, res := range resources {
		vmid := res.str("vmid")
		if ignore[vmid] ||
			(res.str("template") == "1" && !c.cfg.IncludeTemplates) ||
			(res.str("status") != "running" && !boolDefault(c.cfg.IncludeStopped, true)) {
			continue
		}
		var covering, enabledJobs []obj
		for _, j := range jobs {
			if jobCovers(j, res) {
				covering = append(covering, j)
				if jobEnabled(j) {
					enabledJobs = append(enabledJobs, j)
				}
			}
		}
		r := lastRun[vmid]
		a := archives[vmid]
		if a == nil {
			a = &archive{}
		}
		newestOK := lastOK[vmid]
		if a.latest > newestOK {
			newestOK = a.latest
		}
		vmidInt, _ := strconv.Atoi(vmid)
		var specs []string
		for _, j := range enabledJobs {
			specs = append(specs, jobSchedule(j))
		}
		limit, limitFromSchedule := ageLimit(maxAge, specs, boolDefault(c.cfg.MaxAgeFromSchedule, true))
		if v, ok := cc.MaxAgeHoursVM[vmidInt]; ok {
			limit, limitFromSchedule = v, false
		}

		protected := len(enabledJobs) > 0
		if notBackedUp != nil {
			// Proxmox ist maßgeblich (kennt z. B. verschachtelte Pools); nur in deaktivierten
			// Jobs enthaltene Gäste gelten trotzdem als ungeschützt.
			protected = !notBackedUp[vmid] && (len(enabledJobs) > 0 || len(covering) == 0)
		}
		var reasons []string
		status := "ok"
		if !protected {
			status = "unprotected"
			if len(covering) > 0 {
				reasons = append(reasons, "Nur in deaktiviertem Job")
			} else {
				reasons = append(reasons, "In keinem Sicherungsjob enthalten")
			}
		}
		age := c.now.Unix() - newestOK
		switch {
		case r != nil && r.result == "error":
			status = "error"
			msg := r.message
			if msg == "" {
				msg = "siehe Task-Log"
			}
			reasons = append([]string{"Fehlgeschlagen: " + firstLine(msg)}, reasons...)
		case protected && newestOK == 0:
			status = "error"
			reasons = append(reasons, "Keine erfolgreiche Sicherung gefunden")
		case protected && age > int64(limit)*3600:
			status = "error"
			src := ""
			if limitFromSchedule {
				src = " laut Zeitplan"
			}
			reasons = append(reasons, fmt.Sprintf("Letzte erfolgreiche Sicherung vor %s (Grenze %d h%s)", fmtAge(age), limit, src))
		}
		if status == "ok" && r != nil && r.result == "warning" {
			status = "warning"
			msg := r.message
			if msg == "" {
				msg = "siehe Task-Log"
			}
			reasons = append(reasons, "Mit Warnungen: "+msg)
		}
		if a.verification == "failed" {
			if status == "ok" {
				status = "warning"
			}
			reasons = append(reasons, "Verifizierung fehlgeschlagen")
		}

		var nextRun int64
		var jobIDs []string
		for _, j := range covering {
			jobIDs = append(jobIDs, j.str("id"))
		}
		for _, j := range enabledJobs {
			if nr := j.num("next-run"); nr > 0 && (nextRun == 0 || nr < nextRun) {
				nextRun = nr
			}
		}
		typ := "CT"
		if res.str("type") == "qemu" {
			typ = "VM"
		}
		g := &Guest{
			VMID: vmidInt, Name: res.str("name"), Type: typ, Node: res.str("node"), Power: res.str("status"),
			Status: status, Reason: "Erfolgreich", RunningNow: running[vmid],
			LastSuccess: c.fmtTS(newestOK), LastSuccessTS: newestOK,
			ArchiveCount: a.count, Storage: a.storageID, Verification: a.verification,
			NextRun: c.fmtTS(nextRun), Jobs: strings.Join(jobIDs, ", "), Size: fmtBytes(a.size),
			events: events[vmid], protected: protected, limitHours: limit,
		}
		g.schedules = specs
		if len(reasons) > 0 {
			g.Reason = strings.Join(reasons, "; ")
		}
		if newestOK > 0 {
			g.Age = fmtAge(age)
		}
		if r != nil {
			g.LastRun, g.LastRunTS, g.LastResult, g.Duration, g.UPID = c.fmtTS(r.time), r.time, r.result, r.duration, r.upid
			if g.Size == "" {
				g.Size = r.size
			}
		}
		out.Guests = append(out.Guests, g)
	}
	sort.Slice(out.Guests, func(i, j int) bool {
		a, b := out.Guests[i], out.Guests[j]
		if statusOrder[a.Status] != statusOrder[b.Status] {
			return statusOrder[a.Status] < statusOrder[b.Status]
		}
		return a.VMID < b.VMID
	})
	return nil
}
