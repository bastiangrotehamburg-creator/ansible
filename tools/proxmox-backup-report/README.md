# proxmox-backup-report (Go)

Zentrale Übersicht der Proxmox-VE-Datensicherungen – **OK / Warnung / Fehler / Nicht geschützt** pro
VM/Container, mit Verlauf, **Datenbank (SQLite), Weboberfläche und Auswertungen** (letzte Nacht,
Erfolgsquoten, häufigste Fehler, CSV-Export). Gleiche Auswertung wie die Ansible-Rolle
`roles/proxmox_backup_report`, aber als einzelne Binärdatei ohne Abhängigkeiten. `report.json` und
`history.json` sind zwischen beiden Varianten austauschbar – ein Umstieg behält den Verlauf.

Was ausgewertet wird, welche Rechte der API-Token braucht und wie die Status entstehen, steht im
[Haupt-README](../../README.md#proxmox-datensicherungen-übersicht).

## Bauen

```bash
go build -o proxmox-backup-report .
# statisch für einen anderen Linux-Server:
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/proxmox-backup-report .
go test ./...
```

## Benutzung

Konfiguration: `config.example.yaml` kopieren und anpassen. Token-Secrets als `${VAR}` eintragen und per
Umgebungsvariable übergeben (nur die Schreibweise `${VAR}` wird ersetzt, `$` in Passwörtern bleibt).
Unbekannte Optionen (Tippfehler) brechen mit Fehlermeldung ab.

**Einmaliger Lauf** (z. B. per Cron): schreibt `index.html`, `report.json`, `history.json`, schickt bei
Bedarf die E-Mail und gibt eine Zusammenfassung aus.

```bash
PVE_HAMBURG_TOKEN=... ./proxmox-backup-report -config config.yaml -fail-on-error
```

Exit-Codes: `0` ok, `1` Konfigurations-/Schreib-/Mailfehler, `2` Sicherung fehlgeschlagen oder
Cluster nicht erreichbar (nur mit `-fail-on-error` bzw. `fail_on_error: true`).

**Als Dienst mit Weboberfläche** (systemd-Unit: `proxmox-backup-report.service`):

```bash
./proxmox-backup-report -config config.yaml -serve -listen :8080 -interval 1h
```

Jede Abfrage wird in einer SQLite-Datenbank gespeichert (`backups.db`, eine Datei, kein Datenbankserver
nötig): jeder Sicherungslauf mit Ergebnis, Meldung, Dauer und Größe sowie jede Backup-Datei auf den
Storages. Proxmox kann danach alte Task-Logs und Backups löschen – die Auswertung bleibt erhalten
(Standard: 2 Jahre, `database_retention_days`). Auch der einmalige Lauf per Cron schreibt in die Datenbank.

| Seite | Inhalt |
|---|---|
| `/` Übersicht | **Letzte Nacht**: „41 / 43 gesichert“, Liste der fehlgeschlagenen und nicht gelaufenen VMs, die letzten 7 Nächte; darunter aktueller Status aller VMs mit Tagesleiste |
| `/auswertung` | Zeitraum 7–365 Tage, pro Cluster wählbar: Erfolgsquote, Trend pro Tag, Bewertung jeder Nacht, Tabelle aller VMs (Quote, Fehler, Ø Dauer, Ø Größe, letzter Fehler; sortierbar), **CSV-Export** für Excel |
| `/fehler` | alle fehlgeschlagenen Läufe und Warnungen im Zeitraum, **häufigste Fehlerursachen** zusammengefasst |
| `/vm?cluster=…&vmid=…` | Detailseite einer VM: Quote, Verlauf bis 90 Tage, Dauer der letzten Läufe, alle Läufe und Backups |
| `/bericht.html`, `/report.json`, `/history.json` | statischer Bericht (wie in der E-Mail) und Daten |
| `/health` | Zusammenfassung; HTTP 200 bei OK/Warnung, 503 bei Fehler – für Uptime Kuma, Icinga, Zabbix … (ohne Anmeldung) |

„Jetzt abfragen“ startet eine Abfrage sofort.

**Nacht-Prüfung:** Für jede VM mit aktivem Sicherungsjob zählt das Ergebnis im Nachtfenster (Standard:
gestern 18:00 bis heute 18:00, `night_start`). Gab es keinen Lauf, wird anhand des Job-Zeitplans
(z. B. `mon..fri 01:00`, `sat 02:00`, `daily`) entschieden: fällig → **nicht gelaufen**, nicht fällig →
**nicht geplant**. Monatliche Zeitpläne o. ä. lassen sich nicht sicher bewerten und erscheinen als „unklar“
(diese VMs fallen trotzdem über die Altersgrenze auf). Läuft eine Sicherung gerade, steht sie als „läuft gerade“.

**Anmeldung:** `web.username`/`web.password` setzen (HTTP Basic Auth). Ohne HTTPS wird das Passwort im
Klartext übertragen – im internen Netz betreiben oder einen Reverse-Proxy mit TLS davorsetzen.

Im Dienst-Modus wird nur bei einem Statuswechsel gemailt (und beim Start, wenn es Probleme gibt),
nicht bei jeder Abfrage.

Weitere Optionen: `-no-mail`, `-version`, `-help`. Alle Cluster werden parallel abgefragt; ist einer
nicht erreichbar, erscheint er als Fehler, die übrigen werden trotzdem ausgewertet.
