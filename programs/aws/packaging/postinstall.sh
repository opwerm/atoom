#!/bin/sh
# Runs after the package is installed or updated. It enables and starts nothing: an update restarts the instances that already run.
# $1 is `configure` with the old version in $2 (deb), or the number of installed versions (rpm).
[ -d /run/systemd/system ] || exit 0
systemctl daemon-reload || true
case "$1" in
    configure) [ -n "${2:-}" ] || exit 0 ;;
    1) exit 0 ;;
esac
systemctl try-restart 'atoom-aws@*.service' || true
exit 0
