#!/bin/bash
# Copies the renewed certificate where Caddy (user caddy) can read it and reloads Caddy.
set -e
src=/etc/letsencrypt/live/camparking
install -d -m 750 -o root -g caddy /etc/caddy/certs
install -m 640 -o root -g caddy "$src/fullchain.pem" /etc/caddy/certs/fullchain.pem
install -m 640 -o root -g caddy "$src/privkey.pem" /etc/caddy/certs/privkey.pem
systemctl reload caddy
