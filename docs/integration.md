# The integration

paper-loop tells one HTTP endpoint of yours when something is ready or
needs attention. That endpoint is the integration. Use it to get a
notification, copy the STL to your slicer's folder, or start a print.

It is optional. With no integration set, events are appended to
`events_log` (a JSON-lines file) and shown on the settings site, and each
event lists the paths of its files on the server.

```toml
[integration]
url = "http://127.0.0.1:9000"
token_file = "~/.config/paperloop/integration_token"   # optional
```

`token_file`, when set, holds one line that is sent as
`Authorization: Bearer <token>`. Set both keys in the config file or the
environment; `token_file` cannot be changed from the settings site.

[`examples/integration`](../examples/integration) is a working server in
about 150 lines of Go: it prints each event and saves the attached files
into one folder per event.

## `POST /events`

One event per request.

```json
{
  "type": "ready",
  "title": "Shelf bracket rev B ready",
  "body": "Revised from your markup on Shelf bracket rev A.\n\n...",
  "tags": ["paper", "sketch", "cad"],
  "quiet": false,
  "source": {"flow": "sketch-markup", "doc": "Shelf bracket rev A"}
}
```

Answer 2xx, optionally with `{"link": "https://..."}`; the link is logged
and shown in the pass summary. A 5xx or 429 is treated as an outage and
logged. A `ready` event that fails is not sent again, because the drawing
is already on the tablet and the files are already on the server.

| Field | Type | Notes |
|---|---|---|
| `type` | string | `ready` or `alert` |
| `title` | string | One line, always present |
| `body` | string | Markdown: what Claude read, the dimensions, its questions |
| `tags` | string[] | e.g. `["paper", "sketch", "cad"]` |
| `quiet` | bool | Hint: record it without notifying anyone |
| `source` | object | `flow` (`sketch` for a new sketch, `sketch-markup` for a marked-up rev), `doc` (name on the tablet) |

| `type` | Sent when |
|---|---|
| `ready` | A new rev was drawn, or a part was filed as finished. Has attachments. |
| `alert` | paper-loop needs attention: a document keeps failing, or the download cap was hit. |

New types and fields may be added; ignore what you do not know and answer
2xx.

### Attachments

A `ready` event carries the rev's files: the STEP, the STL, a PNG view and
the build123d script, named after the drawing with spaces as underscores: `<name>_rev_<X>.<ext>`,
where `<name>` is the notebook's name on the tablet (the drawing
`Shelf bracket rev B` sends `Shelf_bracket_rev_B.step`). An event with files is
sent as `multipart/form-data` instead of JSON: a form field `event`
holding the JSON above, then one `files` part per file with its file name.

## Testing your integration

```sh
paperloop doctor                  # checks that the URL answers
paperloop --dry-run sync          # prints the events it would send
paperloop selftest                # runs the whole loop against a built-in fake of this contract
```
