#!/bin/sh
set -eu
# systemd validates the dedicated config before sending HUP; never reload other services.
status=0
if [ -f /etc/tinyprobe-web/domain-certificate.json ]; then
    python3 /etc/tinyprobe-web/sync-domain-certificate.py
fi
if ! systemctl reload tinyprobe-web.service; then status=1; fi
if ! python3 /etc/tinyprobe-web/verify-certificate.py; then status=1; fi
exit "$status"
