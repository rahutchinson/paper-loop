# Sync B: self-hosted rmfakecloud

Sync A talks to the reMarkable cloud through `rmapi`. Sync B runs
[rmfakecloud](https://github.com/ddvk/rmfakecloud) on your server and points
both the tablet and `rmapi` at it. Your documents stay on your own machine, and
paper-loop hears about a sync within seconds instead of waiting for the next
poll.

```
tablet --(Wi-Fi, LAN)--> rmfakecloud :3000 (docker, server)
                              |  data/users/<user>/sync/.root.history written
                              v
               paperloop-rmfakecloud@<user>.path   (systemd inotify watch)
                              |  rmfakecloud-hook.sh: only if the file GREW
                              |  POST http://127.0.0.1:8793/hook/sync
                              v
               paperloop watch  --exec-->  rmapi (RMAPI_HOST=rmfakecloud)
```

## How paper-loop learns that a sync happened

rmfakecloud **does not call a webhook when a sync happens.** It has a
"messaging webhook" integration (added for tablet software 3.17), but that only
fires when you explicitly share a page from the tablet. It POSTs multipart
`data` (JSON) and `attachment` (`reMarkable.png`) to a URL you configure in its
Integrations tab ([source](https://github.com/ddvk/rmfakecloud/blob/master/internal/integrations/webhook.go)).
It is not a sync event.

What rmfakecloud does do: every time a client commits a new root (one per
sync, from the tablet or from rmapi), it appends one line to
`$DATADIR/users/<user>/sync/.root.history`
([source](https://github.com/ddvk/rmfakecloud/blob/master/internal/storage/fs/blobstore.go)).
The `paperloop-rmfakecloud@.path` unit watches that file with inotify and
starts a oneshot that runs `deploy/rmfakecloud-hook.sh`, which POSTs to the
watch server's `/hook/sync`. If the trigger is down, the watch server's
polling loop (`poll.interval`, default 5m) still picks everything up.

**The file is touched on reads too, not only on commits.** rmfakecloud takes
a file lock on `.root.history` for every root load and store
(`LoadBlob`/`StoreBlob` in blobstore.go), the lock library opens the file
`O_RDWR`, and closing it raises the `IN_CLOSE_WRITE` event that
`PathChanged=` watches, even though nothing was written. Every rmapi command
paperloop runs reads the root, so poking the watcher on every event would
start a pass, whose rmapi calls fire the unit again, forever. The hook script
therefore remembers the file's size (in `$XDG_RUNTIME_DIR`) and only POSTs
when it grew, which only a committed sync does.

paper-loop's own uploads (drawing sheets) do commit a new root,
so they trigger one more pass. That is harmless: the pass skips anything
already recorded in its state file, and it commits nothing, so it stops there.

## 1. Run rmfakecloud on your server

```sh
cd ~/paper-loop/deploy/rmfakecloud
cp env.example env && chmod 600 env
sed -i "s/^JWT_SECRET_KEY=.*/JWT_SECRET_KEY=$(openssl rand -hex 32)/" env
mkdir -p data
docker compose up -d
docker logs rmfakecloud   # "No users found, the first login will create a user"
```

Open `http://<server>:3000` and log in. The first login creates
the user, and that user is the admin. From then on, users can be managed with
`docker exec rmfakecloud /rmfakecloud-docker setuser -u <name> -p <pw> -a`.

Settings in `env` (full list in the
[configuration docs](https://ddvk.github.io/rmfakecloud/install/configuration/)):

| var | meaning |
|---|---|
| `JWT_SECRET_KEY` | signs tokens. If unset, a random key is made at each start and every client is logged out on restart. |
| `STORAGE_URL` | the URL the tablet uses for rmfakecloud. The upstream README says to leave it unset on tablet software 3.15 and later (or set `https://host` with no port). |
| `PORT` / `DATADIR` | 3000 and `/data`, set in the compose file |
| `RMAPI_HWR_APPLICATIONKEY`, `RMAPI_HWR_HMAC` | optional MyScript handwriting recognition for the tablet's own "convert to text". paper-loop doesn't need it. |
| `RM_SMTP_*` | optional "send by email" |

Port 8883 (MQTT screen sharing) is left closed because paper-loop doesn't use
it.

Upstream says rmfakecloud supports file sync up to **tablet software 3.27.1**.
Check the [README](https://github.com/ddvk/rmfakecloud#supported-devices)
before you accept a tablet update.

**Never delete files under `data/users/` by hand.** The upstream README warns
that the next sync then deletes them from the tablet too.

## 2. Point the tablet at rmfakecloud

This needs root SSH on the tablet. The tablet must reach it directly, so use the
server's **LAN IP** (`ip -4 addr` on your server), for example
`http://192.168.1.20:3000`.

**reMarkable 2:** SSH is available over USB at `root@10.11.99.1`. The password
is under Settings > General > Help > Copyrights and licenses.

**Paper Pro / Paper Pro Move:** SSH needs **developer mode**, and turning on
developer mode **factory-resets the tablet**, which wipes everything on it.
Sync to the reMarkable cloud (or back up) first. To turn it on, go to Settings
> General > Paper Tablet > Software > Advanced > Developer Mode
([reMarkable docs](https://developer.remarkable.com/documentation/developer-mode)).
A warning then shows on every boot. Leaving developer mode takes another
factory reset through recovery mode.

Install the proxy with the installer from
[rmfakecloud-proxy releases](https://github.com/ddvk/rmfakecloud-proxy/releases)
(v0.0.11 at the time of writing). The installer redirects the official cloud
hostnames to a local HTTPS proxy that forwards to your server
([setup docs](https://ddvk.github.io/rmfakecloud/remarkable/setup/)):

```sh
# rM1 / rM2
scp installer-rm12.sh root@10.11.99.1:
ssh root@10.11.99.1 'chmod +x installer-rm12.sh && ./installer-rm12.sh install'
# Paper Pro / Move: the same, with installer-rmpro.sh
```

When it asks for the upstream URL, give `http://<server-lan-ip>:3000`. With
toltec installed (rM1/rM2 only), you can run `opkg install rmfakecloud-proxy`,
then `rmfakecloudctl set-upstream <URL>`, then `rmfakecloudctl enable`.

Then pair the tablet:
1. In the rmfakecloud web UI, open **Code** and click **Generate Code**.
2. On the tablet, go to Menu > General > Account > Setup Account and enter the
   code.
3. Run Menu > Storage > Check Sync.

**Tablet updates undo all of this.** After a system update the proxy and the
hosts entries are gone, and the tablet disconnects. Reinstall the proxy and
pair again. If the tablet is on Wi-Fi with client isolation, it can't reach the
server.

## 3. Pair rmapi with rmfakecloud

`rmapi` keeps one token per config file. Give sync B its own file so it never
overwrites a sync A (real cloud) token. On the server:

```sh
export RMAPI_HOST=http://127.0.0.1:3000          # rmapi: "override all urls"
export RMAPI_CONFIG=~/.config/rmapi/rmfakecloud.conf
rmapi            # asks for a one-time code: generate one in the rmfakecloud UI (Code page)
rmapi ls /       # should list the tablet's folders
```

Both variables are documented in the
[rmapi README](https://github.com/ddvk/rmapi#environment-variables). Without
`RMAPI_CONFIG`, rmapi uses `~/.rmapi` if it exists, or else
`~/.config/rmapi/rmapi.conf`. For sync A, run plain `rmapi` once and enter a
code from https://my.remarkable.com/device/desktop/connect.

Then tell paper-loop about it:

```toml
# ~/.config/paperloop/paperloop.toml
[backend]
kind = "rmapi"
rmapi_host = "http://127.0.0.1:3000"
```

```sh
# ~/.config/paperloop/env   (read by the paperloop-* units)
RMAPI_CONFIG=/home/<you>/.config/rmapi/rmfakecloud.conf
```

## 4. Turn on the sync trigger

The trigger needs the rmfakecloud user's directory name, which is the folder
under `deploy/rmfakecloud/data/users/`:

```sh
ls ~/paper-loop/deploy/rmfakecloud/data/users/
systemctl --user enable --now paperloop-rmfakecloud@<rmfakecloud-user>.path
```

To check it, draw on a page in /Sketches, then Check Sync on the tablet. Then
watch the logs:

```sh
journalctl --user -u 'paperloop-rmfakecloud@*' -u paperloop-watch -f
```

If the watch server uses a port other than 8793, set
`Environment=PAPERLOOP_HOOK_URL=http://127.0.0.1:<port>/hook/sync` in
`paperloop-rmfakecloud@.service` (or a drop-in) to match `server.listen`.

A healthy trigger logs one `paperloop: pass (hook /hook/sync)` per tablet
sync. If passes run back to back every few seconds, the hook is poking on
reads; check that the service runs `rmfakecloud-hook.sh` and not a bare curl.
