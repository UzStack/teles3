#!/bin/sh
# Installed as /usr/local/sbin/megas3, ahead of /usr/local/bin in root's PATH,
# so `megas3 ...` typed as root runs as the service user and the files it
# touches (sessions, metadata) keep the right owner.
set -e
exec runuser -u megas3 -- /usr/local/bin/megas3 "$@"
