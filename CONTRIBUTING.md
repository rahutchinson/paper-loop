# Contributing

Issues and pull requests are welcome. paper-loop has one maintainer
(@rahutchinson), who reviews and merges every change. Nobody else pushes
to this repo: contributions come in as pull requests from forks.

## Reporting a bug

Open an issue with `paperloop version`, what you did, what you expected
and what happened. Logs from `paperloop doctor` or `paperloop --dry-run
sync` help. Remove your API key, tablet token and anything private before
pasting.

## Sending a change

1. For anything bigger than a small fix, open an issue first so we can
   agree on the approach before you spend time on it.
2. Fork the repo and create a branch from `main`.
3. Make the change. Keep it focused: one fix or feature per pull request.
4. Check it:
   ```sh
   gofmt -l .           # prints nothing
   go vet ./...
   go test ./...        # the render, CAD and selftest tests need uv
   go build -o paperloop ./cmd/paperloop && ./paperloop selftest
   ```
5. Open a pull request against `main` and fill in the template.

## How pull requests are merged

- `main` is protected. Every change goes through a pull request, CI
  (`gofmt`, `go vet`, `go test -short`) must pass, and the maintainer
  must approve it.
- CI does not run on a first-time contributor's pull request until the
  maintainer approves the run.
- The maintainer may ask for changes, push small fixes to your branch
  (leave "Allow edits by maintainers" on), or close a pull request that
  doesn't fit the project.
- Merged changes ship in the next tagged release (`ghcr.io/rahutchinson/paper-loop`).

By contributing you agree that your work is released under the
[MIT license](LICENSE).

## Architecture

```
cmd/paperloop        CLI, watch server, settings site (site/)
internal/core        shared types + interfaces (Backend, Renderer, Vision, Integration, State)
internal/flows       the sketch loop, wired against core interfaces; dry-run wrappers
internal/backend     rmapi (exec ddvk/rmapi; RMAPI_HOST => rmfakecloud) and local (directory tree)
internal/render      download -> page PNGs (scripts/render_rm.py via uv, embedded by embed.go; pdftoppm for PDF backgrounds)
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
