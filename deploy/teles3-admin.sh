#!/bin/sh
# Installed as /usr/local/sbin/teles3, ahead of /usr/local/bin in root's PATH,
# so `teles3 ...` typed as root runs as the service user and the files it
# touches (sessions, metadata) keep the right owner.
set -e
exec runuser -u teles3 -- /usr/local/bin/teles3 "$@"
