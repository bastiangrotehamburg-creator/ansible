#!/bin/sh
# Installiert oder aktualisiert proxmox-backup-report als Dienst unter dem Benutzer "kennzahlen".
#   sudo ./install.sh              installieren bzw. aktualisieren (Konfiguration bleibt erhalten)
#   sudo ./install.sh uninstall    Dienst und Programm entfernen (Konfiguration und Daten bleiben)
#   sudo ./install.sh purge        zusätzlich Konfiguration löschen (Datenbank bleibt)
# Auf Debian/Ubuntu ist das .deb-Paket die erste Wahl; dieses Skript ist für andere Distributionen.
set -eu
if [ "$(id -u)" != 0 ]; then
	echo "Bitte mit sudo ausführen: sudo $0 ${1:-}" >&2
	exit 1
fi
cd "$(dirname "$0")"

PBR_BIN=/usr/bin/proxmox-backup-report
PBR_EXAMPLE=/usr/share/proxmox-backup-report/config.example.yaml
. ./common.sh
if ! command -v systemctl >/dev/null 2>&1; then
	echo "systemd wird benötigt (systemctl nicht gefunden)." >&2
	exit 1
fi
if command -v dpkg >/dev/null 2>&1 && dpkg -s proxmox-backup-report >/dev/null 2>&1; then
	echo "Das .deb-Paket ist installiert – bitte darüber aktualisieren bzw. entfernen (apt)." >&2
	exit 1
fi

case "${1:-install}" in
install | update)
	pbr_user
	install -m 0755 -o root -g root proxmox-backup-report "$PBR_BIN"
	install -d -m 0755 /usr/share/proxmox-backup-report
	install -m 0644 config.example.yaml "$PBR_EXAMPLE"
	install -m 0644 -o root -g root proxmox-backup-report.service /etc/systemd/system/
	pbr_cleanup_old
	pbr_files
	pbr_service
	;;
uninstall | purge)
	systemctl disable --now "$PBR_UNIT" >/dev/null 2>&1 || true
	rm -f /etc/systemd/system/"$PBR_UNIT" "$PBR_BIN" /usr/local/bin/proxmox-backup-report
	rm -rf /usr/share/proxmox-backup-report
	systemctl daemon-reload || true
	if [ "$1" = purge ]; then
		rm -rf "$PBR_ETC"
		pbr_say "Konfiguration $PBR_ETC gelöscht"
	else
		pbr_say "Konfiguration in $PBR_ETC bleibt erhalten"
	fi
	pbr_say "entfernt; Daten in $PBR_VAR und Benutzer $PBR_USER bleiben erhalten"
	pbr_say "  (löschen: sudo rm -r $PBR_VAR; sudo userdel $PBR_USER)"
	;;
*)
	sed -n '2,6p' "$0" | sed 's/^# \{0,1\}//'
	exit 1
	;;
esac
