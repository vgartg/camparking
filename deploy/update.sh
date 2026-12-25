#!/bin/bash
# Installs a new build from the repository's `dist` branch (GitHub release
# downloads are not reachable from Russian hosting, raw.githubusercontent.com is).
# The binary is checked against the sha256 published with it; if the new version
# does not answer /healthz within 20 seconds, the previous binary is put back.
set -euo pipefail
RAW=https://raw.githubusercontent.com/vgartg/camparking/dist
DIR=/opt/camparking
cd "$DIR"
bust="?t=$(date +%s)"
tag=$(curl -fsS --max-time 20 "$RAW/TAG$bust" | tr -dc 'v0-9.')
[ -n "$tag" ] || exit 0
[ "$tag" = "$(cat current-tag 2>/dev/null || true)" ] && exit 0
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
curl -fsS --max-time 20 -o "$tmp/sha" "$RAW/app.sha256$bust"
curl -fsS --max-time 180 -o "$tmp/app.gz" "$RAW/app.gz$bust"
gunzip "$tmp/app.gz"
want=$(cut -d' ' -f1 "$tmp/sha")
got=$(sha256sum "$tmp/app" | cut -d' ' -f1)
[ "$want" = "$got" ] || { echo "checksum mismatch for $tag (raw cache may be stale), will retry"; exit 0; }
install -m 755 "$tmp/app" app.new
[ -f app ] && cp -p app app.prev
mv app.new app
systemctl restart camparking
for i in $(seq 1 20); do
	sleep 1
	if curl -fsS --max-time 3 http://127.0.0.1:8080/healthz >/dev/null; then
		echo "$tag" > current-tag
		echo "updated to $tag"
		exit 0
	fi
done
echo "$tag failed to start, rolling back"
echo "$tag" > current-tag   # don't retry a broken build forever
[ -f app.prev ] && mv app.prev app && systemctl restart camparking
exit 1
