#!/bin/sh
# Poke `paperloop watch` after an rmfakecloud sync, only if USER's sync root moved.
#   rmfakecloud-hook.sh USER
# The .path unit also fires on root reads (rmfakecloud's flock opens the file
# O_RDWR), and paperloop's own reads would loop forever; a commit appends a line,
# so only growth of .root.history counts.
# Env: PAPERLOOP_HOOK_URL, RMFAKECLOUD_DATA, PAPERLOOP_HOOK_STATE, PAPERLOOP_HOOK_SETTLE (s).
set -eu
user=${1:?usage: rmfakecloud-hook.sh USER}
url=${PAPERLOOP_HOOK_URL:-http://127.0.0.1:8793/hook/sync}
data=${RMFAKECLOUD_DATA:-$HOME/paper-loop/deploy/rmfakecloud/data}
hist=$data/users/$user/sync/.root.history
statedir=${PAPERLOOP_HOOK_STATE:-${XDG_RUNTIME_DIR:-/tmp}}
mark=$statedir/paperloop-rmfakecloud-$user.size

size=$(stat -c %s "$hist" 2>/dev/null || echo 0)
last=$(cat "$mark" 2>/dev/null || echo -1)
case $last in '' | *[!0-9-]*) last=-1 ;; esac

if [ "$size" -le "$last" ]; then
	# A read, not a commit. Remember a shrink so the next growth is noticed.
	[ "$size" -lt "$last" ] && echo "$size" >"$mark"
	exit 0
fi

# Let the tablet finish uploading.
sleep "${PAPERLOOP_HOOK_SETTLE:-5}"
curl -fsS -m 10 -X POST "$url" >/dev/null
# Recorded only after the POST succeeds, so a failure is retried.
echo "$size" >"$mark"
