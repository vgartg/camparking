#!/bin/bash
# One-time server setup (Ubuntu 24.04, run as root from the deploy/ directory).
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get -yq upgrade
apt-get -yq install caddy redis-server ufw fail2ban unattended-upgrades curl python3

# Redis: local only, persistent.
sed -i 's/^#\? *bind .*/bind 127.0.0.1 -::1/; s/^#\? *appendonly .*/appendonly yes/; s/^#\? *maxmemory-policy .*/maxmemory-policy noeviction/' /etc/redis/redis.conf
grep -q '^maxmemory ' /etc/redis/redis.conf || echo 'maxmemory 200mb' >> /etc/redis/redis.conf
systemctl enable --now redis-server && systemctl restart redis-server

# App user and files.
id camparking >/dev/null 2>&1 || useradd --system --home /opt/camparking --shell /usr/sbin/nologin camparking
install -d -m 755 /opt/camparking
install -m 755 install.sh /opt/camparking/install.sh
install -m 644 camparking.service /etc/systemd/system/
install -m 644 Caddyfile /etc/caddy/Caddyfile
[ -f /etc/camparking.env ] || install -m 600 /dev/null /etc/camparking.env
systemctl daemon-reload
systemctl enable camparking caddy

# Deploy user: its key can only run install.sh (see authorized_keys).
id deploy >/dev/null 2>&1 || useradd --create-home --shell /bin/bash deploy
install -d -m 700 -o deploy -g deploy /home/deploy/.ssh
echo 'deploy ALL=(root) NOPASSWD: /opt/camparking/install.sh' > /etc/sudoers.d/camparking-deploy
chmod 440 /etc/sudoers.d/camparking-deploy
visudo -cf /etc/sudoers.d/camparking-deploy

# SSH: keys only.
sed -i 's/^#\?PasswordAuthentication .*/PasswordAuthentication no/; s/^#\?KbdInteractiveAuthentication .*/KbdInteractiveAuthentication no/; s/^#\?PermitRootLogin .*/PermitRootLogin prohibit-password/' /etc/ssh/sshd_config
printf 'PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\n' > /etc/ssh/sshd_config.d/00-camparking.conf
sshd -t
systemctl try-reload-or-restart ssh.service || true

# Firewall.
ufw default deny incoming
ufw default allow outgoing
ufw allow 22/tcp
ufw allow 80/tcp
ufw allow 443/tcp
ufw allow 443/udp
ufw --force enable

systemctl enable --now fail2ban unattended-upgrades
echo "setup done"
