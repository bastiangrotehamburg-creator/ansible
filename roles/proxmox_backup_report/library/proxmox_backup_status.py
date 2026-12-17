#!/usr/bin/python
# -*- coding: utf-8 -*-
"""Ansible-Modul: Sicherungsstatus (vzdump) mehrerer Proxmox-VE-Cluster per API ermitteln."""

from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: proxmox_backup_status
short_description: Sicherungsstatus aller Gäste eines oder mehrerer Proxmox-VE-Cluster per API
description:
  - Fragt pro Cluster Gäste, Sicherungsjobs, vzdump-Tasks (inkl. Task-Log) und Backup-Dateien
    auf den Storages (auch Proxmox Backup Server) ab.
  - Ermittelt pro VM/Container einen Status ok, warning, error oder unprotected.
  - Liest nur, ändert nichts. Fehler eines Clusters brechen den Lauf nicht ab, sondern
    erscheinen im Ergebnis.
options:
  clusters:
    description: Liste der Cluster (name, api_url, api_token_id, api_token_secret, ...).
    type: list
    elements: dict
    required: true
  max_age_hours:
    description: Ältere letzte erfolgreiche Sicherung gilt als Fehler.
    type: int
    default: 26
  lookback_days:
    description: Wie viele Tage Task-Historie ausgewertet werden.
    type: int
    default: 7
  include_templates:
    type: bool
    default: false
  include_stopped:
    description: Gestoppte Gäste mit aufführen.
    type: bool
    default: true
  check_storage:
    description: Backup-Dateien auf den Storages auswerten (Alter, Größe, Verifizierung).
    type: bool
    default: true
  timeout:
    type: int
    default: 30
  history_file:
    description: Gespeicherter Verlauf (JSON), wird gelesen und mit den neuen Daten zusammengeführt
      zurückgegeben (Rückgabewert history). Schreiben übernimmt das Playbook.
    type: path
  history_days:
    description: Anzahl Tage in Tagesleiste und Trend.
    type: int
    default: 14
  history_retention_days:
    description: So lange bleiben Tage im gespeicherten Verlauf.
    type: int
    default: 90
"""

RETURN = r"""
report:
  description: Clusters mit Gästen, Zusammenfassung, Tagesverlauf und Fehlermeldungen.
  type: dict
  returned: always
history:
  description: Zusammengeführter Verlauf pro Gast und Tag (zum Speichern in history_file).
  type: dict
  returned: always
"""

import json
import os
import re
import time
from datetime import date, datetime, timedelta

from ansible.module_utils.basic import AnsibleModule
from ansible.module_utils.six.moves.urllib.parse import quote, urlencode
from ansible.module_utils.urls import open_url

STATUS_ORDER = {"error": 0, "warning": 1, "unprotected": 2, "ok": 3}

RE_START = re.compile(r"Starting Backup of VM (\d+)")
RE_FINISH = re.compile(r"Finished Backup of VM (\d+) \(([^)]*)\)")
RE_FAILED = re.compile(r"Backup of VM (\d+) failed - (.*)")
RE_SIZE = re.compile(r"(?:archive file size:|transferred) ([\d.]+ ?[KMGTP]?i?B)")


def fmt_ts(ts):
    if not ts:
        return ""
    return datetime.fromtimestamp(int(ts)).strftime("%d.%m.%Y %H:%M")


def fmt_age(seconds):
    if seconds is None:
        return ""
    hours = int(seconds // 3600)
    if hours < 48:
        return "%d h" % hours
    return "%d Tage" % (hours // 24)


def fmt_bytes(num):
    if not num:
        return ""
    num = float(num)
    for unit in ("B", "KiB", "MiB", "GiB", "TiB"):
        if num < 1024 or unit == "TiB":
            return ("%.0f %s" if unit == "B" else "%.1f %s") % (num, unit)
        num /= 1024.0
    return ""


class ProxmoxApi(object):
    def __init__(self, cluster, timeout):
        self.base = cluster["api_url"].rstrip("/")
        if not self.base.endswith("/api2/json"):
            self.base += "/api2/json"
        self.headers = {
            "Authorization": "PVEAPIToken=%s=%s"
            % (cluster["api_token_id"], cluster["api_token_secret"]),
            "Accept": "application/json",
        }
        self.validate_certs = cluster.get("validate_certs", True)
        self.ca_path = cluster.get("ca_path")
        self.timeout = timeout

    def get(self, path, params=None):
        url = self.base + path
        if params:
            url += "?" + urlencode(params)
        resp = open_url(
            url,
            method="GET",
            headers=self.headers,
            validate_certs=self.validate_certs,
            ca_path=self.ca_path,
            timeout=self.timeout,
        )
        return json.loads(resp.read().decode("utf-8")).get("data")


def parse_vzdump_log(lines):
    """Ergebnis pro VM aus einem vzdump-Task-Log: {vmid: {result, message, duration, size, warnings}}."""
    results = {}
    current = None
    for line in lines:
        text = line.get("t", "") if isinstance(line, dict) else str(line)
        m = RE_START.search(text)
        if m:
            current = m.group(1)
            results[current] = {"result": "running", "message": "", "duration": "", "size": "", "warnings": []}
            continue
        m = RE_FINISH.search(text)
        if m:
            entry = results.setdefault(m.group(1), {"warnings": [], "size": "", "message": ""})
            entry["result"] = "warning" if entry["warnings"] else "ok"
            entry["duration"] = m.group(2)
            current = None
            continue
        m = RE_FAILED.search(text)
        if m:
            entry = results.setdefault(m.group(1), {"warnings": [], "size": "", "duration": ""})
            entry["result"] = "error"
            entry["message"] = m.group(2).strip()
            current = None
            continue
        if current is None:
            continue
        m = RE_SIZE.search(text)
        if m:
            results[current]["size"] = m.group(1)
        elif text.startswith("WARN:") or text.startswith("WARNING:"):
            results[current]["warnings"].append(text.split(":", 1)[1].strip())
    return results


def task_result(status):
    """vzdump-Task-Status -> ok/warning/error/running."""
    if status is None or status == "":
        return "running"
    if status == "OK":
        return "ok"
    if status.startswith("WARNINGS"):
        return "warning"
    return "error"


def job_covers(job, guest):
    if job.get("node") and job["node"] != guest["node"]:
        return False
    vmid = str(guest["vmid"])
    if str(job.get("all", 0)) == "1":
        exclude = [x.strip() for x in str(job.get("exclude", "")).split(",") if x.strip()]
        return vmid not in exclude
    if job.get("pool"):
        return job["pool"] == guest.get("pool")
    vmids = [x.strip() for x in str(job.get("vmid", "")).split(",") if x.strip()]
    return vmid in vmids


def collect_cluster(cluster, params, now):
    api = ProxmoxApi(cluster, params["timeout"])
    out = {
        "name": cluster.get("name") or cluster["api_url"],
        "api_url": cluster["api_url"],
        "errors": [],
        "guests": [],
        "jobs": [],
    }
    max_age_h = int(cluster.get("max_age_hours") or params["max_age_hours"])
    overrides = dict((str(k), int(v)) for k, v in (cluster.get("max_age_hours_vm") or {}).items())
    ignore = set(str(x) for x in (cluster.get("ignore_vmids") or []))
    since = int(now - params["lookback_days"] * 86400)

    resources = api.get("/cluster/resources", {"type": "vm"}) or []
    nodes = api.get("/nodes") or []
    online_nodes = [n["node"] for n in nodes if n.get("status") == "online"]
    for n in nodes:
        if n.get("status") != "online":
            out["errors"].append("Node %s ist nicht erreichbar (%s)" % (n["node"], n.get("status", "unbekannt")))

    # ---- Sicherungsjobs ----
    try:
        jobs = api.get("/cluster/backup") or []
    except Exception as exc:  # noqa: BLE001
        jobs = []
        out["errors"].append("Sicherungsjobs nicht lesbar: %s" % exc)
    for job in jobs:
        out["jobs"].append({
            "id": job.get("id", ""),
            "enabled": str(job.get("enabled", 1)) != "0",
            "schedule": job.get("schedule") or job.get("starttime", ""),
            "storage": job.get("storage", ""),
            "comment": job.get("comment", ""),
            "next_run": fmt_ts(job.get("next-run")),
            "selection": "alle" if str(job.get("all", 0)) == "1" else (
                "Pool " + job["pool"] if job.get("pool") else job.get("vmid", "")),
        })

    # ---- vzdump-Tasks + Logs ----
    last_run = {}  # vmid -> dict (neuester Lauf)
    last_ok = {}  # vmid -> starttime des neuesten erfolgreichen Laufs
    events = {}  # vmid -> [(zeit, ergebnis, meldung, dauer)] für den Verlauf
    running = set()
    for node in online_nodes:
        try:
            tasks = api.get("/nodes/%s/tasks" % node, {
                "typefilter": "vzdump", "since": since, "limit": 1000, "source": "all"}) or []
        except Exception as exc:  # noqa: BLE001
            out["errors"].append("Tasks von Node %s nicht lesbar: %s" % (node, exc))
            continue
        for task in tasks:
            if task.get("type") != "vzdump":
                continue
            start = int(task.get("starttime", 0))
            status = task_result(task.get("status") if task.get("endtime") else None)
            try:
                log = api.get("/nodes/%s/tasks/%s/log" % (node, quote(task["upid"], safe="")),
                              {"limit": 100000}) or []
                per_vm = parse_vzdump_log(log)
            except Exception as exc:  # noqa: BLE001
                per_vm = {}
                out["errors"].append("Task-Log %s nicht lesbar: %s" % (task["upid"], exc))
            if not per_vm and task.get("id"):
                per_vm = {str(task["id"]): {"result": status, "message": task.get("status", ""),
                                            "duration": "", "size": "", "warnings": []}}
            for vmid, res in per_vm.items():
                result = res["result"]
                if result == "running" and status != "running":
                    # Task beendet, VM aber ohne Abschluss-Zeile -> Status des Tasks übernehmen
                    result = "error" if status == "error" else status
                    res["message"] = res["message"] or task.get("status", "")
                if result == "running":
                    running.add(vmid)
                    continue
                if result in ("ok", "warning"):
                    last_ok[vmid] = max(last_ok.get(vmid, 0), start)
                events.setdefault(vmid, []).append(
                    (start, result, res["message"] or "; ".join(res["warnings"][:3]), res.get("duration", ""), "task"))
                if vmid not in last_run or start > last_run[vmid]["time"]:
                    last_run[vmid] = {
                        "time": start,
                        "result": result,
                        "message": res["message"] or "; ".join(res["warnings"][:3]),
                        "duration": res.get("duration", ""),
                        "size": res.get("size", ""),
                        "node": node,
                        "upid": task["upid"],
                    }

    # ---- Backup-Dateien auf Storages ----
    archives = {}  # vmid -> {latest, count, size, verification}
    if params["check_storage"]:
        try:
            storages = api.get("/cluster/resources", {"type": "storage"}) or []
        except Exception as exc:  # noqa: BLE001
            storages = []
            out["errors"].append("Storages nicht lesbar: %s" % exc)
        done_shared = set()
        seen = set()
        for st in storages:
            if "backup" not in str(st.get("content", "")).split(","):
                continue
            if st.get("status") != "available" or st.get("node") not in online_nodes:
                continue
            sid = st.get("storage")
            if str(st.get("shared", 0)) == "1" or st.get("plugintype") == "pbs":
                if sid in done_shared:
                    continue
                done_shared.add(sid)
            try:
                content = api.get("/nodes/%s/storage/%s/content" % (st["node"], quote(sid, safe="")),
                                  {"content": "backup"}) or []
            except Exception as exc:  # noqa: BLE001
                out["errors"].append("Storage %s auf %s nicht lesbar: %s" % (sid, st["node"], exc))
                continue
            for item in content:
                key = (st["node"] if str(st.get("shared", 0)) != "1" else "", item.get("volid"))
                if key in seen or item.get("vmid") is None:
                    continue
                seen.add(key)
                vmid = str(item["vmid"])
                entry = archives.setdefault(vmid, {"latest": 0, "count": 0, "size": 0,
                                                   "verification": "", "storage": ""})
                entry["count"] += 1
                if item.get("ctime"):
                    events.setdefault(vmid, []).append(
                        (int(item["ctime"]), "ok", "Backup auf %s (%s)" % (sid, fmt_bytes(item.get("size"))), "",
                         "storage"))
                if int(item.get("ctime", 0)) > entry["latest"]:
                    entry["latest"] = int(item.get("ctime", 0))
                    entry["size"] = item.get("size", 0)
                    entry["storage"] = sid
                    entry["verification"] = (item.get("verification") or {}).get("state", "")

    # ---- Ungesicherte Gäste laut Proxmox ----
    not_backed_up = None
    try:
        not_backed_up = set(str(g["vmid"]) for g in (api.get("/cluster/backup-info/not-backed-up") or []))
    except Exception:  # noqa: BLE001
        pass  # ältere PVE-Versionen oder fehlende Rechte: eigene Auswertung reicht

    # ---- Status pro Gast ----
    for res in resources:
        vmid = str(res.get("vmid"))
        if vmid in ignore:
            continue
        if str(res.get("template", 0)) == "1" and not params["include_templates"]:
            continue
        if res.get("status") != "running" and not params["include_stopped"]:
            continue
        covering = [j for j in jobs if job_covers(j, res)]
        enabled_jobs = [j for j in covering if str(j.get("enabled", 1)) != "0"]
        run = last_run.get(vmid)
        arch = archives.get(vmid, {})
        newest_ok = max(last_ok.get(vmid, 0), arch.get("latest", 0))
        age = (now - newest_ok) if newest_ok else None
        limit_h = overrides.get(vmid, max_age_h)

        if not_backed_up is not None:
            # Proxmox selbst ist maßgeblich (kennt z. B. verschachtelte Pools); nur in
            # deaktivierten Jobs enthaltene Gäste gelten trotzdem als ungeschützt.
            protected = vmid not in not_backed_up and (bool(enabled_jobs) or not covering)
        else:
            protected = bool(enabled_jobs)
        reasons = []
        status = "ok"
        if not protected:
            status = "unprotected"
            reasons.append("Nur in deaktiviertem Job" if covering else "In keinem Sicherungsjob enthalten")
        if run and run["result"] == "error":
            status = "error"
            reasons.insert(0, "Fehlgeschlagen: %s" % (run["message"] or "siehe Task-Log"))
        elif protected and age is None:
            status = "error"
            reasons.append("Keine erfolgreiche Sicherung gefunden")
        elif protected and age > limit_h * 3600:
            status = "error"
            reasons.append("Letzte erfolgreiche Sicherung vor %s (Grenze %d h)" % (fmt_age(age), limit_h))
        if status == "ok" and run and run["result"] == "warning":
            status = "warning"
            reasons.append("Mit Warnungen: %s" % (run["message"] or "siehe Task-Log"))
        if arch.get("verification") == "failed":
            if status == "ok":
                status = "warning"
            reasons.append("Verifizierung fehlgeschlagen")

        next_runs = sorted(j["next-run"] for j in enabled_jobs if j.get("next-run"))
        out["guests"].append({
            "vmid": int(vmid),
            "name": res.get("name", ""),
            "type": "VM" if res.get("type") == "qemu" else "CT",
            "node": res.get("node", ""),
            "power": res.get("status", ""),
            "status": status,
            "reason": "; ".join(reasons) if reasons else "Erfolgreich",
            "running_now": vmid in running,
            "last_run": fmt_ts(run["time"]) if run else "",
            "last_run_ts": run["time"] if run else 0,
            "last_result": run["result"] if run else "",
            "duration": run["duration"] if run else "",
            "last_success": fmt_ts(newest_ok),
            "last_success_ts": newest_ok,
            "age": fmt_age(age),
            "size": fmt_bytes(arch.get("size")) or (run["size"] if run else ""),
            "archive_count": arch.get("count", 0),
            "storage": arch.get("storage", ""),
            "verification": arch.get("verification", ""),
            "next_run": fmt_ts(next_runs[0]) if next_runs else "",
            "jobs": ", ".join(j.get("id", "") for j in covering),
            "upid": run["upid"] if run else "",
            "events": events.get(vmid, []),
        })

    out["guests"].sort(key=lambda g: (STATUS_ORDER[g["status"]], g["vmid"]))
    return out


WEEKDAYS = ["Mo", "Di", "Mi", "Do", "Fr", "Sa", "So"]
RESULT_LABEL = {"ok": "Erfolgreich", "warning": "Mit Warnungen", "error": "Fehlgeschlagen",
                "none": "Keine Sicherung"}


def day_of(ts):
    return datetime.fromtimestamp(int(ts)).strftime("%Y-%m-%d")


def load_history(path):
    """Gespeicherten Verlauf lesen; fehlende/kaputte Datei -> leerer Verlauf."""
    if path and os.path.isfile(path):
        try:
            with open(path) as handle:
                data = json.load(handle)
            if isinstance(data.get("guests"), dict):
                return data
        except (ValueError, OSError):
            pass
    return {"version": 1, "guests": {}}


def merge_history(history, clusters, retention_days, today):
    """Ereignisse der aktuellen Abfrage in den Verlauf übernehmen.

    Pro Tag gilt der letzte Task-Lauf; eine Backup-Datei zählt nur für Tage ohne Task-Ergebnis
    (z. B. wenn Proxmox das Task-Log schon gelöscht hat).
    """
    for cluster in clusters:
        for guest in cluster["guests"]:
            key = "%s|%s" % (cluster["name"], guest["vmid"])
            entry = history["guests"].setdefault(key, {"days": {}})
            entry.update({"cluster": cluster["name"], "vmid": guest["vmid"], "name": guest["name"]})
            for ts, result, message, duration, source in guest.pop("events", []):
                day = day_of(ts)
                current = entry["days"].get(day)
                if current is not None:
                    current_is_task = current.get("s", "task") == "task"
                    if current_is_task and source != "task":
                        continue
                    if current_is_task == (source == "task") and ts < current["t"]:
                        continue
                entry["days"][day] = {"t": int(ts), "r": result, "m": (message or "")[:300], "d": duration, "s": source}
    cutoff = (today - timedelta(days=retention_days)).strftime("%Y-%m-%d")
    for key in list(history["guests"]):
        days = history["guests"][key]["days"]
        for day in [d for d in days if d < cutoff]:
            del days[day]
        if not days:
            del history["guests"][key]
    return history


def apply_history(history, clusters, window_days, today):
    """Tagesleiste pro Gast und Tagestrend pro Cluster/gesamt berechnen."""
    window = [today - timedelta(days=i) for i in range(window_days - 1, -1, -1)]
    columns = [{"date": d.strftime("%Y-%m-%d"), "label": "%s %s" % (WEEKDAYS[d.weekday()], d.strftime("%d.%m."))}
               for d in window]
    overall = [{"date": c["date"], "label": c["label"], "ok": 0, "warning": 0, "error": 0, "none": 0}
               for c in columns]
    for cluster in clusters:
        trend = [dict(t, ok=0, warning=0, error=0, none=0) for t in overall]
        for guest in cluster["guests"]:
            days = history["guests"].get("%s|%s" % (cluster["name"], guest["vmid"]), {}).get("days", {})
            strip, runs, good = [], 0, 0
            for idx, col in enumerate(columns):
                entry = days.get(col["date"])
                result = entry["r"] if entry else "none"
                if entry:
                    runs += 1
                    good += result in ("ok", "warning")
                title = "%s: %s" % (col["label"], RESULT_LABEL[result])
                if entry and entry.get("m") and result != "ok":
                    title += " – " + entry["m"]
                elif entry and entry.get("d"):
                    title += " (%s)" % entry["d"]
                strip.append({"date": col["date"], "r": result, "title": title})
                if guest["status"] != "unprotected":
                    trend[idx][result] += 1
                    overall[idx][result] += 1
            guest["history"] = strip
            guest["success_rate"] = "%d/%d" % (good, runs) if runs else ""
        cluster["trend"] = trend
    return overall


def summarize(guests, errors):
    summary = {"total": len(guests), "ok": 0, "warning": 0, "error": 0, "unprotected": 0,
               "cluster_errors": len(errors)}
    for g in guests:
        summary[g["status"]] += 1
    if summary["error"] or errors:
        summary["state"] = "error"
    elif summary["warning"] or summary["unprotected"]:
        summary["state"] = "warning"
    else:
        summary["state"] = "ok"
    return summary


def run_module():
    module = AnsibleModule(
        argument_spec=dict(
            clusters=dict(type="list", elements="dict", required=True, options=dict(
                name=dict(type="str"),
                api_url=dict(type="str", required=True),
                api_token_id=dict(type="str", required=True),
                api_token_secret=dict(type="str", required=True, no_log=True),
                validate_certs=dict(type="bool", default=True),
                ca_path=dict(type="path"),
                max_age_hours=dict(type="int"),
                max_age_hours_vm=dict(type="dict", default={}),
                ignore_vmids=dict(type="list", elements="int", default=[]),
            )),
            max_age_hours=dict(type="int", default=26),
            lookback_days=dict(type="int", default=7),
            include_templates=dict(type="bool", default=False),
            include_stopped=dict(type="bool", default=True),
            check_storage=dict(type="bool", default=True),
            timeout=dict(type="int", default=30),
            history_file=dict(type="path"),
            history_days=dict(type="int", default=14),
            history_retention_days=dict(type="int", default=90),
        ),
        supports_check_mode=True,
    )
    now = time.time()
    clusters = []
    for cluster in module.params["clusters"]:
        try:
            data = collect_cluster(cluster, module.params, now)
        except Exception as exc:  # noqa: BLE001
            data = {"name": cluster.get("name") or cluster["api_url"], "api_url": cluster["api_url"],
                    "errors": ["API nicht erreichbar oder Zugriff verweigert: %s" % exc],
                    "guests": [], "jobs": []}
        data["summary"] = summarize(data["guests"], data["errors"])
        clusters.append(data)

    today = date.fromtimestamp(now)
    history = merge_history(load_history(module.params["history_file"]), clusters,
                            max(module.params["history_retention_days"], module.params["history_days"]), today)
    trend = apply_history(history, clusters, module.params["history_days"], today)

    all_guests = [g for c in clusters for g in c["guests"]]
    all_errors = [e for c in clusters for e in c["errors"]]
    report = {
        "generated": datetime.fromtimestamp(now).strftime("%d.%m.%Y %H:%M"),
        "generated_ts": int(now),
        "max_age_hours": module.params["max_age_hours"],
        "summary": summarize(all_guests, all_errors),
        "history_days": module.params["history_days"],
        "trend": trend,
        "clusters": clusters,
    }
    history["updated"] = report["generated"]
    module.exit_json(changed=False, report=report, history=history)


def main():
    run_module()


if __name__ == "__main__":
    main()
