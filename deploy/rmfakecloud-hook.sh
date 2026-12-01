#!/bin/sh
# Poke `paperloop watch` after an rmfakecloud sync by USER, but only when
# the user's sync root really moved on.
#
#   rmfakecloud-hook.sh USER
#
# Run by paperloop-rmfakecloud@USER.service, which its .path unit starts on
# every IN_CLOSE_WRITE of data/users/USER/sync/.root.history. That event is
# NOT only a commit: rmfakecloud flocks the history file on every root read
# and write, its lock opens the file O_RDWR, and closing it raises
# IN_CLOSE_WRITE even when nothing was written. paperloop's own rmapi calls
# read the root, so poking on every event would loop forever. A commit
# appends a line, so the file growing is the real "sync happened" signal.
#
# Env: PAPERLOOP_HOOK_URL (default http://127.0.0.1:8793/hook/sync),
#      RMFAKECLOUD_DATA (default ~/paper-loop/deploy/rmfakecloud/data),
#      PAPERLOOP_HOOK_STATE (dir for the last seen size; default
#      $XDG_RUNTIME_DIR or /tmp), PAPERLOOP_HOOK_SETTLE (seconds; default 5).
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
	# A read (lock open/close), not a commit. Remember a shrink (history
	# rewritten) so the next growth is noticed.
	[ "$size" -lt "$last" ] && echo "$size" >"$mark"
	exit 0
fi

# Give the tablet a moment to finish uploading the rest of the sync.
sleep "${PAPERLOOP_HOOK_SETTLE:-5}"
curl -fsS -m 10 -X POST "$url" >/dev/null
# Recorded only after the watcher took it, so a failed POST is retried on
# the next event.
echo "$size" >"$mark"
