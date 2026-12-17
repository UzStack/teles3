#!/bin/sh
# Installed as /usr/local/sbin/teles3, ahead of /usr/local/bin in root's PATH.
# `teles3` alone or `teles3 setup` opens the setup panel as root, which writes
# /etc/teles3 and manages the service. Every other command runs as the
# service user, so the data it touches keeps the right owner.
set -e
case "${1:-setup}" in
setup) exec /usr/local/bin/teles3 setup ;;
esac
exec runuser -u teles3 -- /usr/local/bin/teles3 "$@"
