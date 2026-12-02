# Contributing

Issues and pull requests are welcome. Before sending a change, `go test
./...` and `paperloop selftest` should pass; CI runs `gofmt`, `go vet` and
`go test -short ./...`, and the image build runs the self-test inside the
container.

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
