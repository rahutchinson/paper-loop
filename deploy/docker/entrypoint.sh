#!/bin/sh
# First run: lay out /data and write a config with container paths. Never
# overwrites an existing config. Then run the command (default: watch).
set -eu
if [ ! -w /data ]; then
	echo "paperloop: /data is not writable by uid $(id -u). Create ./data as that user before the first start (or chown it), or set PUID/PGID in .env to its owner." >&2
	exit 1
fi
mkdir -p /data/config /data/state /data/cache /data/finished /data/home /data/tablet/Sketches
if [ ! -f "$PAPERLOOP_CONFIG" ]; then
	cp /opt/paperloop/paperloop.docker.toml "$PAPERLOOP_CONFIG"
	chmod 600 "$PAPERLOOP_CONFIG"
	echo "paperloop: wrote $PAPERLOOP_CONFIG; open the settings site to change it"
fi
exec "$@"
