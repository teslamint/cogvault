# Design Document — cogvault v2

Spec: `SPEC.md` (v2). This document covers **how** the spec is realized.
Refounding rationale: `docs/decisions/0021-v2-refounding.md`.

---

## 1. Component dependency graph

```
cmd/cogvault/main.go
    │
    ├──────────────┬───────────────────────────┐
    ▼              ▼                             ▼
┌─────────┐   ┌──────────┐                 ┌──────────┐
│ mcp/    │──▶│ storage/ │◀────────────────│ ingest/  │──┐
│ server  │   │ fs       │                 │ (ledger) │  │
│ tools   │──┐└──────────┘                 └──────────┘  │
└─────────┘  │ ┌──────────┐   ┌──────────┐     │  │      │
             ├▶│ index/   │──▶│ adapter/ │◀────┘  │      │
             │ │ sqlite   │   │ obsidian │        ▼      │
             │ └──────────┘   └──────────┘   ┌──────────┐│
             └▶ adapter/obsidian             │ llm/     ││
                                             │ claudecode│
   ingest/ reads sources[] directly ────────┴──────────┘│
   (plain os calls, NOT through storage) ◀───────────────┘

all packages ──▶ errors/, config/
mcp/, cmd/     ──▶ gitutil/
storage/, ingest/, cmd/ ──▶ terms/
mcp/, cmd/cogvault/ ──▶ internal/evidence/
internal/evidence/ ──▶ terms/
```

Unidirectional, no cycles. Two new packages in v2: `internal/llm` and
`internal/ingest`. `ingest` composes `storage` (wiki writes), `index` (Add),
`llm` (Digest), and `config`, and additionally reads source files directly.

`internal/gitutil` (0024) is a leaf package: it imports nothing from cogvault,
so both `internal/mcp`
(per-file auto-commits) and `cmd/cogvault` (the post-ingest whole-tree
snapshot) both depend on it without either depending on the other for it.
`cmd/cogvault` does import `internal/mcp` — the point is that sharing a
mechanism needs a common leaf, not a direction change. An earlier reading
treated "cmd depends on mcp, not the reverse" as a reason to duplicate the
commit logic, which instead produced two copies that drifted apart and would
have needed every
concurrency and signal fix applied twice.

`internal/terms` is another leaf package shared by storage, ingest, and CLI
capture/inspection. It owns metadata decoding, text-preserving encoding,
automatic review-state reset, and structural evidence-loss checks. It does not
open storage, access a DB, call an LLM, or decide legal permission.

`internal/evidence` handles research-evidence frontmatter validation and search
summarization. It reuses `terms.Parse` and depends on no storage implementation;
validation accepts a `FileChecker` interface (`IsFile(path) (bool, error)`),
implemented by `storage.Storage`.

---

## 2. Component design

### 2.1 errors

Sentinel error package (SPEC §4.1). Mapping lives in `mcp/tools.go` `mapError`.
The ingest error classes (§4.2) are separate: `llm.ErrTransient` and
`llm.ErrRefused` plus an internal `failureClass` enum
(permanent/transient/refused/infra) in `internal/ingest`. `ErrRefused` is
terminal only under the same configured model and content hash and consumes no
permanent attempt.

### 2.2 config

```go
type SourceDir struct { Path string; Types []string }
type LLMConfig struct { Backend string; Model string }
type Config struct {
    WikiDir, DBPath     string
    Sources             []SourceDir
    Exclude, ExcludeRead []string
    Adapter             string
    ConsistencyInterval int
    MaxFileSizeMB       int            // default 32; ingest uses int64(v)<<20
    LLM                 LLMConfig
}
func Load(configPath string) (*Config, error)   // explicit path, no vault discovery
func Save(configPath string) error
func DefaultConfigPath() (string, error)         // ~/.config/cogvault/config.yaml
func (c *Config) SchemaPath() string             // "_schema.md" (root-relative)
```

`expandTilde` applies to `WikiDir`, `DBPath`, and each `Sources[i].Path`
(leading `~/` or exact `~` → `$HOME`; `~` mid-path literal). `validate` requires
those three absolute after expansion and rejects overlaps via
`adapter.HasPathPrefix` — the prefix/`..` path predicates live once in
`internal/adapter` (`HasPathPrefix`, `ContainsDotDot`) and config/storage
delegate to them; the former per-package copies were drift-prone duplicated
logic. Responsibility boundary unchanged (0001): config validates path-string
safety and policy; filesystem existence/permissions are enforced by
storage/runtime. Source directory existence is checked at ingest runtime, not
config load.

`GitConfig` (0024) adds `Git.AutoCommit string` (`"off"` default, `"write"`,
or `"write+ingest"`), validated against `ValidGitAutoCommitModes()` the same
way `Auth.Mode` is validated against `ValidAuthModes()`. `CommitsOnWrite()`
and `CommitsOnIngest()` are the two call-site predicates `internal/mcp` and
`cmd/cogvault` read instead of comparing the string directly.

### 2.3 storage/fs

```go
type FSStorage struct { root string; cfg *config.Config; mu sync.Mutex }
```

`root` is the absolute `wiki_dir` (single mode). The path pipeline is unchanged
(raw `..` check → `filepath.Clean` → abs → per-component symlink check →
per-method checks). The v1 `Write` wiki-prefix check is **deleted**: the whole
root is writable except `_schema.md` (guarded via `cfg.SchemaPath()`). New
`Stat(path) (int64, time.Time, error)` uses `resolvePath` + `os.Stat` with the
existing error mapping, feeding the index stat-gate. When the path is missing,
`Stat`, `Read`, `Write`, `Delete`, `Move` (source and destination), `SameFile`,
`Exists`, and `IsFile` retry the NFD spelling of the name when the store's
NFD fallback is on. It is off by default; only `cogvault ingest` turns it on
(`EnableNFDFallback`), and only on macOS. MCP tools and other commands keep
exact-path lookups, because the retry is not a general file-name policy: on a
normalization-sensitive filesystem, such as the NAS disk under the container
deployment, the two spellings can be separate files.
`Write` updates an existing
NFD-named file instead of creating a second spelling, and an NFD name too long
for the filesystem counts as no alias. The alias goes through `resolvePath`,
so a symlink is still rejected; `exclude_read` entries and paths compare in
NFC, so an excluded path stays excluded in either spelling. The macOS SMB
client can stop resolving an NFC
name after a directory listing while the NFD name still resolves, and ingest
would otherwise treat the page as missing and re-digest its source.
`Exists(path)` checks for
any existing path; `IsFile(path) (bool, error)` returns true only for regular
files and, like every method, rejects a symlink component with `ErrSymlink`;
excluded-read and missing paths return false.
`SameFile(a, b) (bool, error)` compares two resolved paths with `os.SameFile`
(missing path → `ErrNotFound`), so ingest can tell an APFS
normalization-equivalent alias from a distinct old page.
`Move(src, dst string) error`
resolves both paths, acquires the mutex, creates the destination parent directory,
and calls `os.Rename`; used by the ingest orphan sweep to archive pages.
`exclude_read`/schema permission checks happen before existence checks on both
source and destination. For allowed paths, missing source returns `ErrNotFound`
before destination occupancy is checked, and an occupied destination returns an
error that wraps `os.ErrExist`. Single global write mutex retained (0006).
`Write` checks an existing Markdown page with `terms.CheckOverwrite` under that
same mutex, after path/permission checks and before mutation. Dropping non-empty
purpose, conditions, scope, where, level, or evidence is rejected rather than silently merged.
Callers therefore index exactly the bytes they successfully write. Broken
metadata without a parseable declaration remains repairable.

`isGitControlled` (0024, third correction pass) hard-rejects every mutating
method — `Write`, `Delete`, and both ends of `Move` — for any path with a
`.git`, `.gitattributes`, or `.gitmodules` component at any depth, compared
with `strings.EqualFold`. This sits *outside* the configurable exclude lists
on purpose. It is not a visibility rule: `git add` executes the clean filter
`.gitattributes` names, with the command line taken from `.git/config`, so a
writable pair of those files turned the auto-commit path (§2.12) into
arbitrary command execution as the server process on the next ordinary
write. Reproduced end-to-end before the fix. An operator editing
`exclude`/`exclude_read` — which otherwise only affect search and listing —
must not be able to reopen that. The case-insensitive comparison is equally
load-bearing: APFS (macOS default, the primary platform here) resolves
`.GIT/config` to the real `.git/config`, so a case-sensitive check was a
complete bypass — also reproduced end-to-end, marker file and all. Matching
is uniform rather than filesystem-dependent so the boundary cannot vary by
host. `.gitignore` stays writable: it selects paths, it never names a
command to run.

### 2.4 adapter/obsidian

Unchanged from v1 (`scanner.go` + `parser.go`; frontmatter, tag, dataview
extraction). It parses wiki pages under `wiki_dir`. Wikilink finding and
resolution live in `internal/wikilink`, shared by the obsidian parser, `lint`,
`graph`, ingest, and `wiki_write`, so all of them agree on what a broken link
is. Resolution compares names in Unicode NFC form because iCloud and macOS can
store Hangul file names decomposed (NFD). Ingest lists wiki pages with the
obsidian scanner whatever adapter is configured; both adapters scan identically.

### 2.5 index/sqlite

```go
type SQLiteIndex struct {
    db *sql.DB; cfg *config.Config; root string
    lastConsistency atomic.Int64
    mu sync.RWMutex; ccMu sync.Mutex; useTrigram bool
}
```

v2 changes:

- **`Search(query, limit)`** — the `scope` parameter and `appendScopeFilter` are
  removed; the index holds wiki pages only. `matchQuery` quotes each
  whitespace-separated token individually and joins with implicit AND —
  whole-query quoting (the old `escapeMatch`) made every multi-word query a
  strict adjacent-phrase match and missed non-adjacent hits (F1/SC3). The
  LIKE fallback orders by path.
- **Schema versioning** — `PRAGMA user_version=3` replaces the `mod_time`-column
  sniffing migration. A DB with tables at `user_version < 3` is dropped and
  recreated. `file_meta` gains `size INTEGER`, `mtime TEXT`, and
  `category TEXT DEFAULT ''` (F8: source-type classification).
- **busy_timeout** — every connection (via the pooled DSN pragma) sets
  `busy_timeout=5000` so multi-process contention waits instead of failing. One
  exception: `Add`'s DELETE-then-INSERT runs in a DEFERRED tx whose FTS5 DELETE
  reads shadow tables first; a concurrent committed writer makes the write upgrade
  return `SQLITE_BUSY_SNAPSHOT`, which `busy_timeout` does not retry. Ingest
  classifies this infra (attempts spared, self-heals next run); it is a documented
  limitation (`docs/deviations/2026-07-22-busy-timeout-fts-write-write.md`).
- **Stat-gate** — `CheckConsistency`'s scan callback calls `store.Stat(path)`
  first and only `store.Read` + re-hashes when size or mtime differ from the
  stored row. Dataless/eviction read errors stay per-file warnings (existing
  `errs` join path). This bounds iCloud re-download cost.

`Add` remains a pure indexing API (hash + FTS, single TX, no disk access);
direct `Add` calls pass zero size/mtime, CheckConsistency threads real values.

### 2.6 llm (new)

```go
type DigestRequest struct { SourcePath, SchemaText, PageSlug, SourceExt, SourceText string }
type DigestResult  struct { PageContent string }
type InputMode uint8 // PathInput or TextInput
type Adapter interface {
    Digest(ctx context.Context, req DigestRequest) (*DigestResult, error)
    Name() string
    InputMode() InputMode
}
var ErrTransient error
var ErrRefused error
func NewClaudeCode(binPath, model string, opts ...Option) *ClaudeCode
func NewOllama(baseURL, model string, opts ...Option) *Ollama
func NewOpenAI(baseURL, model string, opts ...Option) *OpenAI
func CheckOpenAIReady(ctx context.Context, baseURL, model string) error
func WithTimeout(d time.Duration) Option
```

**Responsibility**: define the digestion contract and two backends sharing the
`Option`/`WithTimeout` construction seam (timeout comes from
`llm.timeout_seconds`, default 5m). `claudecode`
runs `claude --print --output-format json --allowedTools "Read"` with the prompt
(schema text + instructions + absolute source path) on **stdin** (avoids ARG_MAX),
a per-call timeout, strips an optional leading ``` fence and the fence that
closes it, with any text after it (`FenceBody`: a fence line has at most three
leading spaces and no leading tab (`IsFence`, used for the opener as well); a
fence with an info string opens an inner block closed only by
a bare fence at least as long; then, as a heuristic for model replies, an odd
count of the remaining bare fences at least as long as the opener means the
last one closes), and
parses stdout as an event array. Only the final `type: "result"` event can
classify structured output or provide a diagnostic. `buildPrompt`
uses `SourceExt` to emit a type-aware read instruction (PDF/markdown/generic) and
carries the `category` classification instruction (article | legal | reference)
directly in code — not dependent on the wiki's `_schema.md` version. Error
classification and message selection are separate passes. A final
`terminal_reason: "api_error"` is refusal-classifiable even when `is_error` is
false; otherwise structured refusal classification requires `is_error` plus
`error_during_execution`. Classification checks that eligible result, stderr,
and non-JSON-looking plain stdout before selecting a message, so policy evidence
in one stream wins over a generic failure in another.

`ollama` POSTs `/api/generate` (non-streaming) with the same prompt and
classifies like claudecode's spirit, not its letter: HTTP 408/429 and all 5xx
are `ErrTransient` (Ollama returns 500/503 while a model loads or under load —
burning the ledger's bounded attempts on those would permanently exhaust files
over self-healing blips), other 4xx are permanent client errors, transport
errors are transient, and the response is fence-stripped with the same
`stripFence` as claudecode so ```-wrapped model output is not a permanent
parse failure.

`openai` POSTs `<base_url>/chat/completions` (non-streaming) with the schema as
the system message and the extracted source text as the user message. It asks
for a strict `response_format` JSON schema and renders the page itself, so the
model never writes frontmatter or section headings: in the markdown format, a
local 4B model often omitted the frontmatter, wrapped it in fences, or renamed
the required sections. In a 29-source eval (2026-12-04), the markdown request
passed validation for 21 sources and kept all three required headings on 1 page;
the JSON request passed 28 and 29 of 29 with all headings. That eval also showed
summaries as short as 124 characters and summaries in Chinese, so the schema
requires a 400-character `summary` and the instruction asks for Korean text.
`usage_terms` is nullable and kept only with a quote found in the source,
because a required record was filled with invented terms for 24 of 28 pages.
The adapter re-checks the reply, since a server may ignore `response_format`.
The reply contract is part of the `openai` digest profile, so items exhausted
under the markdown format retry once. It sends
`reasoning_effort: "none"` and `max_tokens: 16384`: with reasoning enabled, a
local reasoning model (Strata `iq3_s`) generated up to 40,000 tokens without a
page, past both Strata's 300 s gateway wall (HTTP 502, transient) and the digest
budget. Each schema string also has a `maxLength` in characters, so a
strict-schema server closes a string the model keeps repeating: one 98-page
source reached the 16,384-token cap once, and the same request later finished
in 679 tokens. The limits bound characters, not tokens, so they make the cap
unlikely to be reached but do not guarantee it. Every limit is below 2,000,
because llama.cpp compiles a string limit into a grammar repetition and
rejects (build `b8635075`) or ignores (current master) one of 2,000 or more.
The server cuts a string at its limit mid-sentence, so the instruction asks for
shorter lengths (title 150, summary 1,500, key point 300 characters) and for
key points in the model's own words: the one key point cut at 500 copied source
sentences. In a replay of 6 sources, 36 runs per prompt, every run ended with
`stop`; Korean summaries were 27 of 36 with the old prompt and 25 with the new
one. Only summaries and key points were measured: under the new prompt none
reached its limit (longest summary 1,916, key point 285). The old prompt cut
one key point; one event is too few to show that the new prompt reduces cuts. The
adapter does not re-check these upper lengths, since a longer reply from a
server that ignores `response_format` is still a usable page.
The user message ends with the Korean rule, in Korean, after the source text.
With the rule only in the system message, 93 of 651 summaries were not Korean,
mostly from English sources. In a replay of 15 sources, 3 runs each, the 12
sources chosen for non-Korean summaries went from 1 to 12 with mostly Korean
summaries (at least 2 of 3 runs), and the 3 Korean controls stayed Korean;
asking for a translated title instead reached 5 of 12. Titles often stay in
English, one of 45 replies copied a reminder sentence into its summary, and
repeated summary sentences rose from 6 to 13 across the 45 replies.
`finish_reason: "length"` stays permanent, so a source whose page never fits
does not retry on every run. HTTP classification matches `ollama`, plus an unloaded-model
4xx message is transient. In both backends a failure while reading the
response body (for example the digest deadline expiring after the headers, while
a slow model is still generating) is transient. A reply with no usable choice is
permanent, and its body is returned with the error so ingest can save it as a
rejected reply. A configured `llm.api_key` is sent as
`Authorization: Bearer <api_key>` on both the `/models` readiness check and the
digest request; without it, neither request carries an `Authorization` header.
A non-JSON reply (after fence stripping) without frontmatter whose last line
only says the generation was cancelled, such as
`(canceled by you mid-generation. Sorry!)`,
is transient: a local model returned it with HTTP 200 and `finish_reason:
"stop"`, alone or after an echoed instruction paragraph, and the same request
produced a valid page on a later try. Only the observed notice forms match,
including the second sentence `You may have said stop or taken an action that
interfered with the generation of tokens.`; any other text after the notice is
permanent, so it consumes attempts. Any other non-JSON reply is permanent.

The ingest runner appends common source-fidelity guidance to the schema text
passed to every adapter, retaining each backend's existing text/path input
contract. PDF metadata and HTTP(S) link annotation destinations are read by
`internal/extract` with `pdfinfo` (128 KiB output cap, its own 30-second
deadline) and written as reserved frontmatter by ingest after model output
validation. The read happens before the digest budget starts, so a slow
`pdfinfo` never shortens the model call. The source is opened without
following a final symlink, must be a regular file, and reaches `pdfinfo` as
descriptor 3 (`/dev/fd/3`), so a path swapped to a symlink after the scan is
refused. Metadata output over the cap fails the read; link output over
the cap is cut at the last complete line, so a link-heavy PDF keeps its title
and author. A failed link listing keeps the title and author with status
`partial`. The first PDF link is not promoted to a canonical URL. Missing
auxiliary metadata does not consume a digest retry; `pdf_metadata_status`
records availability.
Per-file stage durations are logged for extraction (including metadata), model
inference, and post-processing using only duration values and a source hash
prefix, without source text or URL values. A failed model call is logged as
`stage_reached=inference`. Logs include the input mode (`path` or `text`): for
path-input adapters, provider-side file reading occurs inside the reported
inference duration, not the extraction duration.

Ingest, not the adapter, writes `ingested_at` from the run clock after
validation; models were observed inventing it from stale prompt dates or the
document's own date.

`isRefusalText` canonicalizes each candidate, then accepts only a candidate
beginning `policy refusal:`, or the anchored case-insensitive provider grammar
`^api error:\s*(?:refused\b|safeguards flagged\b|fable 5(?:'s|’s) safeguards flagged\b)`.
Generic `api_error`/`API Error:` messages, unknown provider-name safeguard
envelopes, quoted or negated phrases, embedded or suffix-only phrases, and
`connection refused` are transient, including on an exit-zero final API error.

Structured diagnostic persistence is stricter: the final event must have
`is_error == true`, must carry `api_error` or `error_during_execution`, and its
trimmed result must be non-empty, contain no CR/LF, and not begin with
frontmatter, a Markdown heading, or a code fence. After refusal classification, message
precedence is safe structured result, stderr, non-JSON-looking plain stdout,
then process error. Malformed, wrong-shaped, or final-result-less stdout that
begins with `{` or `[` is never reused as plain text. Recognized ANSI SGR/OSC is
removed, Unicode whitespace collapses to one ASCII space, and remaining Unicode
Control/Format (`Cf`) runes become `U+FFFD` before both classification and
display. Diagnostics over 2,000 runes retain 1,999 plus `…`.

**Capture bounds** (F16): stdout and stderr from the CLI subprocess are captured
through a bounded buffer that rejects an entire write chunk crossing its cap
without storing any of that chunk. The subprocess-facing `cappedWriter` handles
that capacity error, latches overflow, and reports the rejected bytes as consumed
so pipe draining continues through EOF. Later writes are discarded. Defaults:
stdout 4 MiB, stderr 1 MiB. Whole crossing-chunk loss is accepted; no partial
prefix of that chunk is retained. If stdout overflows, Digest returns a permanent
error (not transient — a deterministic oversized output would retry forever under
the transient unlimited-retry rule, repeating the F6 failure mode). The overflow
check runs after refusal classification so a refusal envelope on stderr still
outranks the overflow. Stderr overflow requires no special handling because the
diagnostic pipeline already bounds to 2,000 runes.

A future local backend implements the same interface without touching `ingest`.

### 2.7 extract (new)

`PDFExtractor` owns bounded Poppler/Tesseract subprocesses. It first runs
`pdftotext`; usable complete text skips OCR. Otherwise it preflights page count
and per-page dimensions with `pdfinfo` (parsing both the whole-document
`Page size:` and ranged `Page N size:` forms), rejects pages over the pixel
cap, renders one page at a time to an owned temporary file with `pdftoppm
-singlefile` (its `-png … -` stdout form emits nothing on some Poppler
builds), enforces a rendered-image byte cap, and OCRs each image with
`tesseract -l eng+kor`. The aggregate collector enforces `max_input_chars`
and preserves page order.
`ValidatePrerequisites` exposes the command and language names checked by the
CLI before the OpenAI adapter or ingest ledger is constructed.
`Extractor` dispatches by extension: `.pdf` goes to `PDFExtractor`; `.md`,
`.markdown`, and `.txt` are read whole and returned verbatim after a UTF-8 check
and the same complete-only `max_input_chars` check (over-limit fails, never
truncates). Ingest constructs `Extractor`; any other extension is an error.

### 2.8 ingest (new)

```go
type Runner struct { /* cfg, store, idx, llm, dbPath, ledger, seams */ }
func New(cfg *config.Config, store storage.Storage, idx index.Index,
         llmAdapter llm.Adapter, dbPath string) (*Runner, error)
func (r *Runner) Run(ctx context.Context, opts RunOptions) (*Report, error)
func (r *Runner) Notify(report *Report)
func (r *Runner) Close() error
func AttentionRows(dbPath, model string, profile ...string) ([]AttentionRow, error)
type RunOptions struct { DryRun bool; Limit int; Origin string }
```

**Responsibility**: orchestrate the digest stage. `Run` acquires an exclusive
`flock` on `<dir(dbPath)>/ingest.lock` (fail fast → `ErrAlreadyRunning`). Before
the main file loop, `sweepOrphans` queries success rows and archives pages whose
source files no longer exist on disk to `sources/_archived/`, but only when an
exact source-dir snapshot still contains at least one tracked survivor and
exactly one missing success-row source. Zero-survivor and multi-missing states
are treated as ambiguous and remain unchanged. `sweepOrphans` reads the exact
directory entries again before each move, so a restored source cancels that
archive action. Source-dir snapshot errors log/report and skip that directory
unless the error is context cancellation. `Run` checks cancellation before sweep,
before each sweep candidate, and between scanned files; cancellation stops future
mutations but does not roll back rows already completed. The main loop then scans
each `cfg.Sources` dir **top level only** (`os.ReadDir` + `os.Lstat`, skipping
dirs and symlinks) applying the type filter, configurable size cap (default 32MB,
`cfg.MaxFileSizeMB`), and 2m settle window,
streams a sha256 hash (`hashFile`, no full file in memory), looks up the ledger,
calls `Storage.Stat` for found `success` rows, and reports `Unchanged` only when
that page still exists. `ErrNotFound` falls through to re-digest the present
source; other stat errors increment `Failed`, append `actionFailed` with
`stat wiki page: <error>`, and leave the success row unchanged. For re-digestion
it validates the page's frontmatter from bytes, resolves the collision-aware page
path, writes through `storage`, indexes via `idx.Add`, and finalizes the ledger
row. It honors ctx cancellation between files (partial report + wrapped ctx
error) and releases the lock via defer. Error classes drive `attempts`
(permanent ++, transient/refused/infra unchanged; §4.2). Refused rows persist
the configured model and are skipped only while both model and content hash are
unchanged; either change permits a re-attempt. Historical refused rows are not
reclassified or migrated.

After validation, `digestOne` preserves a structured source `usage_terms` record
independently of LLM output. Source metadata takes precedence over existing wiki
metadata, which takes precedence over a generated candidate. The leaf package
`internal/terms` copies the selected record, resets only review status to
`unverified`, and removes reviewer/date claims. Conditions and evidence remain.
Source Markdown and extracted source text use the same parser. Missing source
terms on regeneration retain the existing declaration. Both storage and indexing
receive the same encoded bytes; serialization errors retain the permanent class.
No input terms are inferred from URLs, access price, or unrelated licenses.
The ledger resolves the previous successful/superseded page by source identity,
not the new content hash or destination slug. Cross-destination writes also
check the prior record for loss, covering hash-derived slugs.
The shared parser handles UTF-8 BOMs like the Markdown adapters and retains
date/timestamp scalar text so evidence is not reformatted into a different instant.

`Run` adds a `NewAttention` entry when the current run first reaches an
exhausted or refused state. `Notify` formats those entries for best-effort
delivery after a successful scheduled run. The Darwin notifier passes the
title and body as `osascript` arguments. It uses `exec.CommandContext` with a
five-second timeout. Other platforms use a no-op notifier.

**Ledger** (`ledger.go`): owns its **own** `sql.Open("sqlite", dsn)` to `db_path`
with DSN pragmas `busy_timeout(5000)` + `journal_mode(WAL)` on **every** pooled
connection (not a one-shot `PRAGMA` exec). The `index` package never touches the
`ingest_ledger` table; WAL + busy_timeout make the second connection to the same
DB file safe. DDL and transitions (`lookup`, `supersedePrevSuccess`, `upsert`) per
SPEC §10.6.

`AttentionRows` opens only the ledger connection. It selects the latest row
for each source path using `MAX(rowid)`. It returns
exhausted and refused rows for the current model. A missing database returns
an empty result without creating files.

**Report** (`report.go`): builds the `Report` struct + a `String()` renderer;
printing is the CLI's job. Actionable transient diagnostics flow unchanged from
the adapter error into the per-file report error and, when the ledger write
succeeds, ledger `last_error`; the adapter's eligibility, shape,
canonicalization, and 2,000-rune gates run before that persistence boundary.

### 2.9 mcp

`server.go`: registers seven tools (`wiki_read`, `wiki_write`, `wiki_delete`,
`wiki_list`, `wiki_search`, `wiki_scan`, `wiki_parse`) via `registerTools`,
each wrapped in `noExtra`, which sets `InputSchema.AdditionalProperties =
false` on every tool's advertised schema (`mcp.NewTool` itself does not).
mcp-go's dispatcher never validates call arguments against the schema, so this
changes only what `tools/list` advertises, not runtime enforcement — a stray
argument (e.g. the `scope` param `wiki_search` no longer takes) is still
silently ignored by the handler, not rejected. Every tool also declares
`ReadOnlyHintAnnotation`/`DestructiveHintAnnotation` explicitly: `wiki_write`
and `wiki_delete` are the only two marked non-read-only/destructive; the other
five are read-only, non-destructive. `IdempotentHint`/`OpenWorldHint` stay at
`mcp.NewTool`'s library defaults and are not part of this contract.
`wiki_search` and `wiki_read` descriptions end with `synthesisSaveHint`, which
tells the model to save a multi-page answer under `synthesis/` with
`type: synthesis` and `sources:`. It repeats the schema's Q&A feedback-loop
rule at the point of use, because some clients do not surface server
instructions to the model.

`tools.go`: `wiki_search` drops the `scope` parameter; tool descriptions say
"wiki root" instead of "vault". `handleWikiSearch` calls `idx.Search(query,
limit)`. `handleWikiDelete` calls `store.Delete`, removes the path from the
index if it was indexed, then unconditionally calls `gitAutoCommit`, a thin
wrapper over `gitutil.Commit` (§2.12) that only chooses the pathspec and the
log wording; it best-effort `git add`s and `git commit`s the deletion when
`wiki_dir` is a git repository — failures are logged, not returned as a tool
error (§2.11 covers the authorization layer that gates this over the
network). "Unconditional" means the call always happens, not that it always
commits: `git add` on a path git never tracked (e.g. under the default
`git.auto_commit: off`, where `wiki_write` never committed it) fails with
no matching pathspec, so that delete produces no commit either.
`handleWikiWrite` calls the same `gitAutoCommit` after a successful write
only when `cfg.Git.CommitsOnWrite()` (default false) — this is the only
conditional caller; `wiki_delete`'s call is unconditional and predates 0024.
`handleWikiWrite` appends `evidence.Validate` warnings after frontmatter and
wikilink warnings. `handleWikiSearch` adds a bounded `evidence.Summary` to each
result, using `UnavailableSummary` when the page read fails. Both use the shared
`internal/evidence` contract; search does not resolve refs. `server.go` appends
server-owned evidence and conflict/provenance guidance (two constants) after the
schema instructions; neither is part of the ingest digestion prompt.
Instructions/`mapError`/write-then-index otherwise unchanged.

### 2.10 cmd/cogvault

Root persistent flag `--config` (default `config.DefaultConfigPath()`); the old
vault flag is deleted. `wire.go`: `resolveConfigPath(cmd)` + `bootstrap(configPath)` →
`config.Load` → adapter → `storage.NewFSStorage` → `index.NewSQLiteIndex`. `init.go`
is the two-step flow (SPEC §9.1). `ingest.go` preserves dry-run behavior and
selects the backend: Claude and Ollama resolve path-mode adapters; OpenAI checks
all Poppler/Tesseract prerequisites and loopback `/models` readiness before
constructing `llm.NewOpenAI`. It then passes the adapter to `ingest.New`, prints
`report.String()`, and returns nonzero only on run-level failure.
When `cfg.Git.CommitsOnIngest()` and the run digested at least one file,
`postIngestGitCommit` runs after `postIngestEmbed`, using the shared gitutil
lock and best-effort whole-tree snapshot semantics documented in §2.12. The
scheduled ingest and live serve paths therefore contend on one lock rather
than race.

`status.go` loads the config and calls `ingest.AttentionRows` directly. It does
not bootstrap storage, the index, or the ingest runner. Human output uses local
timestamps. JSON preserves the stored canonical UTC timestamp.

`terms.go` loads config and constructs `FSStorage` directly, without `bootstrap`.
It reads exactly one wiki path through the existing storage boundary. YAML
frontmatter is parsed with the existing frontmatter library and YAML v3 decoder.
The inspector checks record completeness and date syntax only (SPEC §9.15).
It neither opens SQLite nor calls an LLM, fetches evidence, or writes pages.
Existing MCP read/parse operations expose the same page metadata without a new tool.

`lint.go` reads each scanned page through storage and converts
`evidence.Validate` diagnostics into evidence issues. It sorts all issues by
Path, Kind, ClaimID, ID, and Message; text output omits diagnostic IDs, while
`--json` emits the complete issue shape. `--strict` changes only the exit code.

CLI `search` and MCP `wiki_search` enrich each index result by reading its page
through storage. `terms.Summarize` projects applicability, Where, Level,
conditions, evidence reference, and review state using the same `terms.Inspect`
as detailed inspection. Failed reads discard partial bytes and produce an
entirely unverified summary. The CLI renders text; MCP adds `usage_terms` to
the existing JSON result array. Query/ranking/limit behavior is unchanged.
This adds one storage read per result instead of adding index columns or a DB
migration; no latency benchmark is claimed. Full evidence stays in detailed reads.

`access_check.go` loads the config without calling `bootstrap`. It probes only
`wiki_dir`, the `db_path` parent, and configured `sources[]`. Write probes use a
unique sentinel and require successful write, close, exact readback, and
removal. Source probes list only top-level entries and apply the ingest type and
size filters. Accepted files use `O_NONBLOCK|O_NOFOLLOW|O_CLOEXEC`. A descriptor
stat must still identify the regular file observed before open. Each accepted
file receives one read of at most one byte. The private `accessCheckOps` value
provides narrow failure seams for command tests; production uses OS operations.
This command does not construct storage, index, LLM, notification, Git, ledger,
or ingest components.

`serve.go`: `serve` takes `--transport` (`stdio` default, `sse`, or `http`),
`--addr` (default `localhost:8080`, `sse`/`http` only; `requireAddrHost`
rejects an empty host part — `:8080` binds every interface and would build
the malformed SSE base URL `http://:8080`), `--endpoint-path`
(default `/mcp`, `http` only — normalized to a leading slash, no trailing
slash), and `--public-url` (required in `oauth` mode; also feeds SSE message
endpoints and Origin checks). `stdio` calls `server.ServeStdio` directly.
`sse`/`http` route through `buildServeHandler`, which runs the startup guards
(SPEC §9.3) before ever listening — `auth.mode: none` refuses a non-loopback
`--addr` (`isLoopbackAddr` matches `localhost` as a literal string, not
through DNS resolution) and refuses a non-empty `--public-url` (a public URL
has no function in `none` mode and signals tunnel-exposure intent); `oauth`
mode requires `--public-url` and refuses `--transport sse` (`sse`'s fixed
`/sse`/`/message` paths can never match the advertised `resource`, so no
conformant OAuth client can complete the RFC 9728 §3.3 metadata flow); `bearer`
mode requires `COGVAULT_BEARER_TOKEN` at least 32 bytes; an explicitly
configured `auth.oauth.audience` that disagrees with the advertised resource
(`<public-url><endpoint-path>`) is rejected. It then builds `httpauth.Config`
(wiring the JWKS cache and `OAuthValidator` in `oauth` mode), wraps the `http`
transport in `exactPathHandler` — mcp-go's `StreamableHTTPServer.ServeHTTP`
ignores the path entirely when used as a bare `http.Handler` via
`server.NewStreamableHTTPServer`, so this restores exact-path matching and
404s elsewhere — and mounts everything through `httpauth.Mount` (§2.11). The
`sse` transport keeps mcp-go's default `/sse` and `/message` paths —
`--endpoint-path` deliberately does not apply to it — and points its message
endpoint at `--public-url` when set, `http://<addr>` otherwise. `newHTTPServer`
sets `ReadHeaderTimeout=10s` and `IdleTimeout=2m` on the `*http.Server` for
both network transports — the httpauth stream deadline only starts once a
handler runs, after headers are parsed, so nothing else bounds a
slowloris-style client dribbling headers at this public endpoint;
`WriteTimeout` is deliberately left unset, since it would apply to the whole
connection and cut off long-lived SSE/Streamable HTTP event streams — the
per-request bound those need instead lives in the httpauth middleware's
socket-level read/write deadline (§2.11). `validatePublicURL` also rejects
userinfo (`user:pass@host`) in `--public-url`, alongside the query/fragment/
trailing-slash checks, since it would otherwise leak into the advertised
resource, the token `aud`, and the `WWW-Authenticate` challenge.

`sse`/`http` serve through `serveUntilSignal`: the TCP listener binds before
signal handling starts (bind failures surface immediately), and SIGINT/SIGTERM
trigger `srv.Shutdown` with a 10-second grace period so in-flight
SSE/Streamable HTTP streams drain instead of dying with the process.
`serveListener` is the listener-injected core tests drive; the signal path
wraps it via `signal.NotifyContext`.

### 2.11 httpauth (new)

```go
type Config struct {
    Mode             string   // "none" | "bearer" | "oauth"
    BearerToken      string
    PublicURL        string
    EndpointPath     string
    MaxBodyBytes     int64
    MaxStreamSeconds int
    Validator        TokenValidator  // non-nil only in "oauth" mode
    Issuer           string
    RequiredScopes   []string
}
func Middleware(cfg Config) func(http.Handler) http.Handler
func Mount(cfg Config, mcp http.Handler) http.Handler
func MetadataHandler(cfg Config) http.Handler
type TokenValidator interface {
    Validate(ctx context.Context, token string) (expiresAt time.Time, err error)
}
func NewOAuthValidator(issuer, audience string, requiredScopes []string, keys *JWKSCache) *OAuthValidator
func NewJWKSCache(issuer string, ttl time.Duration, client *http.Client) *JWKSCache
```

**Responsibility**: the entire HTTP access boundary for the `sse` and `http`
transports (see Resource server, CONCEPTS.md). `Middleware` runs, in order,
for every request: the `MaxBodyBytes` cap (`413` over it), the `Origin` check
(`originAllowed` — absent header passes, a loopback origin passes on any
port/scheme, otherwise scheme+host+port must match `PublicURL` exactly; `403`
on mismatch), then the mode-specific credential check (`none` skips it;
`bearer` does a length-then-`subtle.ConstantTimeCompare` match against
`BearerToken`; `oauth` requires a bearer-format `Authorization` header and
delegates to `Validator.Validate`, mapping `ErrInsufficientScope` to `403`
and everything else to `401`). On success it derives a stream deadline
(`MaxStreamSeconds` from now, tightened to the token's `exp` when the
validator reports one) — the Stream lifetime bound (CONCEPTS.md). A deadline
that has already elapsed (an `exp` inside the JWT parser's 60s leeway but
still in the past) is rejected as `401 invalid_token` rather than handed to
the handler dead. Otherwise `Middleware` wraps the request context with the
deadline **and** sets it as a socket-level read/write deadline via
`http.NewResponseController` — the context alone bounds only code that
re-checks `ctx.Done()`, not a goroutine already blocked in `r.Body.Read` or a
`Write` stalled on a full send buffer; a `ResponseWriter` that doesn't
support socket deadlines (`http.ErrNotSupported`) degrades to the
context-only bound instead of failing the request. `Middleware` and `Mount`
both panic on an unusable `Config` (bad `Mode`, empty `BearerToken` in
`bearer` mode, nil `Validator` in `oauth` mode) so a misconfiguration fails
at server construction, once, rather than per request.

`Mount` additionally serves the Protected Resource Metadata document
(CONCEPTS.md) in `oauth` mode, unauthenticated, at exactly two paths matched
by string equality — `/.well-known/oauth-protected-resource` and that path
suffixed with `cfg.EndpointPath` (Claude probes the suffixed form first) —
never a prefix match, which would let any path merely starting with the
well-known prefix bypass `Middleware`. Every other path, in every mode,
routes through `Middleware` first. The document carries a hardcoded
`resource_name: "cogvault"` (RFC 9728 §2, RECOMMENDED) alongside `resource`,
so a consent screen has a human-readable name instead of falling back to the
raw resource URL.

`oauth.go`'s `OAuthValidator` parses and verifies JWTs with
`github.com/golang-jwt/jwt/v5`, restricted to `RS256`/`ES256`, with `exp`
mandatory (`jwt.WithExpirationRequired`), `iss`/`aud` pinned at construction,
and 60s leeway. It additionally requires every scope in `requiredScopes` to
appear in the token's `scope` claim (space-delimited string or JSON array,
per differing identity-provider conventions), returning
`ErrInsufficientScope` when one is missing.

`jwks.go`'s `JWKSCache` resolves signing keys by `kid` via OIDC discovery
(`<issuer>/.well-known/openid-configuration` → `jwks_uri`), enforcing
`https` on both the issuer and the discovered `jwks_uri`, comparing the
discovery document's `issuer` field against the configured issuer and
rejecting a mismatch (OIDC Discovery 1.0 §4.3), refusing to follow redirects
(a compromised issuer 302'ing from `https` to `http` must not be followed
silently), and capping both response bodies at 1MiB. Concurrent misses for
the same `kid` collapse onto one in-flight fetch; an unknown `kid` on an
otherwise-fresh cache forces at most one refetch per
`minForcedRefetchInterval` (60s), so a stream of unknown-`kid` tokens cannot
drive unbounded outbound requests to the issuer. The in-flight fetch's
`c.fetching`/channel-close cleanup runs in a `defer` registered immediately
after the channel is created, so a future panic inside the fetch can't leave
`c.fetching` permanently non-nil and every later `KeyFor` call waiting
forever on a channel that never closes.

No rejection path in this package logs a credential, a bearer token, or a raw
JWT — `logRejection` records only a reason class and remote address.



### 2.12 gitutil (new, 0024)

```go
var CommitTimeout = 10 * time.Second
var TerminateGrace = 2 * time.Second

func Commit(ctx context.Context, repoDir string, pathspecs []string, message string) (Stage, error)
```

A leaf package (§1): imports nothing from cogvault, so `internal/mcp` and
`cmd/cogvault` share one commit mechanism without adding a reverse dependency
or a cycle. `cmd/cogvault` continues to depend on `internal/mcp`; both callers
also depend on `internal/gitutil`. They keep their own wording; `Commit`
reports the failing `Stage` (`StageLock`/`StageAdd`/`StageCommit`) so the log
line stays caller-specific, and never logs or fails the caller itself — the
best-effort contract is unchanged.

Three properties are load-bearing, each with a mutation-verified regression
test in `internal/gitutil/commit_test.go`:

- **One advisory `flock` per repository.** Git refuses concurrent index
  operations, so unsynchronized callers lose commits: measured, 8 concurrent
  commits produced 1 commit and 7 exit-128 failures, each of which the
  best-effort contract would have swallowed as a warning. `flock` excludes
  per *open file description*, so two goroutines in one process contend
  exactly as two processes do — verified by probe, not assumed; a first
  implementation carried a redundant in-process semaphore on the opposite
  belief. The lock file lives in an owner-only directory under
  `os.UserCacheDir()` keyed by a hash of the resolved repo path — never in a
  shared temp dir, where a deterministic name is squattable by another local
  user, and never inside `wiki_dir`, where the whole-tree ingest snapshot
  would commit it as wiki content. The path is walked from
  `os.UserCacheDir()` one component at a time with `Mkdirat`/`Openat`, each
  descriptor validated before the next is opened, and the lock file is opened
  with `Openat` against the final one: `O_NOFOLLOW` guards only the final
  component, so resolving the joined path would let a same-euid process swap
  an intermediate directory for a symlink and redirect the lock out of the
  validated tree. The anchor rejects group/world-*write* bits but tolerates
  read bits — `~/Library/Caches` is `0755` on macOS, and rejecting it would
  disable auto-commit on a normal install.
- **Bounded, non-blocking lock acquisition.** `flock`'s blocking mode ignores
  context, so a caller queued behind a wedged commit would hang forever —
  precisely the failure the timeout exists to prevent. The wait is a retry
  loop bounded by `CommitTimeout`.
- **`SIGTERM` with grace, never bare `SIGKILL` — for the subprocesses only.**
  `git add`/`git commit` hold `.git/index.lock` while running and release it
  from their own signal handler. Go's `CommandContext` default is `SIGKILL`,
  which git cannot trap: a timeout would strand the lock with no cleanup path
  in cogvault, breaking every later commit until an operator deleted it by
  hand. `cmd.Cancel` sends `SIGTERM` and `cmd.WaitDelay = TerminateGrace`
  bounds the wait before Go force-kills. This applies to the two git
  subprocesses and nothing else: the lock wait is an in-process retry loop
  with no process to signal, so it simply ends at its context deadline.

`add` and `commit` are bounded independently by `CommitTimeout` rather than
sharing one budget, so a slow (not wedged) add cannot starve commit. The three
10s deadline budgets bound one `Commit` to ~30s before subprocess grace;
including up to `TerminateGrace` for each of `add` and `commit`, the wall-clock
upper bound is ~34s (SPEC §8.8.1).

Each stage's deadline is derived through a `withTimeout` seam and dispatched
through a `runGit` seam, so `TestCommitGivesEachStageAnIndependentDeadline`
can substitute both, derive deadlines from a bookkeeping timestamp it
advances by 9s between stages, and read the budget `commit` actually
receives. Nothing intercepts time — the deadlines are still real, they simply
never fire, because the substituted runner returns immediately — so the
assertion is arithmetic on derived deadlines rather than elapsed measurement.
Those seams exist because the property is otherwise observable only as
elapsed wall-clock time, and the timing-based tests that measured it flaked
under load until they were replaced (0024, fourth correction pass).

### 2.13 evidence (new)

`internal/evidence` parses, validates, and summarizes the optional versioned
`research_evidence` frontmatter record, reusing `terms.Parse`. `Validate`
accepts a wiki-relative page path, content bytes, and a `FileChecker` interface
(satisfied by `storage.Storage`) and returns diagnostics. `Summarize` returns a
bounded projection without resolving refs or touching storage. The package
performs no writes, network access, or LLM calls.

### 2.14 archive (experimental prototype, ADR 0027 proposed)

`internal/archive` owns one root with content-addressed immutable objects and
its own SQLite registry (`objects` with an active/quarantined/purged state,
`captures`, `citations`, `attempts`, `handoffs`, `receipts`, `derivations`,
`acquisitions`, `extractions`, `page_links`, `jobs`, `job_attempts`;
`user_version=6` with an in-place v1 rebuild, `migrateLinks` for v2 to v4,
which (re)links every collected receipt in one transaction, so v3 links
recorded before the receipt-order rule get their lowest-numbered basis, adds
the partial unique index `attempts_link_once`, and creates the job tables,
and `migrateJobs` for v5, which only creates them; foreign keys on, one connection,
`_txlock=immediate` so concurrent writers wait on `busy_timeout` instead of
failing with `SQLITE_BUSY_SNAPSHOT`). The one connection means a query on
`a.db` while a transaction is open deadlocks, so every non-transaction query
runs before `BeginTx`, and a query inside a transaction goes through `tx`.
`derivedObjects(object, action)` returns only the derived objects an action
moves (not capture originals, not ones another active, or for purge
quarantined, source still needs). `openRegular` (no-follow, non-blocking,
regular files only) guards every object read, and `moveIfPresent` keeps the
hash-verified copy. It depends on
no other cogvault package. A store stages and hashes the input, then checks
the request key in a transaction before publishing the object by hard link,
so conflicts and rejected cites leave no object behind. Every path that
reuses an existing object (a hard-link collision or an identical repeated
request) re-verifies its size and SHA-256 through a no-follow open. A registry
commit failure after publish can leave an unreferenced object; it is harmless
because the address is its hash.

`Reassess` adds a verified capture of held bytes through `CaptureSource` and
links it with `RecordAttempt`; the link is checked first, so a rerun after an
interrupted run links once. `ImportFetched` stages the fetch file before the
body capture so refusals happen first, then stores the file as an object in
`derivations`; `apply` extends every deletion action to derived objects
(`derivedObjects`: derived files and extracted text). `addDerivation`
re-checks under the lock that the body capture is still active.

`Acquire` (acquire.go) builds a one-shot `http.Transport` with no proxy, no
jar, no compression, and a `DialContext` that resolves the host, refuses the
request if any answer fails `PublicAddr`, and dials the first checked
address; `CheckRedirect` re-runs `checkAcquireURL` and strips credentials.
`Acquirer.Resolve`/`Dial` are injection points for tests only; the address
check always runs. `Acquire` writes the download record in the capture's
transaction. `ExtractText` (extract.go) holds the exclusive lock from the
status check to the commit, so a deletion action or another extraction of
the same bytes runs wholly before or after it. `ExtractHTMLText` uses
`encoding/xml` in non-strict HTML mode after removing raw-text element
bodies.

The collection queue (jobs.go, collector.go) is a second consumer of
`Acquire`, not a second acquirer. `acquire` takes the capture key, supplier,
and title as a `SourceRequest`, so a job reuses the fetch, address checks,
object store, and registry unchanged. `ClaimJob`, `CompleteJob`, and
`SubmitJob` each run in one immediate transaction under the shared archive
lock and never hold it across a download: the network call happens between
claim and complete. A claim reclaims expired leases of its executor first
(records `lease_expired`, requeues behind `jobBackoff`, or fails at the
attempt ceiling), then leases the oldest due queued job. `CompleteJob`
checks that the job is `running` under the caller's owner name and attempt
number (every claim increments `attempts_made`, so the number is the lease
token and a reused owner name cannot let a stale run finish a newer try), so a worker
whose lease was reclaimed cannot write; it inserts the `job_attempts` row
and updates the job in the same transaction, and a retry outcome becomes
`failed` when `attempts_made` reaches `max_attempts`. `RetryJob` raises
`max_attempts` by the per-run budget instead of resetting the counter, so
attempt numbers stay unique per job. Timestamps use a fixed-width layout so
`lease_until` and `not_before` compare correctly as text. Provenance is
decided in `CompleteJob` by comparing the stored object ID with the
submitter's `seen_sha256`, and is kept on the attempt row, so a later retry
that stores different bytes does not relabel an earlier capture;
`Capture.Collections` reads it from `job_attempts`. `classifyAcquire` maps
sentinel errors (`ErrBlockedAddress`, `ErrInvalid`, `ErrTooLarge`,
`ErrAccessRestricted`, `RemoteStatusError`, `ErrStore`) to retry or terminal
outcomes; anything it does not recognize is retried, never stored. `ErrStore`
wraps an error from storing a file that was already downloaded: it fails the
job at once with a fixed `storage_failed (<code>)` detail from `storeFaultCode`
(`no_space`, `permission_denied`, `read_only`, `key_conflict`, `registry_busy`,
`storage_error`), because retrying would download the file again for the same
fault and the error text can name host paths or SQL while job status is
remote-readable. The completeness of an HTTP download stays `unknown`, so jobs
end `held`; `CompleteJob` accepts `acquired` only for a capture whose
completeness is `verified`.

A capture a job stores is bound to the job's lease. `SourceRequest.bind` (an
unexported `jobBinding`) makes `store` check the owner and attempt in its own
transaction before the object file is written, and finish the job
(`completeJobTx`, the body of `CompleteJob`) in the same transaction before
the commit. The finished job is published (`jobBinding.done`) only after the
commit returns, so a failed commit never reads as success. Limit: `store`
publishes the object file before it opens the writes of the transaction (the
archive's existing order), so an error between the publish and the commit can
leave an object file with no capture. The file is content addressed; storing
the same bytes later verifies and adopts it. No cleanup exists, and none was
added: deleting an object the registry does not know would touch data this
change does not own.

The browser executor is implemented: `RunNextBrowserJob` claims
`executor=browser` jobs and stores the driver's PDF through the same bound
capture path, and the driver and its dependency live in `internal/kcibrowser`
and the separate `cmd/cogvault-kci` binary (see below).

Remote clients reach the queue through `internal/mcp/archive_job_tools.go`:
`archive_job_submit`, `archive_job_status`, and `archive_job_retry` are
built by `ArchiveTools` next to the capture tools, so they share the
`ArchiveGate` (closed gate: refused before anything is queued), the
declared-parameter and string-type check, `archiveError` (request errors
keep their text, everything else becomes a fixed message), and removal by
`ArchiveToolNames` on a disable reload. They call `SubmitJob`, `GetJob`, and
`RetryJob` only: the claim, complete, and worker paths are not exposed.
`jobView` is a projection, not the `archive.Job`: it drops `lease_owner` and
each attempt's `owner` and `response`, and `classifyAcquire` writes reasons
that name the failure class without the Go network error text, so neither
the worker's host name nor resolver or socket addresses reach a client.
Submit does not fetch; the fetch happens in the worker, which is a separate
process the MCP server does not start.

The gate and the worker loop are `internal/archivegate`, shared by every
process that captures: `ProductionActivation` (the item 14 check, moved out of
`cmd/cogvault`), `WorkerAllowed`, and `RunLoop`. `RunLoop` takes its gate, its
archive opener, and a `RunOne` step as arguments. `cmd/cogvault` passes
`WorkerAllowed(configPath, root, ProductionActivation)` and a closure over
`RunNextJob`; `cmd/cogvault-kci` passes the same gate and a closure over
`RunNextBrowserJob`. `WorkerAllowed` re-loads the config on every cycle and
requires the matching `archive.root`, `archive.capture_enabled`, and the same
`ProductionActivation` that `serve` uses, so one config switch pauses the MCP
tools (on reload) and both workers (on their next poll). `RunLoop` calls the
gate before it opens the archive and before each claim, and opens the archive
only after the gate first passes, so a gated worker creates nothing under its
root. There is no flag, setting, or environment variable that replaces the
gate; tests drive the loop on temporary roots by passing their own gate to
`RunLoop`, which a command cannot do. A closed gate pauses a long-running
worker instead of exiting, because a restart policy would turn an exit into a
crash loop; `--once` returns the refusal.

Source policies (`internal/archive/sourcepolicy.go`) are the one narrow exception
to the acquirer's blanket query refusal. `fetch` calls `admitFirstURL` instead
of `checkAcquireURL`: a URL with no query takes the generic checks, and a URL
with a query is admitted only when `matchSource` matches it against the
`sourcePolicies` table; a non-match returns the unchanged generic refusal. The
match is on the raw query string with a fixed-shape regular expression (not
parsed parameters), so a different spelling of the same parameters does not match.
`CheckRedirect` allows a query only when `len(via) == 1 && !rec.SignedRedirect
&& pm.matchRedirect(req.URL)`: the signed redirect is the first redirect, once,
on the policy's host, for the file the first URL named (host, path, and the
token's `acl` are all derived from the identifiers the first URL captured);
every other hop takes `checkAcquireURL`, which refuses any query, so a token
cannot be repeated or passed on. The DNS check, the checked dial, the redirect
limit, and the size and time bounds are the same code for every hop. The token
is redacted at the boundary: hop and final URLs go through `policyMatch.redact`
before they are recorded, the capture's URL is the first URL, `Referer` is
deleted in `CheckRedirect` (Go sets it from the previous URL before it calls
the check, so without that the signed URL would reach a further hop), and the
client's `*url.Error`, which repeats the request URL, is unwrapped to its cause,
and that cause is wrapped in a `scrubbedError` whose text is one of a few fixed
messages (a `Location` Go cannot parse is repeated by the client's own error in
whatever form it was sent, token included, so no part of the original text is
kept; the wrapper still unwraps, so DNS and timeout classification survive).
`sourcePolicies` is a variable only so a test in this package can swap in a
plain-http copy for a local server; nothing else writes it. `SubmitJob` stores
the policy's normalized first URL, so a repeated submission is the same job.

The browser executor splits along the dependency line. `internal/archive`
(browser.go) has no browser code: it owns the URL policy `CheckBrowserURL`
(the one place a query is admitted), the outcome codes, the `BrowserDriver`
interface, and `RunNextBrowserJob`, which claims, calls the driver, maps its
result to a stored held capture or a fixed reason, and completes under the
attempt fence. `SubmitJob` applies `CheckBrowserURL` instead of the generic
URL check when the executor is `browser`. `internal/kcibrowser` is the only
package that imports chromedp, and only `cmd/cogvault-kci` imports it, so the
`cogvault` binary (the MCP server image) does not link the browser library.
The driver resolves each allowed host itself, refuses any non-public answer,
and starts Chrome with `--host-resolver-rules` that pin each host to the
checked address and map every other name to `NOTFOUND` (an IP literal gets an
`EXCLUDE` rule, since the wildcard would refuse it). It enables the Fetch
domain so every request pauses until a goroutine allows it (allowed host) or
fails it and records the host; handlers never issue commands inline because
the target's event loop would deadlock. Dialogs are always dismissed, never
accepted. It clicks the control found by its label with a real mouse event,
pairs each browser download event with a Network document request by frame
and URL, accepts it only when the request carries a user gesture and an
initiator stack containing `fncDown` (following the request ID across redirects),
and cancels every unproven download. The downloaded file is named by its GUID
(`allowAndName`); it cancels a download that passes the size bound, and classifies
the no-file cases from what the page shows. A fresh profile and download
directory are created per fetch and removed after.

The capture map (capturemap.go) is written by `Pickup` and read by
`internal/ingest` through `CapturesForSource`; `PageRecordsCapture` is the
frontmatter check `archive_status` uses. `internal/ingest` imports
`internal/archive` only for these. Ingest sets the page keys in `digestOne`
next to `ingested_at`; they are a digest-time snapshot. An unchanged success
row is never rewritten: a frontmatter-only update would need an atomic
compare-and-write that `storage.Write` (in-place `os.WriteFile` under a
per-process mutex) cannot give across `serve`, `ingest`, and direct editors.
The capture-to-page association lives in the registry instead
(pagelinks.go): `CollectReceipts` sorts receipt files with `receiptLess`
(capture, then the numeric `receiptSeq` from `<capture>.<n>.json`) and
inserts the receipt and its `linkReceipt` row in one transaction.
`linkReceipt` keeps the lowest-numbered linking receipt as the basis, so
collection and `backfillPageLinks` give the same result in any order.
`latestObservation` (used by the ingest view and `Current`) picks the
highest number; `observed_at` is never used for order, because the ingest
host's clock can go backwards. No archive code writes the wiki.
`internal/mcp` keeps `ingest.evidence_ref` and a link's `evidence_ref` only
while a file exists at the path.

Operations take `archive.lock` with a fresh descriptor each: writes that add
data share it; `Backup`, deletion actions, `Status`, and `ExtractText` hold
it exclusively, so a status view is one point in time and concurrent
extractions of the same bytes return one recorded extraction. A wait for the
lock polls a non-blocking flock and ends with the caller's context. Deletion
actions append a seq-numbered record to `deletions/log.jsonl` and then apply
it; `Open` re-applies the newest record per object by seq. `Backup` copies
the registry with `VACUUM INTO`, copies files, and checks every referenced
object before it writes `backup.json`. `Restore`/`RestoreTest` merge logs as
prefixes of one sequence.

Hand-off is file-only: the archive host writes `outbox/` manifests; the
ingest host's `Pickup` and `WriteReceipts` read the share without opening the
registry; `CollectReceipts` stores receipts verbatim. `internal/ingest`
exposes `OpenLedgerReader` (immutable read-only open under an existing
`ingest.lock`) for receipts.

`internal/mcp` adds `ArchiveTools` and `ArchiveGate`; every archive handler
enters the gate first. `cmd/cogvault` owns `archiveRuntime`: it opens the
archive when `archive.root` is set, injects the activation check
(`archivegate.ProductionActivation` in serve, a stub only in tests), and implements the
SIGHUP reload. `serveListener` runs reloads on one worker, cancels its
context on shutdown, and waits for it before returning, so `runServe` closes
the archive only after the last reload ends.

### 2.14a trial (no-backup selected-source archive, ADR 0028)

`internal/trial` and `cmd/cogvault-trial` are a second, narrower runner of the HTTP
collector, built so that it cannot be mistaken for production capture. It is a
separate binary (Dockerfile target `trial`) that links `internal/archive` and
`internal/version`, plus the narrow `internal/trialmcp` and reusable
`internal/httpauth` transport boundary: not `ingest`, production `mcp`,
`storage`, `index`, `adapter`, `config`, or `archivegate`, which is where the
item 14 activation check lives. A package test lists the dependencies and fails if
any of them appears. Its worker loop is its own (`Service.Loop`), not
`archivegate.RunLoop`, so the production gate code is not in the binary at all.

`config.go` builds a `Config` from `COGVAULT_TRIAL_*` environment variables, so the
worker and a `docker exec` command in one container read one policy. Validation is
strict: an unknown `COGVAULT_TRIAL_*` name, a wrong acceptance sentence, a host that
is not a lowercase DNS name, or a value over a hard cap is refused, and the error
names the setting and the class of problem, never the value. `root.go` is the root
guard: it resolves real paths, refuses a symbolic-link root, any overlap (equal,
inside, or containing) with the built-in or configured protected paths, any parent
directory that holds production artifacts (`registry.db`, `archive.lock`, `objects`,
`.cogvault.db`, `config.yaml`, `_wiki`, `.obsidian`), and a root that has content but
no trial marker; an empty or new root gets the marker (`O_EXCL`). `check` runs it
without creating anything.

`service.go` enforces the policy where it cannot be bypassed. `archive.Acquirer`
has narrowing hooks for host and URL policy, media, redirect count and trial 429
handling. Production leaves them unset, retaining its behavior. `RunOnce` checks
the attempt budget (`Archive.JobActivity`, counted from
the registry, so it survives a restart), claims one http job, checks the claimed job
against the policy (`refuse`) and any report association (`validateReportJob`),
and only then calls `Archive.RunClaimedJob`, the second
half of `RunNextJob`, with the policy-bound Acquirer. A job that fails the policy is
completed as failed with a fixed reason and nothing is sent. There is no delete path:
`Loop` and the commands only create the marker and the `PAUSE` file and write through
the archive's own capture and job code. The loop logs a pause, a wait, and a worker
error once per change, keeps polling, and never exits for them.

`internal/trialmcp` is a separate adapter, not an extension of `internal/mcp`.
It registers exactly `trial_submit`, `trial_status`, `trial_import_manifest` and
`trial_report_status`, with strict bounded schemas and server-side validation.
Submission delegates to `Service.Submit` or `SubmitSource` for paired report/source IDs;
status projects an explicit safe DTO rather than serializing archive jobs or
captures. Raw errors, attempt details, owner/hostname/PID, paths, headers and
archive internals never cross this boundary. Legacy job status omits stored URLs.
Report status permits only revalidated manifest URLs. Job DTOs contain only
`job_id`, `state`, `attempts_made`, `max_attempts`;
capture DTOs contain `sha256`, `size`, and allowlisted `completeness`. Aggregate
status retains `paused`, `waiting_or_running`, `requests_last_hour`,
`requests_last_day`, and `submissions_last_day`, and adds explicit attempt counters,
limits and `max_http_requests_per_attempt`. The legacy request keys are aliases
for attempts; stored history and enforcement are unchanged. With a redirect cap
of N, each charged attempt sends at most N+1 requests (0..5 redirects, default 5).
No per-hop spacing or accurate historical HTTP request counter is claimed.
It imports neither production
configuration nor wiki/ingest packages; the dependency fence covers the binary.

`trial/report.go` stores canonical, bounded selected-source manifests using
`Archive.ImportReport`. The object is labeled as a manifest, not a complete
research report. `archive/reportread.go` supplies narrowly bounded, hash-verified
report reads and metadata-only association queries. It exposes no remote file
read operation and requires no registry schema migration. A fixed supplier and
stable key bind each manifest and operator-imported capture. Limits are ten
manifests, five sources per manifest and five imported captures per source;
check-and-store operations share the trial claim lock across processes. Imports
do not consume network budgets because they never request a source URL.

The local CLI opens only explicitly selected bounded regular files, refusing
final symlinks and replacements between lstat/open. `Service.ImportOriginal`
accepts a reader rather than a path, verifies complete bytes/size/hash/media,
then uses `CaptureSource`. Independent files for one source retain independent
completeness. Imported copies cannot be upgraded to verified and never imply
research-time identity. Source references outside the trial remain external
claims until matching bytes are actually imported. No production directory is
mounted, scanned or read by the trial service.

`report_policy.go` parses operator exact-URL policy separately from untrusted
manifest metadata. Empty lists preserve host-only behavior for legacy submits
but refuse report-linked fetches. Nonempty initial/destination lists narrow all
trial HTTP requests. A destination match never replaces the archive's independent
signed-redirect query validation. With the separately opt-in report policy, the
worker selects a per-source HTTPS acquirer only after rechecking the persisted
manifest association; it binds host and URL gates to that source's hostname.
Legacy and already exact-approved sources keep the original policy. The archive
still checks all resolved addresses, dials only a checked IP, and uses no proxy.
Media defaults to PDF-only; optional HTML
supports matching MIME, sniffed HTML and UTF-8/ASCII identity bytes, not rendering.
Recognizable access pages and trial 429 stop without automated retry. There is
no automatic robots/terms checker, link discovery, login or browser executor.

The opt-in `cogvault-trial serve` command uses mcp-go stdio by default, or its
Streamable HTTP server behind `httpauth`. HTTP has no unauthenticated mode,
including on loopback. A validated exact endpoint path defaults to `/mcp`, with a
pathless public HTTPS URL, bounded bodies and Origin checks. OAuth discovery composes `httpauth.Middleware` with explicit
`httpauth.MetadataHandler` routing and a challenge wrapper targeting the
endpoint-suffixed protected-resource metadata path; OAuth requires the distinct
trial resource audience and scopes. Transport
configuration does not alter trial policy or relax unknown policy-variable
rejection. Serving never starts a worker or adds worker-control tools. Existing
`run` and container defaults remain unchanged. This is software support only;
new network routes, authentication grants and deployment require separate
approval, and do not open the production gate.

---

## 3. Data flow

### 3.1 Ingest (Phase 1)

```
sources[].path ──scan──▶ stability gate ──▶ content hash ──new/model gate?──▶ llm.Adapter.Digest(file, schema)
                                                                            │ (claude --print subprocess)
                                                                            ▼
                                                       parse final result + authoritative streams
                                                          │ classify refusal before message choice
                                                          │ apply diagnostic safety + 2,000-rune bound
                                                          ├──failure──▶ attempt ledger: failed/refused + report
                                                          ▼
                                                   validated markdown source page
                                                          │
                                  storage.Write ──▶ index.Add ──▶ ledger: success
                                  (storage/index failure ──▶ attempt ledger: failed + report)
                                  (ledger persistence failure ──▶ report/log only; run continues)
```

### 3.2 init (two-step)

```
run 1: stat config → absent/invalid-fresh → Save template + guidance, exit 0
run 2: Load (valid) → MkdirAll(wiki_dir) → WriteSchema → MkdirAll(dir(db_path))
       → NewSQLiteIndex → Rebuild (new DB) | CheckConsistency(force) (existing DB)
```

### 3.3 serve

```
resolveConfigPath → Load → bootstrap(store/index/adapter) → CheckConsistency(force)
  → mcp.NewServer(wiki root) → transport switch:
       stdio      → ServeStdio (blocking)
       sse | http → buildServeHandler (startup guards, httpauth.Config, exact-path
                     wrapper for http) → httpauth.Mount → http.Server.ListenAndServe (blocking)
  → cleanup
```

---

## 4. Design decisions

- **Single mode over dual mode** (0021 D1): one root, no vault/wiki split.
- **Batch + launchd over daemon** (0021 D2): no long-lived process.
- **Eventual consistency** retained: write-then-index + bounded-staleness
  CheckConsistency (now stat-gated for iCloud).
- **Ledger owns its DB connection**: keeps `index` free of ingest state; DSN
  busy_timeout + WAL make concurrent openers safe (multi-process contract).
- **Validate-then-write**: an unparsable generated page is a permanent failure and
  nothing lands in the synced wiki folder.
- **trigram tokenizer** retained (Korean already validated; LIKE fallback ≤ 2
  chars).

---

## 5. File responsibilities

| File | Responsibility |
|------|------|
| `errors/errors.go` | sentinel errors |
| `config/config.go` | YAML, `~` expansion, absolute/overlap validation, explicit-path Load/Save |
| `storage/storage.go` | interface + ListEntry + `Stat` |
| `storage/fs.go` | filesystem (single wiki root), security, mutex |
| `adapter/obsidian/*` | Scan, frontmatter/wikilink/tag/dataview parse |
| `wikilink/wikilink.go` | wikilink finding (code spans skipped), NFC-normalized page resolution, unresolved-link stripping |
| `adapter/markdown/parser.go` | standard-markdown fallback |
| `index/index.go` | interface + Result + FileMeta + NormalizeCategory |
| `index/sqlite.go` | FTS5, file_meta (+size/mtime/category), user_version=3, stat-gated CheckConsistency, busy_timeout |
| `llm/llm.go` | Adapter interface, DigestRequest/Result, ErrTransient, ErrRefused |
| `llm/claudecode.go` | `claude --print` backend; final-event parsing; refusal classification; safe diagnostic selection, canonicalization, and bound |
| `ingest/ingest.go` | Runner: scan, hash/model gate, digest, classify, validate, write, index, ledger, lock, ctx |
| `ingest/attention.go` | Exported attention rows and missing-database guard |
| `ingest/ledger.go` | `ingest_ledger` DDL + transitions; latest attention query; own DB connection |
| `ingest/notify_*.go` | Platform notification delivery; five-second Darwin process bound |
| `ingest/report.go` | Report struct + String(); per-file diagnostic and new-attention items |
| `mcp/server.go` | MCP server, instructions, tool registration + annotations |
| `mcp/tools.go` | seven tools, mapError, listWithMeta (no scope), gitAutoCommit |
| `httpauth/auth.go` | Config, Middleware, Mount, credential checks, resource bounds |
| `httpauth/metadata.go` | Protected Resource Metadata handler |
| `httpauth/oauth.go` | OAuthValidator (JWT validation via golang-jwt/jwt/v5) |
| `httpauth/jwks.go` | JWKSCache (OIDC discovery + JWKS fetch, key decode) |
| `internal/evidence/evidence.go` | research-evidence parsing, validation diagnostics, warnings, and bounded summaries; reuses `terms.Parse`, storage accessed only through `FileChecker.IsFile` |
| `internal/archive/archive.go` | prototype research archive: object staging/publish, registry DDL and v1–v4 migrations, archive lock, request digest/key idempotency, capture/report/summary/status queries |
| `internal/archive/{recovery,handoff,deletion,backup}.go` | append-only recovery attempts; manifest/pickup/receipt hand-off; impact, quarantine, purge, seq-ordered deletion log; backup, verification, restore, restore test |
| `internal/archive/{fetched,acquire,extract,capturemap,pagelinks}.go` | fetch-file import and derivations; SSRF-checked public URL acquisition and re-acquisition; `html-text/1` extraction; pickup capture map and page-record check; receipt-derived capture-to-page links |
| `internal/ingest/ledger_reader.go` | immutable read-only ledger reader under an existing `ingest.lock`, for archive receipts |
| `internal/mcp/archive_tools.go` | gated archive MCP tools and `ArchiveGate` |
| `cmd/cogvault/archive*.go` | archive CLI, operator commands, serve-side `archiveRuntime`, activation check, and SIGHUP reload |
| `cmd/cogvault/*` | cobra CLI: `--config`, init/search/serve/ingest/status/access-check; `ingest` brackets each run with timestamped stderr lines via one deferred emitter (`recover` → `result=panic`); clock seam `ingestNow`. `--run-log-dir` adds a per-run file (`ingest_run_log.go`) fed by `ingest.RunOptions.OnEvent`, which `internal/ingest` calls synchronously at each state-change result; seam `ingestPID` |
| `Makefile` | build/install with `CODESIGN_IDENTITY` (default `-`, ad-hoc) and `CODESIGN_IDENTIFIER` (default `dev.tmint.cogvault`) applied to the build artifact and install destination; test, clean |
| `scripts/install-signed.sh` | select one Developer ID identity, install, verify the installed identifier, and restart the loaded ingest job |
| `schema/schema.go` + `default_schema.md` | `go:embed` default schema |

---

## 6. Concurrency

```
Storage.Read/Stat  — no lock
Storage.Write/Move — Storage.mu
Index.Search/GetMeta — Index.mu.RLock (WAL read)
Index.Add/Remove   — Index.mu.Lock
CheckConsistency   — ccMu.Lock (serialize) + mu (read then apply)
Ingest run         — flock on ingest.lock (single instance, cross-process)
DB (all openers)   — busy_timeout=5000 per connection (contention → wait)
```

Storage.mu ↔ Index.mu never held together; no deadlock. Cross-process safety
(scheduled ingest vs live serve) rests on the ingest flock + WAL + busy_timeout.
Archive moves share the same storage mutex as writes, so sweep mutations stay
serialized with other wiki writes.

---

## 7. Test design

| Target | Method |
|------|------|
| config | YAML → Load → validate (absolute/overlap/expansion) |
| storage/fs | `t.TempDir()` fixtures; Stat; Move; whole-root write; security |
| adapter | fixtures/obsidian, edge |
| index/sqlite | temp DB; user_version recreation; stat-gate Read-count |
| llm | fake `claude` in `testdata/bin` (argv/stdin/mode) |
| ingest | mock `llm.Adapter` + real temp dirs; ledger transitions; lock; ctx |
| mcp | mcp-go test client; schema has no scope; tool annotation coverage |
| httpauth | `httptest` stub JWKS server + locally generated RSA/EC keys; auth-mode, challenge-shape, and body/Origin/stream-bound unit tests |
| cmd | in-process cobra; `--config` temp files; access-check filesystem boundaries; ingest via fake `claude` on PATH; `--transport http/sse` startup guards |
| integration (U9) | backlog/incremental/contention e2e |
| race | `go test -race ./...` |

---

## 8. Implementation order (v2 Phase 1)

```
U1: O1 spike — headless PDF digestion verification (research note)
U2: config v2 (single mode, explicit path, sources, ~ expansion)
U3: storage — root is the wiki, Stat and Move added
U4: index — user_version=2, size+mtime stat-gate, scope removal, busy_timeout
U5: llm — adapter interface + claudecode backend + error classes
U6: ingest — pipeline, ledger, lock, report
U7: cmd — --config model, ingest command, scope-flag removal
U8: launchd template + canonical docs (this document set)
U9: end-to-end integration tests
```
