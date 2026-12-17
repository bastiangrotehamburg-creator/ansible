# proxmox-backup-report (Go)

Zentrale Übersicht der Proxmox-VE-Datensicherungen – **OK / Warnung / Fehler / Nicht geschützt** pro
VM/Container, mit Verlauf (Tagesleiste, Erfolgsquote, Trend). Gleiche Auswertung wie die Ansible-Rolle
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

**Als Dienst** mit eingebautem Webserver (systemd-Unit: `proxmox-backup-report.service`):

```bash
./proxmox-backup-report -config config.yaml -serve -listen :8080 -interval 1h
```

| URL | Inhalt |
|---|---|
| `/` | HTML-Übersicht |
| `/report.json` | aktueller Bericht |
| `/history.json` | Verlauf |
| `/health` | Zusammenfassung; HTTP 200 bei OK/Warnung, 503 bei Fehler – für Uptime Kuma, Icinga, Zabbix … |

Im Dienst-Modus wird nur bei einem Statuswechsel gemailt (und beim Start, wenn es Probleme gibt),
nicht bei jeder Abfrage. Die Dateien landen zusätzlich in `output_dir`. Der Webserver hat keine
Anmeldung: nur im internen Netz betreiben oder einen Reverse-Proxy mit Login davorsetzen.

Weitere Optionen: `-no-mail`, `-version`, `-help`. Alle Cluster werden parallel abgefragt; ist einer
nicht erreichbar, erscheint er als Fehler, die übrigen werden trotzdem ausgewertet.
