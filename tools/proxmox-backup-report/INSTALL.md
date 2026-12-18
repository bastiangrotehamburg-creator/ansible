# Installation unter dem Benutzer `kennzahlen`

Diese Anleitung installiert die Proxmox-Sicherungsübersicht als Dienst auf einem Linux-Server.
Das Programm läuft dauerhaft unter dem Benutzer **`kennzahlen`**, nicht als root. Nur die
Installation selbst braucht `sudo`.

Es gibt zwei fertige Pakete, die dasselbe tun:

| Datei | für | Installieren / Aktualisieren | Entfernen |
|---|---|---|---|
| `proxmox-backup-report_<version>_amd64.deb` | Debian, Ubuntu | `sudo apt install ./proxmox-backup-report_<version>_amd64.deb` | `sudo apt remove proxmox-backup-report` |
| `proxmox-backup-report-<version>-linux-amd64.tar.gz` | andere Distributionen mit systemd | `sudo ./install.sh` | `sudo ./install.sh uninstall` |

Beide legen den Benutzer `kennzahlen` an (falls nötig), richten Ordner, Rechte und Dienst ein und
lassen eine vorhandene Konfiguration bei Updates unangetastet. Sie korrigieren die Rechte von
Konfiguration und Zertifikaten und warnen bei typischen Fehlern (z. B. `output_dir` an der falschen Stelle).

> **Schreibweise:** Linux-Benutzernamen werden kleingeschrieben. Der Benutzer heißt `kennzahlen`;
> `Kennzahlen` mit großem K lehnen die meisten Distributionen ab.

## Übersicht: was wohin kommt

| Pfad | Inhalt | Besitzer | Rechte | `kennzahlen` darf |
|---|---|---|---|---|
| `/usr/bin/proxmox-backup-report` | Programm | root | 0755 | ausführen |
| `/etc/proxmox-backup-report/config.yaml` | Konfiguration | root, Gruppe kennzahlen | 0640 | lesen |
| `/etc/proxmox-backup-report/env` | Token-Secrets, Passwörter | root | 0600 | nichts (systemd gibt die Werte beim Start weiter) |
| `/etc/proxmox-backup-report/pve-root-ca.pem` | Proxmox-Zertifikat (optional) | root, Gruppe kennzahlen | 0640 | lesen |
| `/var/lib/proxmox-backup-report/` | Datenbank `backups.db`, Berichte | kennzahlen | 0750 | lesen und schreiben |
| `/lib/systemd/system/proxmox-backup-report.service` (.deb) bzw. `/etc/systemd/system/…` (install.sh) | Dienst | root | 0644 | – |

So kann der Dienst seine eigene Konfiguration und das Programm nicht verändern, und wer sich als
`kennzahlen` anmeldet, sieht die Token-Secrets nicht.

## 0. Voraussetzungen

- Linux-Server, VM oder LXC-Container mit **x86-64 (amd64)** und **systemd**, z. B. Debian 12 oder Ubuntu 24.04.
- Der Server erreicht jeden Proxmox-Cluster über **HTTPS Port 8006**.
- Ein Konto mit `sudo`-Rechten für die Installation.
- Eines der beiden Pakete (siehe oben).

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

## 2. Paket installieren

Paket auf den Server kopieren (von deinem Rechner aus, `SERVER` und `ADMIN` ersetzen):

```bash
scp proxmox-backup-report_*_amd64.deb ADMIN@SERVER:/tmp/
```

**Debian / Ubuntu**, auf dem Server:

```bash
sudo apt install /tmp/proxmox-backup-report_*_amd64.deb
```

**Andere Distributionen:** stattdessen das `.tar.gz` kopieren und auf dem Server:

```bash
cd /tmp && tar xzf proxmox-backup-report-*-linux-amd64.tar.gz && cd proxmox-backup-report-*-linux-amd64
```

```bash
sudo ./install.sh
```

Bei einer Neuinstallation endet die Ausgabe mit den nächsten Schritten; der Dienst ist eingerichtet,
startet aber erst, wenn die Konfiguration ausgefüllt ist:

```
proxmox-backup-report: Benutzer kennzahlen angelegt
proxmox-backup-report: Beispielkonfiguration angelegt: /etc/proxmox-backup-report/config.yaml
proxmox-backup-report: Secrets-Datei angelegt: /etc/proxmox-backup-report/env
proxmox-backup-report: Dienst eingerichtet, aber noch nicht gestartet.
```

Gibt es den Benutzer `kennzahlen` schon (z. B. weil darunter weitere Auswertungen laufen), bleibt er
unverändert; der Dienst läuft dann mit der Gruppe `kennzahlen`, die bei Bedarf angelegt wird.

**War das Programm vorher von Hand installiert** (Programm in `/usr/local/bin`, eigene Dienst-Datei
in `/etc/systemd/system`), räumt das Paket das selbst auf: Die alte Programmdatei wird entfernt, die
alte Dienst-Datei nach `proxmox-backup-report.service.vor-paket` verschoben. Konfiguration, Secrets und
Datenbank bleiben erhalten, und der Dienst wird direkt neu gestartet.

## 3. Konfiguration ausfüllen

Das Paket hat eine Beispielkonfiguration angelegt (Vorlage auch unter
`/usr/share/proxmox-backup-report/config.example.yaml`):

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
    api_token_secret: ${PVE_HAMBURG_TOKEN}      # Secret NICHT hier eintragen, siehe Schritt 5
    ca_file: /etc/proxmox-backup-report/pve-root-ca.pem   # siehe Schritt 4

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

## 4. Proxmox-Zertifikat hinterlegen

Proxmox verwendet meist ein selbst ausgestelltes Zertifikat. Damit die Verbindung trotzdem geprüft
wird, kopierst du die Proxmox-CA auf den Server, **einmal pro Cluster** (bei mehreren Clustern mit
eigenem Dateinamen, z. B. `pve-hamburg-ca.pem`):

```bash
scp root@PVE-NODE:/etc/pve/pve-root-ca.pem /tmp/pve-root-ca.pem
```

```bash
sudo install -m 0640 -o root -g kennzahlen /tmp/pve-root-ca.pem /etc/proxmox-backup-report/pve-root-ca.pem
```

- Liegt die Datei schon dort, aber mit anderen Rechten: Ein erneuter Aufruf des Pakets (Schritt 10)
  setzt die Rechte aller `.pem`/`.crt` in `/etc/proxmox-backup-report` richtig.
- Die `api_url` muss dann den Namen verwenden, der im Proxmox-Zertifikat steht (meist den
  Hostnamen des Nodes, z. B. `pve1.firma.local`, keine IP-Adresse).
- Hat Proxmox ein offizielles Zertifikat (z. B. Let's Encrypt), entfällt dieser Schritt und die
  Zeile `ca_file`.
- Notlösung, falls es nicht klappt: statt `ca_file` die Zeile `validate_certs: false`. Dann wird das
  Zertifikat nicht geprüft.

## 5. Secrets eintragen

Die Datei hat das Paket angelegt; sie ist nur für root lesbar. systemd liest sie beim Start und gibt
die Werte an den Dienst weiter.

```bash
sudoedit /etc/proxmox-backup-report/env
```

Ein Eintrag pro Zeile, ohne Anführungszeichen und ohne Leerzeichen um das `=`:

```
PVE_HAMBURG_TOKEN=0b4c3b4e-hier-das-secret
WEB_PASSWORD=ein-langes-passwort
SMTP_PASSWORD=
```

Die Namen müssen genau zu den `${…}` in der `config.yaml` passen.

## 6. Dienst starten

Der Dienst ist bereits eingerichtet und startet künftig automatisch mit dem Server. Jetzt einmal starten:

```bash
sudo systemctl restart proxmox-backup-report
```

## 7. Prüfen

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
gegebenenfalls Fehlermeldungen (siehe Schritt 12):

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

## 8. Weboberfläche öffnen

Im Browser: `http://SERVER:8080/`, Anmeldung mit `admin` und dem `WEB_PASSWORD` aus Schritt 5.

Die Oberfläche läuft **ohne HTTPS**: Das Passwort geht unverschlüsselt über das Netz. Betreibe sie
deshalb nur im internen Netz oder stelle einen Reverse-Proxy mit Zertifikat davor (nginx, Caddy, …).
Mit einer Firewall kannst du Port 8080 auf bestimmte Netze beschränken.

Für ein Monitoring (Zabbix, PRTG, Uptime Kuma, Icinga): `http://SERVER:8080/health` antwortet mit
HTTP 200, solange alle Sicherungen OK oder mit Warnung sind, und mit 503 bei einem Fehler. Diese
Adresse braucht keine Anmeldung.

## 9. Optional anpassen

**Abfrage-Intervall oder Port:** Nicht die Dienst-Datei selbst ändern (ein Update überschreibt sie),
sondern eine Ergänzung anlegen, die Updates überdauert:

```bash
sudo systemctl edit proxmox-backup-report
```

Im Editor eintragen (die leere `ExecStart=`-Zeile ist nötig, sie löscht den alten Wert), z. B. für
Port 9090 und Abfrage alle 30 Minuten; Ports unter 1024 gehen nicht ohne root:

```ini
[Service]
ExecStart=
ExecStart=/usr/bin/proxmox-backup-report -config /etc/proxmox-backup-report/config.yaml -serve -listen :9090 -interval 30m
```

Speichern, dann:

```bash
sudo systemctl restart proxmox-backup-report
```

**E-Mail:** In der `config.yaml` unter `mail:` `enabled: true` setzen, SMTP-Server, Absender und
Empfänger eintragen, das Passwort als `SMTP_PASSWORD` in die `env`-Datei. Der Dienst mailt nur, wenn
sich der Zustand ändert, nicht bei jeder Abfrage.

**Änderungen an `config.yaml` oder `env`** werden erst nach einem Neustart wirksam:

```bash
sudo systemctl restart proxmox-backup-report
```

## 10. Update auf eine neue Version

Neues Paket wie in Schritt 2 kopieren und installieren, also

```bash
sudo apt install /tmp/proxmox-backup-report_*_amd64.deb
```

bzw. im entpackten Ordner `sudo ./install.sh`. Der Dienst wird dabei neu gestartet; am Ende steht
„Dienst läuft (Version …)“ oder die Fehlermeldung. Konfiguration, Secrets, Datenbank und Verlauf
bleiben erhalten; eine neue Version passt die Datenbank beim Start selbst an.

Installierte Version anzeigen:

```bash
proxmox-backup-report -version
```

## 11. Datensicherung der Auswertung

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

## 12. Fehlersuche

Die Meldungen stehen in `sudo journalctl -u proxmox-backup-report -l --no-pager` (`-l`: lange Zeilen nicht abschneiden) und oben auf der Weboberfläche.

| Meldung | Ursache | Lösung |
|---|---|---|
| `api_url, api_token_id und api_token_secret sind Pflicht (bei ${VAR}: Umgebungsvariable gesetzt?)` | Variable fehlt oder ist falsch geschrieben | Namen in `env` und `config.yaml` vergleichen (Schritt 5) |
| `HTTP 401` | Token-ID oder Secret falsch | Token-ID mit `!report`, Secret neu eintragen |
| `HTTP 403` / `Permission check failed` | Token hat zu wenige Rechte | Schritt 1 wiederholen; `--privsep 0` beim Token |
| `x509: certificate signed by unknown authority` | Proxmox-CA fehlt oder stammt von einem anderen Cluster | Schritt 4 |
| `x509: certificate is valid for pve1, not …` | `api_url` passt nicht zum Zertifikat | Hostnamen aus dem Zertifikat in `api_url` verwenden |
| `connection refused` / `timeout` | Proxmox nicht erreichbar | Netz, Firewall, Port 8006 prüfen: `curl -k https://pve1:8006` |
| `Letzte erfolgreiche Sicherung vor … (Grenze 26 h)` bei vielen VMs | Job läuft seltener als täglich und sein Zeitplan ist nicht auswertbar (z. B. monatlich), oder die VM hat eine feste Grenze | Zeitplan prüfen; feste Grenze per `max_age_hours_vm: {VMID: Stunden}` beim Cluster. Bei Zeitplänen wie `mon..fri 00:00` oder `sun 01:00` setzt das Programm die Grenze selbst („Grenze … laut Zeitplan“) |
| `Datenbank …: unable to open database file` oder `Ordner … nicht beschreibbar` | `output_dir` oder `database` zeigt z. B. auf `/etc/proxmox-backup-report` | `output_dir: /var/lib/proxmox-backup-report`, Zeilen `database:` und `history_file:` entfernen |
| `Ausgabe schreiben: … read-only file system` | `output_dir` zeigt nicht auf `/var/lib/proxmox-backup-report` | `output_dir` korrigieren |
| `bind: address already in use` | Port 8080 belegt | anderen Port (Schritt 9) |
| `Konfiguration: open /etc/proxmox-backup-report/config.yaml: permission denied` | `kennzahlen` darf Ordner oder Datei nicht lesen | Paket erneut installieren (setzt die Rechte), oder `sudo chown root:kennzahlen /etc/proxmox-backup-report /etc/proxmox-backup-report/config.yaml`, Rechte 0750 bzw. 0640 |
| `Konfiguration: open …: no such file or directory` | Datei fehlt oder heißt anders | Paket erneut installieren (legt sie an); Name genau `config.yaml` |
| `Start request repeated too quickly` | mehrere Fehlstarts hintereinander | Ursache beheben, dann `sudo systemctl reset-failed proxmox-backup-report && sudo systemctl restart proxmox-backup-report` |
| `user kennzahlen does not exist` / Status `217/USER` | Benutzer fehlt | Paket erneut installieren (Schritt 2) |
| Größe und Verifizierung leer | Token darf Storage-Inhalt nicht lesen | optionale Rolle in Schritt 1 oder `check_storage: false` |

Viele dieser Fehler meldet das Paket schon bei der Installation bzw. beim Update als `WARNUNG:`.

## 13. Deinstallieren

**.deb:** Dienst und Programm entfernen, Konfiguration und Daten behalten:

```bash
sudo apt remove proxmox-backup-report
```

Zusätzlich die Konfiguration in `/etc/proxmox-backup-report` löschen:

```bash
sudo apt purge proxmox-backup-report
```

**install.sh:** entsprechend `sudo ./install.sh uninstall` bzw. `sudo ./install.sh purge`.

Die gesammelten Daten und der Benutzer bleiben in beiden Fällen erhalten. Löschen (nicht rückgängig
zu machen):

```bash
sudo rm -r /var/lib/proxmox-backup-report
```

Den Benutzer `kennzahlen` nur entfernen, wenn er ausschließlich für dieses Programm angelegt wurde:

```bash
sudo userdel kennzahlen
```

In Proxmox das Token entfernen:

```bash
pveum user delete backupreport@pve
```
