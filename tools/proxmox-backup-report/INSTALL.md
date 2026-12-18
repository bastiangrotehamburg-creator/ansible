# Installation unter dem Benutzer `kennzahlen`

Diese Anleitung installiert die Proxmox-Sicherungsübersicht als Dienst auf einem Linux-Server.
Das Programm läuft dauerhaft unter dem Benutzer **`kennzahlen`**, nicht als root. Nur die
Installation selbst braucht `sudo`.

> **Schreibweise:** Linux-Benutzernamen werden kleingeschrieben. Der Benutzer heißt `kennzahlen`;
> `Kennzahlen` mit großem K lehnen die meisten Distributionen ab.

## Übersicht: was wohin kommt

| Pfad | Inhalt | Besitzer | Rechte | `kennzahlen` darf |
|---|---|---|---|---|
| `/usr/local/bin/proxmox-backup-report` | Programm | root | 0755 | ausführen |
| `/etc/proxmox-backup-report/config.yaml` | Konfiguration | root, Gruppe kennzahlen | 0640 | lesen |
| `/etc/proxmox-backup-report/env` | Token-Secrets, Passwörter | root | 0600 | nichts (systemd gibt die Werte beim Start weiter) |
| `/etc/proxmox-backup-report/pve-root-ca.pem` | Proxmox-Zertifikat (optional) | root, Gruppe kennzahlen | 0640 | lesen |
| `/var/lib/proxmox-backup-report/` | Datenbank `backups.db`, Berichte | kennzahlen | 0750 | lesen und schreiben |
| `/etc/systemd/system/proxmox-backup-report.service` | Dienst | root | 0644 | – |

So kann der Dienst seine eigene Konfiguration und das Programm nicht verändern, und wer sich als
`kennzahlen` anmeldet, sieht die Token-Secrets nicht.

## 0. Voraussetzungen

- Linux-Server, VM oder LXC-Container mit **x86-64 (amd64)** und **systemd**, z. B. Debian 12 oder Ubuntu 24.04.
- Der Server erreicht jeden Proxmox-Cluster über **HTTPS Port 8006**.
- Ein Konto mit `sudo`-Rechten für die Installation.
- Die ZIP-Datei `proxmox-backup-report.zip`. Die fertige Programmdatei liegt darin unter `dist/`.

Auf dem Server muss nichts weiter installiert werden: Das Programm bringt Datenbank und Weboberfläche mit.

## 1. API-Token in Proxmox anlegen

Auf **einem Node je Cluster** als root. Der Proxmox-Benutzer `backupreport@pve` hat nichts mit dem
Linux-Benutzer `kennzahlen` zu tun; er existiert nur in Proxmox.

```bash
pveum user add backupreport@pve --comment "Backup-Übersicht Kennzahlen"
```

```bash
pveum acl modify / --users backupreport@pve --roles PVEAuditor
```

```bash
pveum user token add backupreport@pve report --privsep 0
```

Notiere dir die angezeigten Werte. Das **Secret wird nur einmal angezeigt**:

- Token-ID: `backupreport@pve!report`
- Secret: z. B. `0b4c3b4e-…`

**Optional, für Größe, Anzahl und Verifizierung der Backups:** Die Rolle PVEAuditor darf je nach
Proxmox-Version die Backup-Dateien auf PBS und anderen Storages nicht auflisten. Dann bleiben diese
Spalten leer; Status und Fehler funktionieren trotzdem, weil sie aus den Task-Logs kommen. Wer die
Spalten haben will, vergibt eine eigene Rolle:

```bash
pveum role add BackupReport --privs "Datastore.Audit Datastore.AllocateSpace VM.Audit VM.Backup Sys.Audit Pool.Audit"
```

```bash
pveum acl modify / --users backupreport@pve --roles BackupReport
```

`VM.Backup` erlaubt dem Token auch, Sicherungen zu starten. Das Programm selbst sendet nur
Lese-Anfragen. Wer das Recht nicht vergeben will, lässt diesen Schritt weg und setzt in der
Konfiguration `check_storage: false`.

## 2. Benutzer `kennzahlen` anlegen oder prüfen

Prüfen, ob es den Benutzer schon gibt:

```bash
id kennzahlen
```

**Gibt es ihn noch nicht**, als Systembenutzer ohne Anmeldung und ohne Home-Verzeichnis anlegen:

```bash
sudo useradd --system --user-group --no-create-home --home-dir /var/lib/proxmox-backup-report --shell /usr/sbin/nologin kennzahlen
```

**Gibt es ihn schon** (z. B. weil unter `kennzahlen` weitere Auswertungen laufen), bleibt er wie er
ist. Prüfe nur seine Hauptgruppe:

```bash
id -gn kennzahlen
```

Steht dort nicht `kennzahlen`, sondern z. B. `users`, ersetze in Schritt 5, 6 und 7 die Gruppe
`kennzahlen` durch diesen Namen und ändere in der Dienst-Datei die Zeile `Group=`.

## 3. Dateien auf den Server kopieren

Von deinem Rechner aus (`SERVER` und `ADMIN` ersetzen):

```bash
scp proxmox-backup-report.zip ADMIN@SERVER:/tmp/
```

Auf dem Server:

```bash
cd /tmp && unzip -o proxmox-backup-report.zip && cd proxmox-backup-report
```

Falls `unzip` fehlt: `sudo apt install unzip`.

Alle weiteren Befehle laufen in diesem Ordner `/tmp/proxmox-backup-report`.

## 4. Programm installieren

```bash
sudo install -m 0755 -o root -g root dist/proxmox-backup-report /usr/local/bin/
```

Prüfen:

```bash
proxmox-backup-report -version
```

## 5. Konfiguration anlegen

```bash
sudo install -d -m 0750 -o root -g kennzahlen /etc/proxmox-backup-report
```

```bash
sudo install -m 0640 -o root -g kennzahlen config.example.yaml /etc/proxmox-backup-report/config.yaml
```

```bash
sudoedit /etc/proxmox-backup-report/config.yaml
```

Das Mindeste, was du anpassen musst:

```yaml
timezone: Europe/Berlin

clusters:
  - name: Cluster Hamburg                       # frei wählbar, erscheint in der Oberfläche
    api_url: https://pve1.firma.local:8006      # ein Node des Clusters
    api_token_id: "backupreport@pve!report"
    api_token_secret: ${PVE_HAMBURG_TOKEN}      # Secret NICHT hier eintragen, siehe Schritt 7
    ca_file: /etc/proxmox-backup-report/pve-root-ca.pem   # siehe Schritt 6

output_dir: /var/lib/proxmox-backup-report      # so lassen: nur hier darf der Dienst schreiben

web:
  username: admin
  password: ${WEB_PASSWORD}
```

- Weitere Cluster bekommen je einen eigenen Block unter `clusters:` und eine eigene Variable,
  z. B. `${PVE_BERLIN_TOKEN}`.
- Die übrigen Einträge aus der Beispieldatei (Altersgrenze, Mail, Aufbewahrung) sind dort erklärt und
  können zunächst so bleiben. Den Beispiel-Cluster „Kunde Müller“ löschst du.
- Tippfehler in Optionsnamen führen beim Start zu einer Fehlermeldung; das ist gewollt.

## 6. Proxmox-Zertifikat hinterlegen

Proxmox verwendet meist ein selbst ausgestelltes Zertifikat. Damit die Verbindung trotzdem geprüft
wird, kopierst du die Proxmox-CA auf den Server, **einmal pro Cluster** (bei mehreren Clustern mit
eigenem Dateinamen, z. B. `pve-hamburg-ca.pem`):

```bash
scp root@PVE-NODE:/etc/pve/pve-root-ca.pem /tmp/pve-root-ca.pem
```

```bash
sudo install -m 0640 -o root -g kennzahlen /tmp/pve-root-ca.pem /etc/proxmox-backup-report/pve-root-ca.pem
```

- Die `api_url` muss dann den Namen verwenden, der im Proxmox-Zertifikat steht (meist den
  Hostnamen des Nodes, z. B. `pve1.firma.local`, keine IP-Adresse).
- Hat Proxmox ein offizielles Zertifikat (z. B. Let's Encrypt), entfällt dieser Schritt und die
  Zeile `ca_file`.
- Notlösung, falls es nicht klappt: statt `ca_file` die Zeile `validate_certs: false`. Dann wird das
  Zertifikat nicht geprüft.

## 7. Secrets hinterlegen

Die Datei ist nur für root lesbar. systemd liest sie beim Start und gibt die Werte an den Dienst weiter.

```bash
sudo install -m 0600 -o root -g root /dev/null /etc/proxmox-backup-report/env
```

```bash
sudoedit /etc/proxmox-backup-report/env
```

Inhalt, ein Eintrag pro Zeile, ohne Anführungszeichen und ohne Leerzeichen um das `=`:

```
PVE_HAMBURG_TOKEN=0b4c3b4e-hier-das-secret
WEB_PASSWORD=ein-langes-passwort
SMTP_PASSWORD=
```

Die Namen müssen genau zu den `${…}` in der `config.yaml` passen.

## 8. Dienst einrichten und starten

Die mitgelieferte Dienst-Datei ist bereits auf `User=kennzahlen` und `Group=kennzahlen` eingestellt.

```bash
sudo install -m 0644 -o root -g root proxmox-backup-report.service /etc/systemd/system/
```

```bash
sudo systemctl daemon-reload
```

```bash
sudo systemctl enable --now proxmox-backup-report
```

## 9. Prüfen

Läuft der Dienst?

```bash
systemctl status proxmox-backup-report
```

Läuft er unter `kennzahlen`? In der ersten Spalte muss `kennzahlen` stehen:

```bash
ps -o user:20,pid,cmd -C proxmox-backup-report
```

Was hat die erste Abfrage ergeben? Im Log steht eine Zeile „Abfrage: …“ mit den Zählern, darunter
pro Cluster etwa „Cluster Hamburg: 12 Task-Logs gelesen, 0 aus der Datenbank übernommen“ und
gegebenenfalls Fehlermeldungen (siehe Schritt 14):

```bash
sudo journalctl -u proxmox-backup-report -n 50
```

Ohne `sudo` meldet `journalctl` „No entries“ und den Hinweis auf die Gruppen `adm` und
`systemd-journal`: Normale Benutzer sehen die Meldungen von Diensten nicht. Wer das Log öfter ohne
`sudo` lesen will, kommt in die Gruppe `adm` (`sudo usermod -aG adm DEIN-BENUTZER`, danach neu anmelden).

Antwortet die Weboberfläche?

```bash
curl -s http://localhost:8080/health
```

Gehören die Daten `kennzahlen`?

```bash
sudo ls -l /var/lib/proxmox-backup-report/
```

Gleiche beim ersten Mal ein paar VMs mit der Proxmox-Oberfläche ab (Datacenter → Backup und die
Task-Liste der Nodes).

## 10. Weboberfläche öffnen

Im Browser: `http://SERVER:8080/`, Anmeldung mit `admin` und dem `WEB_PASSWORD` aus Schritt 7.

Die Oberfläche läuft **ohne HTTPS**: Das Passwort geht unverschlüsselt über das Netz. Betreibe sie
deshalb nur im internen Netz oder stelle einen Reverse-Proxy mit Zertifikat davor (nginx, Caddy, …).
Mit einer Firewall kannst du Port 8080 auf bestimmte Netze beschränken.

Für ein Monitoring (Zabbix, PRTG, Uptime Kuma, Icinga): `http://SERVER:8080/health` antwortet mit
HTTP 200, solange alle Sicherungen OK oder mit Warnung sind, und mit 503 bei einem Fehler. Diese
Adresse braucht keine Anmeldung.

## 11. Optional anpassen

**Abfrage-Intervall oder Port:** In `/etc/systemd/system/proxmox-backup-report.service` die Zeile
`ExecStart=` ändern (z. B. `-interval 30m` oder `-listen :9090`, unter 1024 geht nicht ohne root),
dann:

```bash
sudo systemctl daemon-reload && sudo systemctl restart proxmox-backup-report
```

**E-Mail:** In der `config.yaml` unter `mail:` `enabled: true` setzen, SMTP-Server, Absender und
Empfänger eintragen, das Passwort als `SMTP_PASSWORD` in die `env`-Datei. Der Dienst mailt nur, wenn
sich der Zustand ändert, nicht bei jeder Abfrage.

**Änderungen an `config.yaml` oder `env`** werden erst nach einem Neustart wirksam:

```bash
sudo systemctl restart proxmox-backup-report
```

## 12. Update auf eine neue Version

Neue ZIP wie in Schritt 3 entpacken, dann:

```bash
sudo install -m 0755 -o root -g root dist/proxmox-backup-report /usr/local/bin/
```

```bash
sudo systemctl restart proxmox-backup-report
```

Datenbank und Verlauf bleiben erhalten. Eine neue Version passt die Datenbank beim Start selbst an.

## 13. Datensicherung der Auswertung

Alles, was das Programm gesammelt hat, steckt in einer Datei:
`/var/lib/proxmox-backup-report/backups.db`. Für eine konsistente Kopie den Dienst kurz anhalten:

```bash
sudo systemctl stop proxmox-backup-report
```

```bash
sudo cp -a /var/lib/proxmox-backup-report/backups.db /root/backups-$(date +%F).db
```

```bash
sudo systemctl start proxmox-backup-report
```

## 14. Fehlersuche

Die Meldungen stehen in `sudo journalctl -u proxmox-backup-report -l --no-pager` (`-l`: lange Zeilen nicht abschneiden) und oben auf der Weboberfläche.

| Meldung | Ursache | Lösung |
|---|---|---|
| `api_url, api_token_id und api_token_secret sind Pflicht (bei ${VAR}: Umgebungsvariable gesetzt?)` | Variable fehlt oder ist falsch geschrieben | Namen in `env` und `config.yaml` vergleichen (Schritt 7) |
| `HTTP 401` | Token-ID oder Secret falsch | Token-ID mit `!report`, Secret neu eintragen |
| `HTTP 403` / `Permission check failed` | Token hat zu wenige Rechte | Schritt 1 wiederholen; `--privsep 0` beim Token |
| `x509: certificate signed by unknown authority` | Proxmox-CA fehlt | Schritt 6 |
| `x509: certificate is valid for pve1, not …` | `api_url` passt nicht zum Zertifikat | Hostnamen aus dem Zertifikat in `api_url` verwenden |
| `connection refused` / `timeout` | Proxmox nicht erreichbar | Netz, Firewall, Port 8006 prüfen: `curl -k https://pve1:8006` |
| `Letzte erfolgreiche Sicherung vor … (Grenze 26 h)` bei vielen VMs | Job läuft seltener als täglich und sein Zeitplan ist nicht auswertbar (z. B. monatlich), oder die VM hat eine feste Grenze | Zeitplan prüfen; feste Grenze per `max_age_hours_vm: {VMID: Stunden}` beim Cluster. Bei Zeitplänen wie `mon..fri 00:00` oder `sun 01:00` setzt das Programm die Grenze selbst („Grenze … laut Zeitplan“) |
| `Datenbank …: unable to open database file` oder `Ordner … nicht beschreibbar` | `output_dir` oder `database` zeigt z. B. auf `/etc/proxmox-backup-report` | `output_dir: /var/lib/proxmox-backup-report`, Zeilen `database:` und `history_file:` entfernen |
| `Ausgabe schreiben: … read-only file system` | `output_dir` zeigt nicht auf `/var/lib/proxmox-backup-report` | `output_dir` korrigieren |
| `bind: address already in use` | Port 8080 belegt | anderen Port in `ExecStart` (Schritt 11) |
| `Konfiguration: open /etc/proxmox-backup-report/config.yaml: permission denied` | `kennzahlen` darf Ordner oder Datei nicht lesen | `sudo chown root:kennzahlen /etc/proxmox-backup-report /etc/proxmox-backup-report/config.yaml`, Rechte 0750 bzw. 0640; testen mit `sudo -u kennzahlen head -3 /etc/proxmox-backup-report/config.yaml` |
| `Konfiguration: open …: no such file or directory` | Datei fehlt oder heißt anders | Schritt 5; Name genau `config.yaml` |
| `Start request repeated too quickly` | mehrere Fehlstarts hintereinander | Ursache beheben, dann `sudo systemctl reset-failed proxmox-backup-report && sudo systemctl restart proxmox-backup-report` |
| `user kennzahlen does not exist` / Status `217/USER` | Benutzer fehlt | Schritt 2 |
| Größe und Verifizierung leer | Token darf Storage-Inhalt nicht lesen | optionale Rolle in Schritt 1 oder `check_storage: false` |

## 15. Deinstallieren

```bash
sudo systemctl disable --now proxmox-backup-report
```

```bash
sudo rm /etc/systemd/system/proxmox-backup-report.service /usr/local/bin/proxmox-backup-report
```

```bash
sudo systemctl daemon-reload
```

Konfiguration und gesammelte Daten löschen (nicht rückgängig zu machen):

```bash
sudo rm -r /etc/proxmox-backup-report /var/lib/proxmox-backup-report
```

Den Benutzer `kennzahlen` nur entfernen, wenn er ausschließlich für dieses Programm angelegt wurde:

```bash
sudo userdel kennzahlen
```

In Proxmox das Token entfernen:

```bash
pveum user delete backupreport@pve
```
