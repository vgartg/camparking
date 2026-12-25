#!/bin/bash
# certbot manual DNS hook: records each TXT value; on the last challenge waits
# until every value is visible at both reg.ru nameservers (added by hand).
echo "_acme-challenge.$CERTBOT_DOMAIN $CERTBOT_VALIDATION" >> /etc/camparking-acme/pending
[ "${CERTBOT_REMAINING_CHALLENGES:-0}" -gt 0 ] && exit 0
for i in $(seq 1 360); do
  ok=1
  while read -r name val; do
    for ns in ns1.reg.ru ns2.reg.ru; do
      dig +short TXT "$name" @$ns | tr -d "\"" | grep -qx "$val" || ok=0
    done
  done < /etc/camparking-acme/pending
  [ $ok = 1 ] && sleep 20 && exit 0
  sleep 10
done
exit 1
