#!/bin/sh
set -e

# The host bind-mount for /data is often root-owned (created by root or
# Docker), while picapi runs as app (uid 10001) and must write
# admin.json/settings.json there. Start as root, fix ownership of the
# data directory, then drop privileges before running the app.
if [ "$(id -u)" = "0" ]; then
	data_dir="${DATA_DIR:-/data}"
	mkdir -p "$data_dir"
	if [ -n "$(find "$data_dir" ! -user app -print -quit 2>/dev/null)" ]; then
		chown -R app:app "$data_dir" || \
			echo "warning: cannot chown $data_dir to app; check host directory permissions" >&2
	fi
	exec su-exec app:app "$@"
fi

# Already non-root (e.g. docker run --user): run as-is.
exec "$@"
