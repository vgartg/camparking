#!/bin/bash
# Run via the deploy key's forced command: reads a new app binary on stdin,
# installs it and restarts the service. If it does not answer /healthz within
# 20 seconds, the previous binary is put back.
set -euo pipefail
DIR=/opt/camparking
tmp=$(mktemp -p "$DIR" app.XXXXXX)
trap 'rm -f "$tmp"' EXIT
head -c 104857600 > "$tmp"
size=$(stat -c %s "$tmp")
[ "$size" -gt 1000000 ] || { echo "binary too small ($size bytes)"; exit 1; }
[ "$(head -c 4 "$tmp" | od -An -tx1 | tr -d ' ')" = "7f454c46" ] || { echo "not an ELF binary"; exit 1; }
chmod 755 "$tmp"
[ -f "$DIR/app" ] && cp -p "$DIR/app" "$DIR/app.prev"
mv "$tmp" "$DIR/app"
systemctl restart camparking
for i in $(seq 1 20); do
	sleep 1
	if curl -fsS --max-time 3 http://127.0.0.1:8080/healthz >/dev/null; then
		echo "deployed $(sha256sum "$DIR/app" | cut -c1-12)"
		exit 0
	fi
done
echo "new version did not start, rolling back"
if [ -f "$DIR/app.prev" ]; then mv "$DIR/app.prev" "$DIR/app"; systemctl restart camparking; fi
exit 1
