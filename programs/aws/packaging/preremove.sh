#!/bin/sh
# Runs before the package is removed: it stops the running instances. An update is not a removal. $1 is `remove` (deb) or 0 (rpm).
# The settings files stay: they are not the package's.
case "$1" in
    remove | 0) ;;
    *) exit 0 ;;
esac
[ -d /run/systemd/system ] || exit 0
systemctl stop 'atoom-aws@*.service' || true
exit 0
