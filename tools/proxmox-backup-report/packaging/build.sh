#!/bin/sh
# Baut die Linux-Pakete nach dist/:
#   proxmox-backup-report_<version>_amd64.deb        Debian/Ubuntu (apt install ./…deb)
#   proxmox-backup-report-<version>-linux-amd64.tar.gz  andere Distributionen (install.sh)
# Benötigt: go, dpkg-deb, tar. Aufruf im Programmordner: sh packaging/build.sh
set -eu
cd "$(dirname "$0")/.."
commit=$(git rev-parse --short HEAD 2>/dev/null || echo unbekannt)
version="1.0.$(git rev-list --count HEAD 2>/dev/null || echo 0)"
out=dist
rm -rf "$out/pkg" && mkdir -p "$out"

CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
	-ldflags "-s -w -X main.version=$version+$commit" -o "$out/proxmox-backup-report" .

# ---- .deb ----
root=$out/pkg/deb
install -D -m 0755 "$out/proxmox-backup-report" "$root/usr/bin/proxmox-backup-report"
install -D -m 0644 proxmox-backup-report.service "$root/lib/systemd/system/proxmox-backup-report.service"
install -D -m 0644 config.example.yaml "$root/usr/share/proxmox-backup-report/config.example.yaml"
install -D -m 0644 packaging/common.sh "$root/usr/share/proxmox-backup-report/common.sh"
install -D -m 0644 README.md "$root/usr/share/doc/proxmox-backup-report/README.md"
install -D -m 0644 INSTALL.md "$root/usr/share/doc/proxmox-backup-report/INSTALL.md"
install -d "$root/DEBIAN"
for f in postinst prerm postrm; do install -m 0755 "packaging/$f" "$root/DEBIAN/$f"; done
cat >"$root/DEBIAN/control" <<CONTROL
Package: proxmox-backup-report
Version: $version
Architecture: amd64
Maintainer: IT <root@localhost>
Depends: systemd, passwd
Section: admin
Priority: optional
Installed-Size: $(du -sk "$root" | cut -f1)
Description: Zentrale Übersicht der Proxmox-Sicherungen
 Fragt Proxmox-VE-Cluster per API ab, speichert alle Sicherungsläufe in SQLite
 und zeigt Status, Verlauf und Auswertungen in einer Weboberfläche.
 Läuft als Dienst unter dem Benutzer kennzahlen.
CONTROL
deb="$out/proxmox-backup-report_${version}_amd64.deb"
dpkg-deb --root-owner-group --build "$root" "$deb" >/dev/null

# ---- tar.gz mit install.sh ----
name=proxmox-backup-report-$version-linux-amd64
tdir=$out/pkg/$name
mkdir -p "$tdir"
cp "$out/proxmox-backup-report" proxmox-backup-report.service config.example.yaml README.md INSTALL.md \
	packaging/common.sh "$tdir/"
install -m 0755 packaging/install.sh "$tdir/install.sh"
tar -C "$out/pkg" --owner=0 --group=0 -czf "$out/$name.tar.gz" "$name"
rm -rf "$out/pkg"

echo "$deb"
echo "$out/$name.tar.gz"
