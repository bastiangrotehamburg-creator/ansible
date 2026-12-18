# proxmox-backup-report (Go)

Zentrale Übersicht der Proxmox-VE-Datensicherungen – **OK / Warnung / Fehler / Nicht geschützt** pro
VM/Container, mit Verlauf, **Datenbank (SQLite), Weboberfläche und Auswertungen** (letzte Nacht,
Erfolgsquoten, häufigste Fehler, CSV-Export). Eine einzelne Binärdatei ohne Abhängigkeiten; spricht die
Proxmox-API per HTTPS + API-Token an (kein SSH, kein Agent auf den Nodes).

## Was ausgewertet wird

Pro Cluster genügt ein Node; alle Cluster werden parallel abgefragt.

| Quelle (API) | Ergebnis |
|---|---|
| `/cluster/resources`, `/nodes` | alle VMs/CTs, Node offline → Cluster-Problem |
| `/cluster/backup`, `/cluster/backup-info/not-backed-up` | Gast in keinem (aktiven) Job → *Nicht geschützt*, Zeitplan, nächster Lauf |
| `/nodes/<node>/tasks` + Task-Log | Ergebnis **pro Gast** jedes Laufs, Fehlermeldung, Warnungen, Dauer |
| `/nodes/<node>/storage/<id>/content` | Backup-Dateien (auch PBS): Alter, Größe, Anzahl, Verifizierung |

**Status:** letzter Lauf fehlgeschlagen oder letzte erfolgreiche Sicherung älter als `max_age_hours`
(Standard 26 h, pro Cluster/VM einstellbar) → **Fehler**; Lauf mit Warnungen oder Verifizierung
fehlgeschlagen → **Warnung**. Ist ein Cluster nicht erreichbar, erscheint er als Fehler, die übrigen werden
trotzdem ausgewertet. Im Verlauf zählt pro Tag der letzte Lauf; ein Task-Ergebnis hat Vorrang vor einer
Backup-Datei.

## API-Token anlegen

Auf einem Node je Cluster, nur Leserechte:

```bash
pveum user add backupreport@pve --comment "Backup-Übersicht"
pveum acl modify / --users backupreport@pve --roles PVEAuditor
pveum user token add backupreport@pve report --privsep 0
```

Beim Auflisten von Backup-Dateien auf einem Storage prüft Proxmox je nach Version zusätzliche Rechte
(`Datastore.AllocateSpace` auf dem Storage, `VM.Backup` auf den Gästen). Fehlen sie, bleiben Größe,
Anzahl und Verifizierung leer; Status und Fehler kommen dann allein aus den Task-Logs. Wer das nicht
vergeben will, setzt `check_storage: false`.

## Bauen

```bash
go build -o proxmox-backup-report .
# statisch für einen anderen Linux-Server:
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/proxmox-backup-report .
go test ./...
```

## Installation auf einem Server

Das Programm läuft als eigener Systembenutzer `backupreport` ohne Anmelde-Shell, **nicht als root**.
Nur die Installation selbst (Dateien kopieren, Dienst einrichten) braucht root bzw. `sudo`.
Port 8080 liegt über 1024, dafür sind keine besonderen Rechte nötig.

```bash
# 1. Systembenutzer anlegen (ohne Login, ohne Home-Verzeichnis)
sudo useradd --system --user-group --no-create-home --home-dir /var/lib/proxmox-backup-report \
  --shell /usr/sbin/nologin backupreport

# 2. Programm (gehört root, der Dienst-Benutzer kann es nur ausführen, nicht ändern)
sudo install -m 0755 -o root -g root dist/proxmox-backup-report /usr/local/bin/

# 3. Konfiguration: lesbar für backupreport, änderbar nur durch root
sudo install -d -m 0750 -o root -g backupreport /etc/proxmox-backup-report
sudo install -m 0640 -o root -g backupreport config.example.yaml /etc/proxmox-backup-report/config.yaml
sudoedit /etc/proxmox-backup-report/config.yaml

# 4. Secrets: nur root kann sie lesen; systemd übergibt sie dem Dienst beim Start
sudo install -m 0600 -o root -g root /dev/null /etc/proxmox-backup-report/env
sudoedit /etc/proxmox-backup-report/env
#   PVE_HAMBURG_TOKEN=...
#   WEB_PASSWORD=...

# 5. Dienst einrichten und starten
sudo install -m 0644 proxmox-backup-report.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now proxmox-backup-report
systemctl status proxmox-backup-report
journalctl -u proxmox-backup-report -f
```

Datenbank und Berichte liegen in `/var/lib/proxmox-backup-report` (gehört `backupreport`, Rechte 0750).
`output_dir` in der Konfiguration muss auf diesen Ordner zeigen – der Dienst darf sonst nirgends schreiben.
Eine CA-Datei für selbstsignierte Proxmox-Zertifikate (`ca_file`) legst du nach
`/etc/proxmox-backup-report/` (Rechte 0644 oder 0640 mit Gruppe `backupreport`).

Prüfen, unter welchem Benutzer der Dienst läuft:

```bash
ps -o user,pid,cmd -C proxmox-backup-report
```

**Update:** neue Datei wie in Schritt 2 installieren, dann `sudo systemctl restart proxmox-backup-report`.
Die Datenbank bleibt erhalten.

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

Das Log eines Sicherungs-Tasks wird nur einmal gelesen: Ist der Task beendet und sein Ergebnis
vollständig gespeichert, übernimmt jede weitere Abfrage es aus der Datenbank. Neu gelesen werden nur
neue Tasks, noch laufende Tasks und Tasks, deren Log beim letzten Mal nicht lesbar war. Die Ausgabe
zeigt pro Cluster „x Task-Logs gelesen, y aus der Datenbank übernommen“.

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
