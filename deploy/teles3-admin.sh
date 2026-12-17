#!/bin/sh
# Installed as /usr/local/sbin/teles3, ahead of /usr/local/bin in root's PATH,
# so admin commands (status, public, helper ...) typed in a root shell run as
# the service user with the service's settings and data.
set -e
set -a
. /etc/teles3/teles3.env
set +a
exec runuser -u teles3 -- /usr/local/bin/teles3 "$@"
