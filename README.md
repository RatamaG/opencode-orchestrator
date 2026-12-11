# orq — local task orchestrator for OpenCode

`orq` is a small local tool for tracking work across several unrelated projects.
You queue tasks from a CLI or a web dashboard; `code` tasks are dispatched
non-interactively to [OpenCode](https://opencode.ai) against a specific local
repo, while `note` tasks simply sit in the queue for you (or an agent session)
to resolve by hand. It stores everything in one SQLite file, so there is no
database server to run.

## Prerequisites

- **Go 1.27+** (`go version`).
- **OpenCode installed and logged in**, with `opencode` on your `PATH`.
  Confirm with `opencode --version`. `orq` uses the same credentials your
  interactive OpenCode session already uses; it does not need a separate API
  key.
- No CGO or system SQLite: the store uses a pure-Go SQLite driver.

## Layout

```
cmd/orq/             the CLI (orq add / list / status / log / run / done / fail)
cmd/server/          the dashboard web server (reads/writes the same DB as the CLI)
internal/store/      SQLite-backed task store, shared by both binaries
internal/dispatcher/ shells out to `opencode run` for "code" tasks
orq.db               the SQLite database (gitignored, created on first run)
logs/                one log file per dispatched code task (gitignored)
```

## Quickstart

```sh
git clone https://github.com/RatamaG/opencode-orchestrator.git
cd opencode-orchestrator

# Build both binaries
go build -o orq ./cmd/orq
go build -o server ./cmd/server
```

Start the dashboard in one terminal:

```sh
./server
# or simply: ./run.sh   (builds the server and runs it)
```

It listens on `http://127.0.0.1:8090` by default. Override with
`ORQ_ADDR=host:port`.

In another terminal, queue a note and a code task:

```sh
# A note: tracked only, never auto-executed.
./orq add --project demo --type note --prompt "Draft pricing page copy"

# A code task: will be dispatched to OpenCode in the given repo.
./orq add --project demo --type code --repo /absolute/path/to/repo \
  --prompt "Add a /healthz endpoint"
```

`orq add` prints the new task ID. Use it (or any unambiguous prefix) to
inspect and run the task:

```sh
./orq list
./orq status <id>
./orq run <id>          # dispatch this queued code task to OpenCode now
./orq log <id>          # full OpenCode run log for a code task
./orq done <id>         # mark done by hand (e.g. after resolving a note)
./orq fail <id>
```

You can also start a run from the dashboard's **Run** button. A dispatched
task moves through `queued → running → done` (or `failed`), and its output is
captured in `logs/<id>.log`.

Both binaries read the same environment variables:

| Variable | Default | Meaning |
|---|---|---|
| `ORQ_DB` | `./orq.db` | Path to the SQLite database file. |
| `ORQ_LOG_DIR` | `./logs` | Directory for OpenCode run logs. |
| `ORQ_ADDR` | `127.0.0.1:8090` | Dashboard listen address (server only). |
| `ORQ_DEFAULT_MODEL` | `opencode-go/deepseek-v4.1-flash` | Model stored on tasks created without `--model`. |

If you run the CLI and the server from different directories, set `ORQ_DB` and
`ORQ_LOG_DIR` to the same absolute paths for both so they share one database.

## Model per task and cost per task

**Choosing a model.** Both entry points accept an optional model in OpenCode's
`provider/model#variant` format. Leave it empty to use OpenCode's default
model, or set your own default with `ORQ_DEFAULT_MODEL`:

```sh
# Per task
./orq add --project demo --type code --repo /path/to/repo \
  --model <provider>/<model> --prompt "..."

# Or change the default for every task created without --model
export ORQ_DEFAULT_MODEL="<provider>/<model>"

# Opt out entirely: no default, let OpenCode decide
export ORQ_DEFAULT_MODEL=""
```

`orq run <id>` passes the stored model through to `opencode run --model`. The
dashboard's add-task form has an equivalent optional **Model** field with a
few suggestions. `orq status <id>` shows `Model`, `Cost`, and `Session` after
a run.

The built-in fallback (`opencode-go/deepseek-v4.1-flash`) is only an example:
it may not exist in your account or may be a paid model. Run
`opencode models` to list the identifiers available to you, and set
`ORQ_DEFAULT_MODEL` (or pass `--model`) accordingly.

**Cost per task — how exact is it?** Exact for the individual run, not an
aggregate guess. `opencode stats` is project-wide, so the dispatcher does not
use it for this. Instead:

1. Every dispatch runs with `--title "orq-<taskID>"`, which tags the OpenCode
   session it creates.
2. After `opencode run` exits, the dispatcher finds that session by exact
   title in `opencode session list --standalone --format json` and reads
   `opencode session export --standalone <sessionID>`, whose `info.cost` and
   `info.tokens` are recorded per session.
3. The result is stored on the task (`Model`, `CostNote`, `SessionID`
   columns) and shown on its dashboard card, e.g.
   `▸ $0.0015 · 9,520 in / 85 out tokens`.

Fallbacks and caveats: if the export has no `info.model` (which happens when
no `--model` was passed), the model is taken from the export's messages, then
from the model requested for the task, then from the most frequent
`> build · <model>` line in the run log. If the session lookup or export fails
outright, the task keeps its requested/logged model and simply has no cost
note — no number is invented. The lookup keys off session titles in the newest
sessions list, so it assumes the run's session is still recent and that
OpenCode keeps the `session list` / `export` JSON shape. While a task is
`running`, its card shows the *requested* model (if any) but no cost yet; the
cost appears when the run finishes.

One related detail: OpenCode resolves its working directory from the `$PWD`
environment variable, not just the process cwd. The dispatcher pins both
`PWD` and `cmd.Dir` to the task's repo, so a run launched from the
orchestrator's own directory does not create files in the wrong place.

## Dashboard usage summary

Above the **OFFICE NOW** scene, the dashboard shows a **usage summary** card in
the same pixel-art console style. It aggregates every finished run (tasks with
a recorded `CostNote`) and shows:

- the global totals: cost in USD, input tokens, and output tokens;
- a per-model breakdown with runs, input/output tokens, and cost, sorted by
  cost (ties by total tokens, then model name);
- a simple `No usage yet` state when nothing has run.

These figures come from structured numeric columns on each task
(`cost_usd`, `tokens_in`, `tokens_out`) written by the dispatcher at the end of
a run, not from parsing the human-readable cost note. Runs recorded before
those columns existed only have the text note, so they are not included in the
numeric summary; new runs are.

## Dashboard auto-refresh

The dynamic part of the dashboard (usage summary, the **OFFICE NOW** office, and
the task-card grid) is polled with [HTMX](https://htmx.org)
(`htmx.org@2.0.4`, loaded from unpkg) every 2 seconds and swapped in place, so
running → done/failed changes appear without a manual reload. Only that block is
replaced: the header, project filters, page scroll, and open "View full prompt"
panels stay put (the panels are restored after each swap), so updates are
smooth rather than a full-page flicker. Polling pauses while the browser tab is
hidden.

## Dashboard prompt truncation

Task cards show at most ~140 characters of the prompt (cut at a word boundary,
suffixed with `...`). The full prompt is one click away in a collapsed
"View full prompt" `<details>` element on the card, and in the truncated
text's `title` tooltip. Nothing is truncated in the database.

## How dispatch works

The dispatcher uses OpenCode's one-shot non-interactive subcommand:

```sh
opencode run --auto --standalone [--model <model>] --title "orq-<id>" "<prompt>"
```

- `--auto` auto-approves permissions so the run does not block waiting on a
  TTY.
- `--standalone` talks to a one-off background service instead of relying on
  an already-running shared one.
- There is no `--cwd` flag; the process runs with `cmd.Dir` (and `$PWD`) set
  to the task's repo.
- Credentials come from OpenCode's normal auth store (typically
  `~/.local/share/opencode/auth.json`). A healthy interactive setup needs no
  extra configuration.

`opencode` also exposes `serve` (HTTP/API mode) and a persistent background
service, but a one-shot `opencode run` is the simpler fit for "dispatch one
task, capture the log, get an exit code".

## Troubleshooting

**`EACCES: permission denied` opening `opencode.log`, `auth.json`, or
`opencode.db`.**

This usually means files under your OpenCode data directory were created by
root, for example by a previous `sudo opencode` or a root-owned background
service. Any non-sudo `opencode` invocation, including `opencode --help`,
fails immediately when it cannot open its log file. Stop any running OpenCode
processes first, then fix ownership of your own data directory:

```sh
sudo chown -R "$(id -u):$(id -g)" ~/.local/share/opencode
```

On macOS the directory is normally `~/.local/share/opencode`; on other
platforms, use the equivalent OpenCode data directory. After that,
`opencode --version` and `./orq run <id>` should work as your normal user.

**`Timed out waiting for the background service`.**

OpenCode may try to reach a shared background service that is not running.
`orq` already passes `--standalone` for this reason. If you hit it while
calling OpenCode yourself, either add `--standalone` or start the service:

```sh
opencode run --standalone ...
# or, if you want a shared service:
opencode serve --service
```

**`orq run` fails with `exec: "opencode": executable file not found`.**

`opencode` is not on the `PATH` seen by `orq`. Install it, or launch `orq`
from a shell where `opencode --version` works. The same applies when the
dashboard is started from a desktop launcher rather than a terminal.

**The dashboard and CLI seem to use different tasks.**

They default to `./orq.db` and `./logs` relative to their working directories.
If you start them from different places, export the same absolute `ORQ_DB` and
`ORQ_LOG_DIR` for both.

## What's included and what's not

Included (MVP):

- SQLite task store (`internal/store`) — add, list (optionally by project),
  get by id/prefix, update status and run info.
- CLI (`cmd/orq`) — `add`, `list`, `status`, `log`, `run`, `done`, `fail`.
- Dispatcher (`internal/dispatcher`) — runs `opencode run --auto --standalone`
  in the task's repo, captures stdout/stderr to `logs/<id>.log`, updates
  status from the exit code, and records the model used plus per-session
  cost/tokens.
- Dashboard (`cmd/server`) — pixel-art office with one desk per task; a global
  usage summary card above the office scene (total and per-model cost/tokens);
  long prompts truncated with a collapsed full-text `<details>`; model and cost
  shown on cards that have run; a form to add a task, a **Run** button per
  queued code task, manual **Mark done** / **Mark failed** buttons, and a log
  viewer link.

Not included (left for later):

- No concurrency control if two runs target the same task at once.
- No project-level view beyond the filter query parameter.
- No retry/backoff, task editing/deletion, or dashboard auth (it binds to
  `127.0.0.1` and is meant for local use).
- The dispatcher's 30-minute timeout is fixed; changing it currently means
  editing the source.

## License

MIT — see [LICENSE](LICENSE).
