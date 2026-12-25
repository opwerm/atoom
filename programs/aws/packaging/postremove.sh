#!/bin/sh
# Runs after the package is removed or updated: systemd forgets the unit file.
[ -d /run/systemd/system ] || exit 0
systemctl daemon-reload || true
exit 0
