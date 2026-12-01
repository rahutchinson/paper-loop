# paper-loop

Sketch a part by hand on a reMarkable tablet and get a CAD model back.
Mark up the drawing it sends you and get the next revision.

1. **Sketch.** Draw a part with its dimensions in a notebook in the
   `/Sketches` folder. The notebook's name is the part's name.
2. **Get rev A.** paper-loop reads the sketch with Claude, writes a
   [build123d](https://github.com/gumyr/build123d) script, runs it, and
   puts a drawing sheet named `<name> rev A` next to your notebook. You
   also get a STEP file, an STL, a PNG view and the script.
3. **Mark it up.** Write on the newest rev sheet: cross a feature out,
   change a dimension, answer its questions, redraw a shape in the
   Redesign box. The next sync makes rev B, then rev C, and so on.
4. **Finish.** Tick the FINAL box on a rev. The part and all its revisions
   are filed in a `finished/` folder and moved out of the way on the
   tablet.

## A real part, start to finish

This is the first part made with it: a stand that lets a coffee scale
slide under a kettle. The images are the real pages and output, only
cropped and resized.

| 1. The sketch, drawn on the tablet | 2. Rev A came back; marked up by hand |
|---|---|
| <img src="docs/img/example-1-sketch.png" width="380" alt="Hand sketch: a kettle base A (172 x 172 x 25 mm) above a scale B (130 x 160 x 33 mm), with the note 'make the mount so that B can store under A'"> | <img src="docs/img/example-2-rev-a-marked.png" width="380" alt="Rev A drawing of a tray on two legs, with handwriting: 'cord' arrows on the back lip, 'make it smoother and better', and answers written under two printed questions"> |
| **3. Rev B: cord notch added, corners rounded; marked up again** | **4. Rev C, marked FINAL** |
| <img src="docs/img/example-3-rev-b-marked.png" width="380" alt="Rev B drawing with a notch in the back lip, pen arcs drawn under the tray, and the answer 'more fillets, no 90 degree corners other than what is needed to fit'"> | <img src="docs/img/example-4-rev-c.png" width="380" alt="Rev C: the stand with filleted tunnel corners, rounded rims and the cord notch"> |

Things to notice:

- Rev A read all five dimensions off the sketch and listed the six it had
  to assume (wall thickness, clearances, leg width).
- It asked whether the kettle has a power cord. The answer, "yes straight
  out the back dead center 30mm wide", became a 30 mm notch in rev B.
- "Make it smoother and better" got a 3 mm fillet and a question back
  asking what "better" meant. The answer and two pen arcs became the
  rounded tunnel in rev C.

The finished part's files are in
[`examples/kettle-scale-stand`](examples/kettle-scale-stand): the STEP,
the STL and the build123d script Claude wrote.

The sheet has grown since then. This is the same rev C on today's layout:
page 1, the extra views, and the last page, where you write notes or
redraw a shape for the next rev.

<p>
  <img src="docs/img/sheet-1.png" width="260" alt="Page 1 of a rev sheet: isometric view, changes in this rev, title block with a FINAL box">
  <img src="docs/img/sheet-2.png" width="260" alt="Page 2: front, top, right and second isometric views">
  <img src="docs/img/sheet-5.png" width="260" alt="Last page: design notes and a dot-grid redesign box to draw on">
</p>

**Status: early.** It has made a few real parts for one person. It
has a test suite and an offline self-test, but few people have used it.
Expect rough edges, and please open an issue when you hit one.

It is a single Go binary, `paperloop`. Two small Python helpers run through
[uv](https://docs.astral.sh/uv/): rmscene to render `.rm` strokes and
build123d for the CAD. Nothing is installed on the tablet.

Before you start:

- **You need an [Anthropic API key](https://console.anthropic.com/).**
  Claude does the reading and writes the CAD script (`claude-opus-5-5` by
  default). Each new sketch and each marked-up revision is one request,
  plus one more if the first script fails to run. For scale, the three
  revisions of the part above used 5.8k, 8.3k and 8.5k input tokens and
  3.5k, 5.3k and 9.4k output tokens. Multiply by your model's
  [current prices](https://www.anthropic.com/pricing), or set
  `claude.model` to a smaller model to spend less.
- **Privacy.** Images of the pages in `/Sketches` are sent to the
  Anthropic API. Nothing else leaves your server unless you connect an
  integration.
- **It runs code Claude wrote.** See [Known limits](#known-limits) before
  running it outside Docker.
- **Tablets.** Sheets are laid out for the reMarkable 2 and the Paper Pro
  (`pdf.device`). Sync goes through the reMarkable cloud or
  [rmfakecloud](https://github.com/ddvk/rmfakecloud).

## Run it with Docker

```sh
mkdir paper-loop && cd paper-loop
curl -fsSLO https://raw.githubusercontent.com/rahutchinson/paper-loop/main/compose.yaml
mkdir data
printf 'ANTHROPIC_API_KEY=sk-ant-...\n' > .env
docker compose up -d
```

This pulls the published image (`ghcr.io/rahutchinson/paper-loop`, amd64
and arm64). To build it yourself, clone the repo and run `docker compose
-f compose.yaml -f compose.build.yaml up -d --build`.

Then open **http://127.0.0.1:8793/**: the settings site. It shows what is
set up and what is missing, lets you edit the settings (saved to
`data/config/paperloop.toml`, applied without a restart), run a sync now,
and see the tracked documents and events. Without a key the site still
comes up and says so, but nothing is read.

<img src="docs/img/settings-site.png" width="620" alt="The settings site: the loop, sync status and setup checks">

Out of the box the backend is `local`: the folder `data/tablet/Sketches/`
stands in for the tablet, so you can try the loop before connecting one.
Drop a photo or scan of a dimensioned sketch there (`bracket.jpg` or
`.png`), click **Sync now**, and `bracket rev A.pdf` appears beside it.

- `data/` holds everything: config, state, the tablet stand-in,
  `cache/sketch/out/` (every rev's STEP, STL, PNG, script and sheet),
  `finished/` (parts you marked FINAL) and `events.jsonl`.
- Compose runs the container as `PUID:PGID` (default `1000:1000`); create
  `data/` as that user first.
- The settings site has no login. Compose publishes it on `127.0.0.1`
  only; put an authenticating reverse proxy in front before exposing it
  further, or set `server.read_only = true`. It answers only to
  `localhost`, IP addresses and the names in `server.allowed_hosts`, so
  add your proxy's host name there. Paths, key files and the `server`
  settings cannot be changed from the site, only in the file or the
  environment.
- The image is about 2 GB, half of it build123d. Building it yourself
  with `--build-arg WITH_CAD=false` leaves build123d out; it is then
  downloaded on the first sketch.

### Connect the tablet

paper-loop talks to the reMarkable cloud through
[rmapi](https://github.com/ddvk/rmapi). Pair it once, interactively, with a
one-time code from <https://my.remarkable.com/device/desktop/connect>:

```sh
docker compose run --rm -it paperloop rmapi ls /
```

The token is saved in `data/config/rmapi.conf`. Then set **backend → kind**
to `rmapi` on the settings site and create a `/Sketches` folder on the
tablet. **Send the sketch template** on the status page uploads a blank
three-page sketch sheet to `/Sketches/Templates`; duplicate it into
`/Sketches` to start a part, or just use a plain notebook.

paper-loop polls every five minutes (`poll.interval`), and **Sync now**
runs a pass at once. To keep your documents off the reMarkable cloud and
get a sync within seconds, run rmfakecloud instead: see
[docs/sync-b.md](docs/sync-b.md).

## Where the files go

| What | Where |
|---|---|
| Drawing sheet for each rev | on the tablet, `/Sketches/<name> rev X` |
| STEP, STL, PNG, script for each rev | `<work.dir>/sketch/out/` (Docker: `data/cache/sketch/out/`), and attached to the `ready` event |
| A part marked FINAL | `<cad.finished_dir>/<name>/` with earlier revs in `Revisions/`; on the tablet, `/Sketches/Finished/<name>/` |

To have the files sent somewhere as they are made, point paper-loop at one
small HTTP endpoint of your own, the [integration](docs/integration.md):

```
POST /events      ready (with the STEP, STL, PNG and script attached) | alert
```

With no integration set, events are appended to `data/events.jsonl` and
shown on the settings site.
[`examples/integration`](examples/integration) is a starter server that
saves each rev's files into a folder.

## Run it without Docker

You need Go, [uv](https://docs.astral.sh/uv/), `pdftoppm` (poppler-utils)
and, for a real tablet, [rmapi](https://github.com/ddvk/rmapi/releases).

```sh
go build -o paperloop ./cmd/paperloop
./paperloop selftest           # the whole loop end to end, no key or tablet needed
./paperloop doctor             # what is missing on this machine, with fixes
./paperloop watch              # settings site on http://127.0.0.1:8793/ + sync loop
```

Config is one file, `~/.config/paperloop/paperloop.toml` (or
`$PAPERLOOP_CONFIG`); [`paperloop.example.toml`](paperloop.example.toml)
documents every key, its default and the `PAPERLOOP_<SECTION>_<KEY>`
environment variable that overrides it. Secrets never go in it: the
Anthropic key comes from `$ANTHROPIC_API_KEY` or `claude.api_key_file`.
[`deploy/systemd/paperloop-watch.service`](deploy/systemd/paperloop-watch.service)
runs `watch` as a systemd user service; the install steps are at the top of
that file.

```sh
paperloop watch                         # settings site + poll loop
paperloop sync                          # one pass over /Sketches
paperloop template [--push]             # the blank sketch template; --push sends it to /Sketches/Templates
paperloop docs [list --all]             # what is tracked on the tablet and what the next pass does
paperloop docs resync|ignore|unignore NAME
paperloop doctor
paperloop selftest [--only STEP] [--keep]
paperloop --dry-run sync                # stub Claude; print events + uploads; record nothing
paperloop --dry-run --real-claude sync  # the real Claude reads the pages; still nothing is uploaded or recorded
```

`watch` serves, on `server.listen`: the settings site (`/`), `POST
/hook/sync` (run a pass now: point rmfakecloud or a cron job at it) and
`GET /healthz`.

## How it behaves

- **Idempotent.** A document version already processed is skipped. Only
  ink on the *newest* rev of a part makes a new rev; older revs are
  history.
- **One retry for a broken script.** If the build123d script fails,
  Claude gets the error output and one more try. After that you get an
  `alert` and the sketch is left until you change it.
- **Gentle on the cloud.** A SQLite catalog downloads a document only when
  its listing changed, keeps retry backoff across restarts, and caps
  downloads per pass.
- **Failures are visible.** One `alert` event per failing document
  version. Outages (Claude down) are retried until they clear; other
  failures are retried a few times, then left until the document changes.
- **Questions instead of guesses.** What Claude could not read, or had to
  assume, is printed on the sheet as a question with lines to answer on.

## Architecture

```
cmd/paperloop        CLI, watch server, settings site (site/)
internal/core        shared types + interfaces (Backend, Renderer, Vision, Integration, State)
internal/flows       the sketch loop, wired against core interfaces; dry-run wrappers
internal/backend     rmapi (exec ddvk/rmapi; RMAPI_HOST => rmfakecloud) and local (directory tree)
internal/render      download -> page PNGs (scripts/render_rm.py via uv; pdftoppm for PDF backgrounds)
internal/vision      Claude Messages API (structured JSON output) + deterministic stub
internal/cad         build123d runner (uv, temp dir, timeout, env allowlist) and extra views
internal/pdf         drawing sheets and the sketch template (fpdf; rm2 / Paper Pro sizes)
internal/sources     integration webhook, events log
internal/state       JSON state file (atomic, merged across processes, pass lock)
internal/catalog     SQLite doc catalog
internal/config      paperloop.toml, env overrides, settings-site editing
internal/fakes       fake integration + notebook fixtures (tests, selftest)
internal/selftest    end-to-end self-test
examples/integration starter integration server
deploy/              Docker first-run config, systemd unit, rmfakecloud compose + trigger
```

## Testing

| What | How |
|---|---|
| Unit tests | `go test ./...` (no network; the render, CAD and selftest tests use uv and skip with `-short`) |
| Python helper | `uv run --no-project --quiet --with rmscene==0.8.0 --with pillow==13.0.0 python -I -m unittest discover -s scripts -p 'test_render_rm.py'` |
| Everything end to end | `paperloop selftest` (`--keep` leaves the temp tablet tree, PDFs and CAD files) |
| A photo of a sketch, no tablet | drop `part.jpg` into `<local_root>/Sketches/`, then `paperloop --dry-run --real-claude sync` |

## Known limits

- **The CAD run is not a sandbox.** A sketch makes Claude write build123d
  code, and that code runs as the service user: in a temp dir, with a
  timeout, a stripped environment and `HOME` pointed at the temp dir, but
  with network access and able to read anything that user can, including
  the API key and the tablet token. In Docker that reach ends at the
  container and `data/`. Without Docker, run paper-loop as its own user.
  Anyone who can put a page in your `/Sketches` folder can influence that
  code.
- **It can get the part wrong.** It is aimed at simple functional parts,
  and Claude may misread a dimension or a shape. Check the summary, the
  dimension list and the views on the sheet before you print anything.
- **A missed `ready` event is not sent again.** The files are still on
  the server (see [Where the files go](#where-the-files-go)).
- **The page renderer is approximate.** Stroke widths and landscape pages
  are close to, not identical with, the tablet.

## Contributing

Issues and pull requests are welcome. `go test ./...` and `paperloop
selftest` should pass.

## License

MIT, see [LICENSE](LICENSE).
