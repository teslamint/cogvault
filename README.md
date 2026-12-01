# cogvault

A personal knowledge pipeline: drop files into folders you already fill, let an
LLM digest each one into a searchable wiki, and consume the result over MCP, the
CLI, or your phone.

**Status:** v2 Phase 1 complete — all four success criteria met (2026-07-29).
See [ROADMAP.md](ROADMAP.md) for what comes next.

The separate no-backup archive trial supports bounded selected-source manifests,
per-source preservation status and operator-only import of selected PDF/HTML
files. It does not connect to the production wiki or ingest. See
[the trial workflow](docs/deployment/trial.md#selected-source-report-trial-software).

## How it works

Three stages — Phase 1 builds the middle one:

1. **Capture** — nothing to run. The capture surface is directories you already
   fill (e.g. `~/Downloads/_Articles`). A folder your phone syncs into works the
   same way: send a file to an iCloud Drive or Dropbox folder from the share
   sheet, list that folder in `sources[]`, and the scheduled run digests
   whatever lands there. cogvault has no phone app and needs none.
2. **Digest** — `cogvault ingest` scans the configured sources, detects
   unprocessed files by content hash, and routes them through the configured
   LLM backend. Claude Code keeps path-mode ingestion; the local `openai`
   backend first extracts complete PDF text with Poppler and bounded
   English/Korean Tesseract OCR, then sends that text to a ready loopback
   OpenAI-compatible endpoint. Successful pages are indexed (SQLite FTS5) and
   outcomes are recorded in a processing ledger. A launchd-scheduled run makes
   this zero-touch.
3. **Consume** — `cogvault search` and the `wiki_search` MCP tool query the
   digested wiki. Because the wiki can live under iCloud Drive, source pages are
   also readable on a phone in the Files app or any Markdown viewer — no Obsidian
   required.

The vault concept from v1 is gone: `wiki_dir` is the single storage root, and
`sources` are plain directories the ingest pipeline reads directly. See
[docs/decisions/0021-v2-refounding.md](docs/decisions/0021-v2-refounding.md).

### Inspect usage terms

`cogvault terms <wiki-relative-path> --config <path>` displays recorded
conditions and evidence. Missing or incomplete records remain `unverified`;
`recorded` means record completeness, not legal permission.
Automatic ingest preserves supplied conditions and evidence while resetting only
review status. All Markdown writes reject overwrites that drop existing terms.
CLI `search` and MCP `wiki_search` display the same applicability, Where, Level,
conditions, evidence reference, and review status for each result. Unknown
fields remain explicitly unverified; neither interface declares legal permission.
See [the review workflow and isolated fictional demo](docs/usage-terms.md).

## Requirements

- macOS (the launchd automation is macOS-specific; the CLI itself is portable).
- The [Claude Code](https://claude.com/claude-code) CLI (`claude`) when using
  `claudecode`, installed and authenticated non-interactively.
- Go 1.26.1+ to build.
- For the local `openai` backend: Poppler (`pdftotext`, `pdfinfo`, `pdftoppm`),
  Tesseract, and English/Korean language data (`eng`, `kor`).

## Setup

### 1. Build

```bash
make build                         # build + adhoc codesign (default, no certificate needed)
./scripts/install-signed.sh        # Developer ID install + verification + launchd restart
```

The signed installer automatically selects the only valid Developer ID
Application identity. If the keychain contains more than one, pass the full
identity as its single argument:

```bash
./scripts/install-signed.sh "Developer ID Application: <your name> (<team>)"
```

The default `-` identity produces an ad-hoc signature that changes on rebuild.
Use one available Apple signing identity and the same identifier for scheduled
runs. A stable signature gives macOS a stable code requirement to evaluate. It
does not guarantee that macOS will retain any permission decision.

A manual build silently restores the linker's ad-hoc signature and
`Identifier=a.out`, even after a stable identity was applied:

```bash
go build -o cogvault ./cmd/cogvault
```

Run `make build` or `make install` again with the same `CODESIGN_IDENTITY` to
restore the stable identity.

### 2. Create and edit the config (two-step `init`)

`cogvault init` is a two-step flow because the config has no safe defaults for
`wiki_dir`/`db_path`:

```bash
# First run: scaffolds a template config and prints guidance, then stops.
cogvault init
# → created ~/.config/cogvault/config.yaml; edit wiki_dir/db_path/sources, then re-run cogvault init
```

Edit `~/.config/cogvault/config.yaml`:

```yaml
wiki_dir: /Users/you/Library/Mobile Documents/com~apple~CloudDocs/cogvault-wiki  # absolute, writable root
db_path: /Users/you/.local/state/cogvault/cogvault.db                            # absolute, OUTSIDE the synced folder
sources:
  - path: /Users/you/Downloads/_Articles
    types: [pdf]        # Phase 1 digests PDFs only; the filter skips e.g. .webp
llm:
  backend: claudecode
```

For a local OpenAI-compatible provider, configure a loopback API root and a
ready model. Cogvault validates Poppler, Tesseract, and `eng`/`kor`, then
checks `<base_url>/models` before constructing the adapter; failures occur
before ledger construction. The `openai` backend accepts `pdf`, `md`,
`markdown`, and `txt` sources; text over `max_input_chars` fails instead of
being truncated. If the provider requires a key, set `api_key`; cogvault sends
it as `Authorization: Bearer <api_key>`.

```yaml
llm:
  backend: openai
  model: qwen3.8:27b
  base_url: http://127.0.0.1:11434/v1
  max_input_chars: 1000000
  # api_key: sk-local   # optional, only when the provider requires one
```

Notes on paths: a leading `~/` is expanded; every other path must be absolute; a
`~` elsewhere in a path (like iCloud's `com~apple~CloudDocs`) stays literal. Keep
`db_path` outside the synced wiki folder so iCloud never syncs or evicts the DB.
A source may not contain, be contained by, or equal `wiki_dir`.

```bash
# Second run: creates the wiki dir, _schema.md, and the database.
cogvault init
```

### 3. Digest the backlog

Preview first, then run in bounded batches (each PDF costs one LLM call, ~30-40s):

```bash
cogvault ingest --dry-run          # list what would be digested; writes nothing
cogvault ingest --limit 10         # digest at most 10 files (quota / batch control)
cogvault ingest                    # digest everything pending
```

The run prints a per-file report and continues past failures. Per-file failures
do not fail the run (exit code stays 0); only a run-level error is nonzero.

### 4. Search and serve

```bash
cogvault search "your terms"       # full-text search over the wiki
cogvault serve                     # MCP stdio server (register in your MCP client)
```

`cogvault serve` also supports two network transports for remote clients (the
Claude apps, ChatGPT) or Claude Code over a tunnel — `--transport sse` or
`--transport http` (Streamable HTTP) — gated by `auth.mode: none` (loopback
only, the default), `bearer`, or `oauth`. `--public-url` has no function
under the default `auth.mode: none` and cogvault refuses to start with both
set together, so set `auth.mode: bearer` or `auth.mode: oauth` in your config
file before using `--public-url`.

In `~/.config/cogvault/config.yaml`:

```yaml
auth:
  mode: bearer
```

Then:

```bash
export COGVAULT_BEARER_TOKEN=$(head -c 32 /dev/urandom | base64)
cogvault serve --transport http --public-url https://cogvault.example.com
```

Full setup — tunneling, `--public-url`, identity-provider prerequisites, and
the security posture — is in
[docs/deployment/remote-mcp.md](docs/deployment/remote-mcp.md); read it
before exposing either transport to the internet.

### 5. Schedule zero-touch ingest (launchd)

The default interval is 3600s (1 hour). The local `openai` backend requires
Homebrew Poppler and Tesseract. Install Korean language data alongside the
English data before scheduling PDF ingestion:

```bash
brew install poppler tesseract tesseract-lang
tesseract --list-langs             # must include eng and kor
```

launchd's PATH excludes Homebrew and `~/.local/bin`, so the template sets an
explicit PATH containing `/opt/homebrew/bin` and the Claude CLI directory.
Install one signed binary first:

```bash
./scripts/install-signed.sh
```

Copy and load the scheduled ingest job:

```bash
cp deploy/com.teslamint.cogvault.ingest.plist ~/Library/LaunchAgents/
```

Edit the copied template's binary and home-directory placeholders for this
machine. Load it initially, or reload it after edits:

```bash
launchctl bootout gui/$(id -u)/com.teslamint.cogvault.ingest 2>/dev/null || true
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.teslamint.cogvault.ingest.plist
```

Before starting a complete ingest, verify the configured filesystem operations
under launchd. The script requires an absolute, regular, executable, signed
binary. It uses the installed binary directly, not a copy.

```bash
COGVAULT_BIN="$HOME/bin/cogvault" \
COGVAULT_CONFIG="$HOME/.config/cogvault/config.yaml" \
scripts/check-scheduled-access.sh
```

The script creates a temporary label named
`com.teslamint.cogvault.access-check.<uid>.<random>.<random>`. It launches the
same sealed binary twice. Observe both launches. Approve only a prompt that
names a configured path. Record and stop on an unexpected Documents, Pictures,
network-volume, or AppData prompt. The second launch should not show another prompt for the same checked operation.
This observation is evidence about those two runs, not proof of TCC persistence.

Each run probes `wiki_dir`, the `db_path` parent, and configured source roots.
An iCloud File Provider path can resolve to local storage. A configured network
path is checked as configured; the script does not discover mounted shares.

On success, the script unloads the temporary job and removes its private files.
On failure, it unloads the job and retains the 0600 plist and logs. It prints
`retained access-check artifacts: <dir>` and
`delete after inspection: rm -rf '<dir>'`. If unload fails, it also prints
`recover job: launchctl bootout 'gui/<uid>/<label>'`.

Passing twice does not prove that a complete ingest will run without prompts.
It does not prove access to unconfigured Documents, Pictures, Photos Library,
or network shares. It does not prove that macOS stored a TCC decision.

After the access check, start the real scheduled job:

```bash
launchctl kickstart -k gui/$(id -u)/com.teslamint.cogvault.ingest
```

This test must use launchd, not a manual `cogvault ingest` in a terminal:
macOS attributes a terminal-spawned process to the terminal, so a manual run
tests the terminal process context instead of the scheduled process context.

- **Auth**: `claude` must resolve auth non-interactively under launchd (it does
  when subscription auth is in the login keychain and the GUI session is active).

User-level Claude Code hooks that invoke `node` will log harmless "node: command
not found" errors under the template's minimal PATH — they don't affect ingest's
exit code or result. Extend PATH with the node directory in the plist if the
noise bothers you (see O1 spike finding 2 in
[docs/research/o1-headless-pdf-verification.md](docs/research/o1-headless-pdf-verification.md)).

The template passes `--run-log-dir ~/Library/Logs/cogvault/runs` (expanded).
Each run that digests, fails, gets a new refusal, archives, hits a source-error,
or ends in an error writes its own `ingest.<start>.<pid>.err.log` there, with a
timestamp on every line. Runs with nothing to do create no file. The ledger
keeps only the latest state per file, so these files are the per-run history.

`~/bin/cogvault` also backs the `com.teslamint.cogvault` `serve` job. A running
`serve` process keeps using the pre-install image, so restart that job after an
install when the new identity must apply to it too.

## Migrating from v1

v2 uses a fresh wiki root and database — there is no in-place upgrade.

1. Copy your existing `_wiki` pages from the old vault into the new `wiki_dir`.
2. Run `cogvault init` (it indexes the copied pages).

Accepted loss: v1 also indexed raw vault notes (`scope=vault` search); v2's index
contains wiki pages only, so full-text search over un-digested vault notes is gone
until a later phase digests markdown sources. See
[0021](docs/decisions/0021-v2-refounding.md).

## Development

```bash
make test                          # go test -race ./...
make clean                         # remove built binary
```

## Project docs

- [ROADMAP.md](ROADMAP.md) — forward-looking summary with canonical owner references
- [SPEC.md](SPEC.md) — public behavior and contract canon
- [DESIGN.md](DESIGN.md) — architecture, package boundaries, and component boundaries
- [CONCEPTS.md](CONCEPTS.md) — shared terminology
- [docs/decisions/](docs/decisions/) — durable project decision records
- [docs/specs/2026-07-22-refound-capture-pipeline-design.md](docs/specs/2026-07-22-refound-capture-pipeline-design.md)
  — approved v2 design that complements `SPEC.md` and `DESIGN.md`
- [docs/context/project-background.md](docs/context/project-background.md) — non-canonical background, history, and archaeology
- [CLAUDE.md](CLAUDE.md) and [AGENTS.md](AGENTS.md) — agent entrypoints and routing guides, not product canon
- [docs/decisions/0022-repository-working-conventions.md](docs/decisions/0022-repository-working-conventions.md)
  — repository-wide working and verification conventions
- [docs/decisions/0023-stale-agent-convention-reconciliation.md](docs/decisions/0023-stale-agent-convention-reconciliation.md)
  — current documentation-maintenance and context-propagation boundaries
- [docs/plans/](docs/plans/) — non-canonical working notes that may become stale

## License

[MIT](LICENSE)
