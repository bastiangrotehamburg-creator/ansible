# Gemeinsame Einrichtung für install.sh und das .deb-Paket (postinst). POSIX-sh.
# Erwartet: PBR_BIN (Pfad des Programms), PBR_EXAMPLE (Beispielkonfiguration).

PBR_USER=kennzahlen
PBR_ETC=/etc/proxmox-backup-report
PBR_VAR=/var/lib/proxmox-backup-report
PBR_UNIT=proxmox-backup-report.service

pbr_say() { printf '%s\n' "proxmox-backup-report: $*"; }

# Benutzer und Gruppe "kennzahlen" anlegen, falls es sie noch nicht gibt.
pbr_user() {
	if ! getent group "$PBR_USER" >/dev/null 2>&1; then
		groupadd --system "$PBR_USER"
		pbr_say "Gruppe $PBR_USER angelegt"
	fi
	if ! id "$PBR_USER" >/dev/null 2>&1; then
		useradd --system --gid "$PBR_USER" --no-create-home --home-dir "$PBR_VAR" \
			--shell /usr/sbin/nologin --comment "Proxmox-Sicherungsuebersicht" "$PBR_USER"
		pbr_say "Benutzer $PBR_USER angelegt"
	fi
}

# Ordner, Konfiguration, Secrets und Rechte. Vorhandene Dateien werden nicht überschrieben.
# Setzt PBR_NEW_CONFIG=1, wenn die Konfiguration neu angelegt wurde.
pbr_files() {
	PBR_NEW_CONFIG=0
	install -d -m 0750 -o root -g "$PBR_USER" "$PBR_ETC"
	if [ ! -e "$PBR_ETC/config.yaml" ]; then
		sed "s#^output_dir:.*#output_dir: $PBR_VAR#" "$PBR_EXAMPLE" >"$PBR_ETC/config.yaml"
		PBR_NEW_CONFIG=1
		pbr_say "Beispielkonfiguration angelegt: $PBR_ETC/config.yaml"
	fi
	chown root:"$PBR_USER" "$PBR_ETC/config.yaml"
	chmod 0640 "$PBR_ETC/config.yaml"
	# Zertifikate (ca_file) lesbar für den Dienst
	for f in "$PBR_ETC"/*.pem "$PBR_ETC"/*.crt; do
		[ -f "$f" ] || continue
		chown root:"$PBR_USER" "$f"
		chmod 0640 "$f"
	done
	if [ ! -e "$PBR_ETC/env" ]; then
		cat >"$PBR_ETC/env" <<'ENV'
# Secrets für proxmox-backup-report (nur für root lesbar; systemd gibt sie dem Dienst beim Start).
# Ein Eintrag pro Zeile, Name=Wert, ohne Anführungszeichen. Namen wie ${...} in config.yaml.
PVE_HAMBURG_TOKEN=
WEB_PASSWORD=
SMTP_PASSWORD=
ENV
		pbr_say "Secrets-Datei angelegt: $PBR_ETC/env"
	fi
	chown root:root "$PBR_ETC/env"
	chmod 0600 "$PBR_ETC/env"
	# Datenordner (systemd legt ihn über StateDirectory ebenfalls an; Symlink aus DynamicUser-Zeiten
	# räumt systemd beim Start selbst um)
	if [ ! -L "$PBR_VAR" ]; then
		install -d -m 0750 -o "$PBR_USER" -g "$PBR_USER" "$PBR_VAR"
	fi
}

# Typische Fehler in einer vorhandenen Konfiguration melden (ändert nichts).
pbr_check_config() {
	cfg="$PBR_ETC/config.yaml"
	bad=$(grep -nE '^[[:space:]]*(output_dir|database|history_file):' "$cfg" | grep -v "$PBR_VAR" || true)
	if [ -n "$bad" ]; then
		pbr_say "WARNUNG: in $cfg zeigt ein Pfad nicht nach $PBR_VAR – dort darf der Dienst nicht schreiben:"
		printf '    %s\n' "$bad"
		pbr_say "         richtig: output_dir: $PBR_VAR (Zeilen database:/history_file: entfernen)"
	fi
	for ca in $(sed -nE 's/^[[:space:]]*ca_file:[[:space:]]*["'\'']?([^"'\'' #]+).*/\1/p' "$cfg"); do
		[ -f "$ca" ] || pbr_say "WARNUNG: ca_file $ca existiert nicht"
	done
	# ${VAR} außerhalb von Kommentaren, die in env gar nicht vorkommen (leer ist erlaubt, z. B. SMTP ohne Mail;
	# fehlt ein Pflichtwert, meldet das Programm selbst beim Start, welcher)
	for var in $(sed 's/#.*//' "$cfg" | grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' | sort -u | tr -d '${}'); do
		if ! grep -qE "^$var=" "$PBR_ETC/env"; then
			pbr_say "WARNUNG: \${$var} wird in config.yaml verwendet, fehlt aber in $PBR_ETC/env"
		fi
	done
}

# Dienst aktivieren und (neu) starten. Bei neuer Konfiguration nur aktivieren.
pbr_service() {
	if [ ! -d /run/systemd/system ]; then
		# z. B. in einem Container oder chroot: Dateien sind eingerichtet, nur der Dienst nicht
		pbr_say "systemd läuft nicht – Dienst wird nicht eingerichtet. Später: sudo systemctl enable --now $PBR_UNIT"
		return 0
	fi
	# Fehler hier dürfen die Installation nicht abbrechen; der Zustand wird am Ende gemeldet
	systemctl daemon-reload || pbr_say "WARNUNG: systemctl daemon-reload fehlgeschlagen"
	systemctl enable "$PBR_UNIT" >/dev/null 2>&1 || pbr_say "WARNUNG: Dienst konnte nicht aktiviert werden"
	if [ "$PBR_NEW_CONFIG" = 1 ]; then
		pbr_say "Dienst eingerichtet, aber noch nicht gestartet."
		pbr_say "Nächste Schritte:"
		pbr_say "  1. sudoedit $PBR_ETC/config.yaml   (Cluster, api_url, Token-ID, ca_file)"
		pbr_say "  2. sudoedit $PBR_ETC/env           (Token-Secrets, WEB_PASSWORD)"
		pbr_say "  3. sudo systemctl restart $PBR_UNIT"
		return 0
	fi
	pbr_check_config
	systemctl reset-failed "$PBR_UNIT" >/dev/null 2>&1 || true
	systemctl restart "$PBR_UNIT" || true
	sleep 3
	if systemctl is-active --quiet "$PBR_UNIT"; then
		pid=$(systemctl show -p MainPID --value "$PBR_UNIT" 2>/dev/null || true)
		user=""
		if [ -n "$pid" ] && [ "$pid" != 0 ]; then
			user=", Benutzer: $(ps -o user:20= -p "$pid" | tr -d ' ')"
		fi
		pbr_say "Dienst läuft (Version $("$PBR_BIN" -version)$user)"
		pbr_say "Weboberfläche: http://$(hostname -f 2>/dev/null || hostname):8080/"
	else
		pbr_say "FEHLER: Dienst startet nicht. Letzte Meldungen:"
		journalctl -u "$PBR_UNIT" -n 5 -o cat --no-pager 2>/dev/null | sed 's/^/    /'
		pbr_say "Fehlersuche: INSTALL.md, Abschnitt 14"
	fi
}

# Reste einer manuellen Installation nach Anleitung (Programm in /usr/local/bin) entfernen.
pbr_cleanup_old() {
	if [ -f /usr/local/bin/proxmox-backup-report ] && [ "$PBR_BIN" != /usr/local/bin/proxmox-backup-report ]; then
		rm -f /usr/local/bin/proxmox-backup-report
		pbr_say "alte Programmdatei /usr/local/bin/proxmox-backup-report entfernt"
	fi
}
