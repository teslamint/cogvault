package ingest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/teslamint/cogvault/internal/adapter/obsidian"
	"github.com/teslamint/cogvault/internal/archive"
	"github.com/teslamint/cogvault/internal/config"
	cverr "github.com/teslamint/cogvault/internal/errors"
	"github.com/teslamint/cogvault/internal/extract"
	"github.com/teslamint/cogvault/internal/index"
	"github.com/teslamint/cogvault/internal/llm"
	"github.com/teslamint/cogvault/internal/schema"
	"github.com/teslamint/cogvault/internal/storage"
	"github.com/teslamint/cogvault/internal/terms"
	"github.com/teslamint/cogvault/internal/wikilink"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

const (
	maxAttempts  = 3
	settleWindow = 2 * time.Minute
	// pdfinfo reads metadata only; it needs far less than the digest budget.
	pdfMetadataTimeout = 30 * time.Second
	// Kept in code so an older, user-managed wiki schema cannot silently omit
	// the source-fidelity guidance. It applies to both text and path adapters.
	ingestGuidance = "\n\nSource-page guidance: Preserve at least one distinctive concrete example when present and material qualifications, including explicit scope or opinion/affiliation disclaimers. Distinguish the author's observations, proposals, and predictions from independently established facts. Do not invent citations, authors, canonical URLs, or wiki links. Summarize; do not copy the source wholesale."
)

// ErrAlreadyRunning is returned by Run when another ingest holds the flock.
var ErrAlreadyRunning = errors.New("ingest already running")
var defaultNotify func(title, body string) error

// failureClass adjudicates whether a digest failure consumes a retry attempt.
// Only permanent (digest-output) problems increment attempts; transient LLM
// errors and infrastructure errors (write/index/ledger) are recorded as failed
// without consuming an attempt, so the file retries on the next run.
type failureClass int

const (
	classPermanent failureClass = iota // unparsable frontmatter / missing title
	classTransient                     // llm.ErrTransient
	classInfra                         // store.Write / idx.Add / ledger writes
	classRefused                       // llm.ErrRefused
)

type RunOptions struct {
	DryRun bool
	Limit  int
	Origin string
	// OnEvent, when set, receives each per-file result that records a state
	// change or a new error (digested, failed, a new refusal, archived,
	// source-error), synchronously as it happens. Skipped, deferred,
	// exhausted, unchanged, already-refused, and would-* results are not sent.
	OnEvent func(FileResult)
}
type Runner struct {
	cfg       *config.Config
	store     storage.Storage
	idx       index.Index
	llm       llm.Adapter
	extractor TextExtractor
	// pdfCommands runs pdfinfo for PDF metadata; the zero value uses exec.
	pdfCommands extract.Commands
	// pdfMetadataTimeout bounds the metadata read apart from the digest budget.
	pdfMetadataTimeout time.Duration
	ledger             *ledger
	dbPath             string

	// injectable for tests; defaults set in New.
	settleWindow time.Duration
	maxFileSize  int64
	now          func() time.Time
	readDir      func(string) ([]os.DirEntry, error)
	notifyFunc   func(title, body string) error
	withTimeout  func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// listPages returns every wiki page path; ingest resolves model-written
	// [[links]] against it.
	listPages func() ([]string, error)
}
type TextExtractor interface {
	Extract(context.Context, string) (string, error)
}

func New(cfg *config.Config, store storage.Storage, idx index.Index, llmAdapter llm.Adapter, dbPath string) (*Runner, error) {
	if cfg == nil {
		return nil, fmt.Errorf("ingest.New: nil config")
	}
	l, err := openLedger(dbPath)
	if err != nil {
		return nil, err
	}
	r := &Runner{
		cfg: cfg, store: store, idx: idx, llm: llmAdapter,
		extractor: extract.NewExtractor(cfg.LLM.MaxInputChars, extract.Commands{}),
		ledger:    l, dbPath: dbPath, settleWindow: settleWindow,
		maxFileSize: int64(cfg.MaxFileSizeMB) << 20, now: time.Now,
		readDir: os.ReadDir, notifyFunc: defaultNotify, withTimeout: context.WithTimeout,
		pdfMetadataTimeout: pdfMetadataTimeout,
	}
	r.listPages = r.scanWikiPages
	return r, nil
}

// scanWikiPages lists wiki pages. Both adapters scan the same way, so the
// obsidian scanner serves either configured adapter.
func (r *Runner) scanWikiPages() ([]string, error) {
	var pages []string
	err := obsidian.New().Scan(r.cfg.WikiDir, r.cfg.AllExcluded(), func(path string) error {
		pages = append(pages, path)
		return nil
	})
	return pages, err
}

// DigestProfile returns the retry identity for a digest configuration.
// ExtractionContractVersion is included because text-mode provider input is
// produced by the local extractor rather than sent as a raw PDF.
func DigestProfile(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return fmt.Sprintf("%s|%s|%s|%d|%s", cfg.LLM.Backend, cfg.LLM.Model, strings.TrimRight(cfg.LLM.BaseURL, "/"), cfg.LLM.MaxInputChars, extract.ExtractionContractVersion)
}
func (r *Runner) digestProfile() string {
	return DigestProfile(r.cfg)
}
func (r *Runner) Close() error {
	return r.ledger.close()
}
func (r *Runner) Notify(report *Report) {
	if report == nil || len(report.NewAttention) == 0 {
		return
	}

	first := report.NewAttention[0]
	detail := first.Error
	if _, after, ok := strings.Cut(detail, ":"); ok {
		detail = after
	}
	detail = strings.TrimSpace(detail)
	runes := []rune(detail)
	if len(runes) > 60 {
		detail = string(runes[:60])
	}

	body := fmt.Sprintf("%d건 주의 필요 — %s (%s)", len(report.NewAttention), filepath.Base(first.Path), detail)
	if len(report.NewAttention) > 1 {
		body += fmt.Sprintf(" 외 %d건", len(report.NewAttention)-1)
	}
	if err := r.notifyFunc("cogvault ingest", body); err != nil {
		slog.Warn("ingest notification failed", "error", err)
	}
}
func (r *Runner) Run(ctx context.Context, opts RunOptions) (*Report, error) {
	unlock, err := acquireLock(r.dbPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	report := &Report{onEvent: opts.OnEvent}
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("ingest.Run: %w", err)
	}
	if err := r.sweepOrphans(ctx, report, opts.DryRun); err != nil {
		return report, fmt.Errorf("ingest.Run: %w", err)
	}
	schemaText, err := r.readSchema()
	if err != nil {
		return report, err
	}
	digested := 0
	entries := r.scan(report)
	currentProfile := r.digestProfile()
	for i, entry := range entries {
		if err := ctx.Err(); err != nil {
			return report, fmt.Errorf("ingest.Run: %w", err)
		}
		if opts.Limit > 0 && digested >= opts.Limit {
			report.NotExamined = len(entries) - i
			break
		}
		hash := entry.hash
		prev, found, err := r.ledger.lookup(entry.absPath, hash)
		if err != nil {
			return report, fmt.Errorf("ingest.Run: %w", err)
		}
		if found {
			switch prev.status {
			case "success":
				if err := r.handleSuccessRow(entry.absPath, prev, report); err != nil {
					if errors.Is(err, cverr.ErrNotFound) {
						break
					}
					continue
				}
				report.Unchanged++
				continue
			case "refused":
				if prev.digestProfile == currentProfile {
					report.Skipped++
					report.PerFile = append(report.PerFile, FileResult{Path: entry.absPath, Action: actionRefused, Error: prev.lastError})
					continue
				}
			case "failed":
				if prev.attempts >= maxAttempts && prev.digestProfile == currentProfile {
					report.Skipped++
					report.PerFile = append(report.PerFile, FileResult{Path: entry.absPath, Action: actionExhausted, Error: prev.lastError})
					continue
				}
			}
		}
		digested++
		if opts.DryRun {
			report.Digested++
			report.PerFile = append(report.PerFile, FileResult{Path: entry.absPath, Action: actionWouldDigest})
			continue
		}
		r.digestOne(ctx, entry, hash, schemaText, opts.Origin, prev, report)
	}
	if err := report.SumCheck(); err != nil {
		report.SumMismatch = err.Error()
	}
	return report, nil
}
func (r *Runner) handleSuccessRow(sourcePath string, prev *ledgerRow, report *Report) error {
	_, _, err := r.store.Stat(prev.wikiPage)
	if err == nil {
		return nil
	}
	if errors.Is(err, cverr.ErrNotFound) {
		return err
	}
	report.Failed++
	report.addEvent(FileResult{
		Path:   sourcePath,
		Action: actionFailed,
		Error:  "stat wiki page: " + err.Error(),
	})
	return err
}

type scanEntry struct {
	absPath   string
	sourceDir string
	hash      string
	size      int64
	mtime     time.Time
}

func (r *Runner) scan(report *Report) []scanEntry {
	var entries []scanEntry
	now := r.now()
	for _, src := range r.cfg.Sources {
		dir := filepath.Clean(src.Path)
		types := src.Types
		dirEntries, err := os.ReadDir(dir)
		if err != nil {
			report.SourceErrors++
			report.addEvent(FileResult{Path: dir, Action: actionSourceError, Error: sourceErrorText(err)})
			continue
		}
		for _, de := range dirEntries {
			name := de.Name()
			abs := filepath.Join(dir, name)
			info, err := os.Lstat(abs)
			if err != nil {
				report.Scanned++
				report.Skipped++
				report.PerFile = append(report.PerFile, FileResult{Path: abs, Action: actionSkipped, Error: "stat: " + err.Error()})
				continue
			}
			if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			report.Scanned++
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
			if !containsType(types, ext) {
				report.Skipped++
				report.PerFile = append(report.PerFile, FileResult{Path: abs, Action: actionSkipped, Error: "type not allowed"})
				continue
			}
			if info.Size() > r.maxFileSize {
				report.Skipped++
				report.PerFile = append(report.PerFile, FileResult{Path: abs, Action: actionSkipped, Error: "exceeds max file size"})
				continue
			}
			if now.Sub(info.ModTime()) < r.settleWindow {
				report.Deferred++
				report.PerFile = append(report.PerFile, FileResult{Path: abs, Action: actionDeferred, Error: "within settle window"})
				continue
			}
			// TOCTOU: file content may change between hashFile and the later LLM
			// read. Accepted for single-user local use — not worth locking.
			hash, err := hashFile(abs)
			if err != nil {
				report.Skipped++
				report.PerFile = append(report.PerFile, FileResult{Path: abs, Action: actionSkipped, Error: "read: " + sourceErrorText(err)})
				continue
			}
			entries = append(entries, scanEntry{absPath: abs, sourceDir: dir, hash: hash, size: info.Size(), mtime: info.ModTime()})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].absPath < entries[j].absPath })
	return entries
}

// readPDFMetadata reads PDF metadata under its own short deadline, so a hung
// pdfinfo cannot spend the digest budget. It returns the fields and status:
// "extracted", "partial" (declared fields only, links unavailable), or
// "unavailable". Metadata is auxiliary: no outcome fails the digest.
func (r *Runner) readPDFMetadata(ctx context.Context, path, hash string) (extract.PDFMetadata, string) {
	ctx, cancel := context.WithTimeout(ctx, r.pdfMetadataTimeout)
	defer cancel()
	meta, err := extract.ReadPDFMetadata(ctx, path, r.pdfCommands)
	switch {
	case err == nil:
		return meta, "extracted"
	case errors.Is(err, extract.ErrPDFLinksUnavailable):
		slog.Warn("ingest: PDF links unavailable", "source_hash_prefix", hash[:12])
		return meta, "partial"
	}
	slog.Warn("ingest: PDF metadata unavailable", "source_hash_prefix", hash[:12])
	return extract.PDFMetadata{}, "unavailable"
}

func (r *Runner) digestOne(parent context.Context, entry scanEntry, hash, schemaText, origin string, prev *ledgerRow, report *Report) {
	inputMode := r.llm.InputMode()
	started := time.Now()
	stageStart := started
	var extractElapsed, inferElapsed, postElapsed time.Duration
	stage := "extraction"
	defer func() {
		switch stage {
		case "extraction":
			extractElapsed = time.Since(stageStart)
		case "inference":
			inferElapsed = time.Since(stageStart)
		case "postprocess":
			postElapsed = time.Since(stageStart)
		}
		// Log durations only; paths, source text, and annotation URLs are omitted.
		slog.Info("ingest: stage durations", "source_hash_prefix", hash[:12], "input_mode", inputMode.String(), "stage_reached", stage,
			"extraction_ms", extractElapsed.Milliseconds(), "inference_ms", inferElapsed.Milliseconds(),
			"postprocess_ms", postElapsed.Milliseconds())
	}()
	// Metadata is read before the digest budget starts, under its own
	// deadline, so a slow pdfinfo never shortens the model call's budget.
	var pdfMetadata extract.PDFMetadata
	pdfMetadataStatus := ""
	if strings.EqualFold(filepath.Ext(entry.absPath), ".pdf") {
		pdfMetadata, pdfMetadataStatus = r.readPDFMetadata(parent, entry.absPath, hash)
	}
	budget := 5 * time.Minute
	if r.cfg.LLM.TimeoutSeconds > 0 {
		budget = time.Duration(r.cfg.LLM.TimeoutSeconds) * time.Second
	}
	ctx, cancel := r.withTimeout(parent, budget)
	defer cancel()
	sourceText := ""
	source := map[string]any{}
	if inputMode == llm.TextInput {
		var err error
		sourceText, err = r.extractor.Extract(ctx, entry.absPath)
		if err != nil {
			// A file that changed after the scan (for example into invalid
			// UTF-8) must not consume an attempt under the old hash.
			if r.stopIfChanged(entry, hash, report) {
				return
			}
			class := classPermanent
			if errors.Is(err, extract.ErrTransient) {
				class = classTransient
			}
			r.recordFailure(entry, hash, origin, prev, report, "extract: "+err.Error(), class)
			return
		}
		// Markdown and text are passed verbatim, so their text is the bytes
		// the model reads: an exact check against the scan's hash.
		if ext := strings.ToLower(filepath.Ext(entry.absPath)); ext != ".pdf" {
			if fmt.Sprintf("%x", sha256.Sum256([]byte(sourceText))) != hash {
				deferChanged(report, entry)
				return
			}
		}
		source, _, err = terms.Parse([]byte(sourceText))
		if err != nil {
			r.recordFailure(entry, hash, origin, prev, report, "source: "+err.Error(), classPermanent)
			return
		}
	} else if ext := filepath.Ext(entry.absPath); strings.EqualFold(ext, ".md") || strings.EqualFold(ext, ".markdown") {
		content, err := os.ReadFile(entry.absPath)
		if err != nil {
			r.recordFailure(entry, hash, origin, prev, report, "source: "+sourceErrorText(err), classPermanent)
			return
		}
		if fmt.Sprintf("%x", sha256.Sum256(content)) != hash {
			deferChanged(report, entry)
			return
		}
		source, _, err = terms.Parse(content)
		if err != nil {
			r.recordFailure(entry, hash, origin, prev, report, "source: "+err.Error(), classPermanent)
			return
		}
	}
	extractElapsed = time.Since(started)
	stage = "inference"
	stageStart = time.Now()
	slug := slugFor(entry.absPath, hash)
	res, err := r.llm.Digest(ctx, llm.DigestRequest{SourcePath: entry.absPath, SourceText: sourceText, SchemaText: schemaText + ingestGuidance, PageSlug: slug, SourceExt: filepath.Ext(entry.absPath)})
	if err != nil {
		if r.stopIfChanged(entry, hash, report) {
			return
		}
		class := classPermanent
		if errors.Is(err, llm.ErrTransient) {
			class = classTransient
		} else if errors.Is(err, llm.ErrRefused) {
			class = classRefused
		}
		if class == classPermanent && res != nil {
			r.saveRejectedReply(entry.absPath, slug, hash, res.Raw)
		}
		r.recordFailure(entry, hash, origin, prev, report, "digest: "+err.Error(), class)
		return
	}
	inferElapsed = time.Since(stageStart)
	stage = "postprocess"
	stageStart = time.Now()
	// Path inputs (a PDF read by the extractor, any file the model reads
	// itself) are re-hashed after the model call. This catches a file that
	// changed after the scan and is still different now; a change that was
	// reverted before this check is not detected. Verbatim text is also
	// checked exactly above.
	if r.stopIfChanged(entry, hash, report) {
		return
	}
	fm, title, body, err := checkPage(res.PageContent)
	if err != nil {
		r.saveRejectedReply(entry.absPath, slug, hash, res.Raw)
		r.recordFailure(entry, hash, origin, prev, report, "validate: "+err.Error(), classPermanent)
		return
	}
	page, err := r.pagePath(slug, entry.absPath)
	if err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "ledger: "+err.Error(), classInfra)
		return
	}
	previousPage, err := r.ledger.previousWikiPage(entry.absPath)
	if err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "ledger: "+err.Error(), classInfra)
		return
	}
	if previousPage == "" {
		previousPage = page
	}
	previous := map[string]any{}
	existing, err := r.store.Read(previousPage)
	if err == nil {
		previous, _, err = terms.Parse(existing)
		if err != nil {
			r.recordFailure(entry, hash, origin, prev, report, "read previous page: "+err.Error(), classInfra)
			return
		}
	} else if !errors.Is(err, cverr.ErrNotFound) {
		r.recordFailure(entry, hash, origin, prev, report, "read previous page: "+err.Error(), classInfra)
		return
	}
	fm = terms.Automatic(source, previous, fm)
	if strings.EqualFold(filepath.Ext(entry.absPath), ".pdf") {
		// PDF text and annotation links do not establish a canonical URL or
		// author. Keep prior page edits, but not model metadata from this run.
		for _, key := range []string{"url", "source_url", "canonical_url", "author"} {
			if value, ok := previous[key]; ok {
				fm[key] = value
			} else {
				delete(fm, key)
			}
		}
	}
	// These fields come only from the PDF bytes, never from generated YAML.
	delete(fm, "pdf_title")
	delete(fm, "pdf_author")
	delete(fm, "pdf_links")
	delete(fm, "pdf_metadata_status")
	if pdfMetadataStatus != "" {
		fm["pdf_metadata_status"] = pdfMetadataStatus
	}
	if pdfMetadata.Title != "" {
		fm["pdf_title"] = pdfMetadata.Title
	}
	if pdfMetadata.Author != "" {
		fm["pdf_author"] = pdfMetadata.Author
	}
	if len(pdfMetadata.Links) != 0 {
		fm["pdf_links"] = pdfMetadata.Links
	}
	// research_evidence is written by agents, never by the digest; keep it.
	if evidence, ok := previous["research_evidence"]; ok {
		fm["research_evidence"] = evidence
	}
	// Models invent this date (observed: today's date from a stale prompt, or the document's own date).
	fm["ingested_at"] = r.now().Format("2006-01-02")
	// Archive provenance comes only from the capture map Pickup wrote next to
	// the source, and only when its object ID is these bytes' hash; a value
	// from the model or an older run never survives.
	delete(fm, archive.PageCaptureIDsKey)
	delete(fm, archive.PageObjectIDKey)
	if obj, ids, err := archive.CapturesForSource(entry.absPath, hash); err != nil {
		slog.Warn("ingest: archive capture map unreadable; capture IDs not recorded", "source", entry.absPath, "err", err)
	} else if obj != "" {
		fm[archive.PageCaptureIDsKey] = ids
		fm[archive.PageObjectIDKey] = obj
	}
	// The model cannot see the page list, so it invents link targets. Keep the
	// links that resolve and turn the rest into plain display text.
	pages, err := r.listPages()
	if err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "scan wiki: "+err.Error(), classInfra)
		return
	}
	resolver := wikilink.NewSet(pages)
	resolver.Add(page)
	stripped, dropped := wikilink.StripUnresolved(string(body), resolver)
	if len(dropped) > 0 {
		body = []byte(stripped)
		slog.Info("ingest: unlinked targets missing from wiki", "page", page, "count", len(dropped))
	}
	if !validUsageTermsRecord(source) || !validUsageTermsRecord(fm) {
		r.saveRejectedReply(entry.absPath, slug, hash, res.Raw)
		r.recordFailure(entry, hash, origin, prev, report, "validate: malformed usage terms record", classPermanent)
		return
	}
	saved, err := terms.Encode(fm, body)
	if err != nil {
		r.saveRejectedReply(entry.absPath, slug, hash, res.Raw)
		r.recordFailure(entry, hash, origin, prev, report, "validate: usage terms normalization: "+err.Error(), classPermanent)
		return
	}
	if previousPage != page && len(existing) > 0 {
		if err := terms.CheckOverwrite(existing, saved); err != nil {
			r.recordFailure(entry, hash, origin, prev, report, "write: "+err.Error(), classInfra)
			return
		}
	}
	res.PageContent = string(saved)
	if err := r.store.Write(page, saved); err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "write: "+err.Error(), classInfra)
		return
	}
	if err := r.idx.Add(page, res.PageContent, buildMeta(fm, title)); err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "index: "+err.Error(), classInfra)
		return
	}
	if err := r.ledger.supersedePrevSuccess(entry.absPath); err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "ledger: "+err.Error(), classInfra)
		return
	}
	if err := r.ledger.upsert(ledgerRow{sourcePath: entry.absPath, contentHash: hash, sourceDir: entry.sourceDir, digestedAt: r.now().UTC().Format(time.RFC3339Nano), wikiPage: page, status: "success", runOrigin: origin, llmModel: r.cfg.LLM.Model, digestProfile: r.digestProfile()}); err != nil {
		r.recordFailure(entry, hash, origin, prev, report, "ledger: "+err.Error(), classInfra)
		return
	}
	if previousPage != page {
		r.removePreviousPage(previousPage, page)
	}
	report.Digested++
	report.addEvent(FileResult{Path: entry.absPath, Action: actionDigested})
}

// removePreviousPage retires the page an earlier digest of the same source
// wrote at another path. When both paths name one file (normalization-equivalent
// names on APFS) only the stale index key is dropped.
func (r *Runner) removePreviousPage(previous, page string) {
	same, err := r.store.SameFile(previous, page)
	switch {
	case errors.Is(err, cverr.ErrNotFound):
		// The previous file is already gone; only its index key may remain.
	case err != nil:
		slog.Warn("ingest: could not compare previous page during cleanup", "page", previous, "error", err)
		return
	case !same:
		if err := r.store.Delete(previous); err != nil {
			slog.Warn("ingest: could not delete previous page", "page", previous, "error", err)
			return
		}
	}
	if err := r.idx.Remove(previous); err != nil {
		slog.Warn("ingest: could not remove previous page from index", "page", previous, "error", err)
	}
}
func (r *Runner) recordFailure(entry scanEntry, hash, origin string, prev *ledgerRow, report *Report, msg string, class failureClass) {
	attempts := attemptsOf(prev)
	if class == classPermanent {
		attempts++
	}
	status := "failed"
	if class == classRefused {
		status = "refused"
	}
	if err := r.ledger.upsert(ledgerRow{sourcePath: entry.absPath, contentHash: hash, sourceDir: entry.sourceDir, digestedAt: r.now().UTC().Format(time.RFC3339Nano), status: status, attempts: attempts, lastError: msg, runOrigin: origin, llmModel: r.cfg.LLM.Model, digestProfile: r.digestProfile()}); err != nil {
		slog.Error("recordFailure: ledger upsert", "path", entry.absPath, "error", err)
	}
	profile := r.digestProfile()
	legacy := prev != nil && prev.digestProfile == "" && prev.llmModel == r.cfg.LLM.Model
	if class == classPermanent && attempts >= maxAttempts && (prev == nil || (!legacy && (prev.digestProfile != profile || prev.attempts < maxAttempts)) || (legacy && prev.attempts < maxAttempts)) {
		report.NewAttention = append(report.NewAttention, FileResult{Path: entry.absPath, Action: actionFailed, Error: msg})
	}
	if class == classRefused && (prev == nil || (!legacy && (prev.status != "refused" || prev.digestProfile != profile))) {
		report.NewAttention = append(report.NewAttention, FileResult{Path: entry.absPath, Action: actionRefused, Error: msg})
	}
	if class == classRefused {
		report.Refused++
		report.addEvent(FileResult{Path: entry.absPath, Action: actionRefused, Error: msg})
		return
	}
	report.Failed++
	report.addEvent(FileResult{Path: entry.absPath, Action: actionFailed, Error: msg})
}
func (r *Runner) sweepOrphans(ctx context.Context, report *Report, dryRun bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := r.ledger.successRows()
	if err != nil {
		slog.Warn("sweep: ledger query failed", "error", err)
		return err
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].sourceDir == rows[j].sourceDir {
			return rows[i].sourcePath < rows[j].sourcePath
		}
		return rows[i].sourceDir < rows[j].sourceDir
	})

	rowsByDir := make(map[string][]ledgerRow, len(rows))
	for _, row := range rows {
		dir := filepath.Clean(row.sourceDir)
		rowsByDir[dir] = append(rowsByDir[dir], row)
	}

	seenDirs := map[string]struct{}{}
	for _, src := range r.cfg.Sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := filepath.Clean(src.Path)
		if _, seen := seenDirs[dir]; seen {
			continue
		}
		seenDirs[dir] = struct{}{}

		dirRows := rowsByDir[dir]
		if len(dirRows) == 0 {
			continue
		}

		snapshot, ok, err := r.snapshotDir(dir)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			r.reportSweepSourceError(report, dir, err)
			continue
		}
		if !ok {
			continue
		}
		candidates, survivors := orphanCandidates(dirRows, snapshot)
		if survivors < 1 || len(candidates) != 1 {
			continue
		}
		row := candidates[0]

		if dryRun {
			report.Archived++
			report.PerFile = append(report.PerFile, FileResult{
				Path: row.sourcePath, Action: actionWouldArchive,
			})
			continue
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		recheck, ok, err := r.snapshotDir(dir)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			r.reportSweepSourceError(report, dir, err)
			continue
		}
		if !ok {
			continue
		}
		recheckCandidates, recheckSurvivors := orphanCandidates(dirRows, recheck)
		if recheckSurvivors < 1 || len(recheckCandidates) != 1 || !sameLedgerRow(row, recheckCandidates[0]) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		dst := archivedWikiPath(row)
		moveErr := r.store.Move(row.wikiPage, dst)
		if moveErr != nil && !errors.Is(moveErr, cverr.ErrNotFound) {
			slog.Warn("sweep: move failed", "src", row.wikiPage, "dst", dst, "error", moveErr)
			continue
		}

		row.status = "superseded"
		if err := r.ledger.upsert(row); err != nil {
			slog.Warn("sweep: ledger update failed", "path", row.sourcePath, "error", err)
			continue
		}

		report.Archived++
		report.addEvent(FileResult{
			Path: row.sourcePath, Action: actionArchived,
		})
	}
	return nil
}
func (r *Runner) reportSweepSourceError(report *Report, dir string, err error) {
	slog.Warn("sweep: source dir snapshot failed, skipping", "dir", dir, "error", err)
	report.SourceErrors++
	report.addEvent(FileResult{
		Path:   dir,
		Action: actionSourceError,
		Error:  sourceErrorText(err),
	})
}

type sourceSnapshot map[string]struct{}

func (r *Runner) snapshotDir(dir string) (sourceSnapshot, bool, error) {
	entries, err := r.readDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			slog.Warn("sweep: source dir unavailable, skipping", "dir", dir, "error", err)
			return nil, false, nil
		}
		return nil, false, err
	}
	snapshot := make(sourceSnapshot, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		snapshot[filepath.Join(dir, entry.Name())] = struct{}{}
	}
	return snapshot, true, nil
}
func orphanCandidates(rows []ledgerRow, snapshot sourceSnapshot) ([]ledgerRow, int) {
	candidates := make([]ledgerRow, 0, len(rows))
	survivors := 0
	for _, row := range rows {
		if _, ok := snapshot[row.sourcePath]; ok {
			survivors++
			continue
		}
		candidates = append(candidates, row)
	}
	return candidates, survivors
}
func sameLedgerRow(left, right ledgerRow) bool {
	return left.sourcePath == right.sourcePath &&
		left.contentHash == right.contentHash &&
		left.sourceDir == right.sourceDir &&
		left.wikiPage == right.wikiPage
}
func archivedWikiPath(row ledgerRow) string {
	base := filepath.Base(row.wikiPage)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	return "sources/_archived/" + name + "-" + row.contentHash[:8] + ext
}
func (r *Runner) pagePath(slug, absSourcePath string) (string, error) {
	base := "sources/" + slug + ".md"
	taken, err := r.ledger.wikiPageTakenByOther(base, absSourcePath)
	if err != nil {
		return "", err
	}
	if taken {
		return "sources/" + slug + "-" + hash8([]byte(absSourcePath)) + ".md", nil
	}
	return base, nil
}
func (r *Runner) readSchema() (string, error) {
	data, err := r.store.Read(r.cfg.SchemaPath())
	if err != nil {
		if errors.Is(err, cverr.ErrNotFound) {
			return schema.DefaultContent, nil
		}
		return "", fmt.Errorf("ingest.Run: %w", err)
	}
	return string(data), nil
}

// saveRejectedReply keeps the backend's unmodified reply for a page that failed
// validation in <dir(db_path)>/rejected-replies/<slug>-<hash12>-<path8>.raw,
// outside the wiki, so a later look can tell why the model's output was
// rejected; the ledger keeps only the error text. path8 separates two sources
// with the same name and content. One file per source path and content,
// replaced on each retry. A backend that keeps no raw reply saves nothing.
// A save failure is logged and never changes the item's classification.
func (r *Runner) saveRejectedReply(sourcePath, slug, hash string, raw []byte) {
	if len(raw) == 0 {
		return
	}
	pathID := fmt.Sprintf("%x", sha256.Sum256([]byte(sourcePath)))[:8]
	name := slug + "-" + hash[:12] + "-" + pathID + ".raw"
	if err := writePrivateFile(config.RejectedRepliesDir(r.dbPath), name, raw, r.cfg.WikiDir); err != nil {
		slog.Warn("ingest: could not save rejected reply", "source_hash_prefix", hash[:12], "error", err)
	}
}

// writePrivateFile replaces dir/name with data and never follows a symlink at
// either path. dir is created 0700 when missing and is refused unless it is a
// real directory owned by this user with no group or world bits. The data goes
// to a new 0600 temporary file that is renamed over name, so a symlink at name
// is replaced, not written through, and an older file's looser mode is not
// kept. Nothing is written when dir resolves to notWithin or a directory under
// it, however either path is reached through symlinks.
func writePrivateFile(dir, name string, data []byte, notWithin string) error {
	var forbidden unix.Stat_t
	if err := unix.Stat(notWithin, &forbidden); err != nil {
		return fmt.Errorf("stat %s: %w", notWithin, err)
	}
	parent, err := unix.Open(filepath.Dir(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", filepath.Dir(dir), err)
	}
	defer unix.Close(parent)
	// Checked before Mkdirat, so a parent that resolves into the wiki gets no
	// new directory there either.
	if inside, err := dirWithin(parent, forbidden); err != nil || inside {
		return refuseWithin(filepath.Dir(dir), notWithin, err)
	}
	base := filepath.Base(dir)
	if err := unix.Mkdirat(parent, base, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	dirfd, err := unix.Openat(parent, base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer unix.Close(dirfd)
	// The parent is outside, so only dir itself can still be the wiki root.
	if inside, err := dirWithin(dirfd, forbidden); err != nil || inside {
		return refuseWithin(dir, notWithin, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(dirfd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&0o077 != 0 {
		return fmt.Errorf("%s must be a directory owned by uid %d with no group or world access; found uid %d mode %o", dir, os.Geteuid(), st.Uid, st.Mode&0o777)
	}
	// Short and independent of name: a 220-byte slug already gives a 246-byte
	// name, and the 255-byte file-name limit leaves no room to extend it.
	tmp := ".tmp-" + rand.Text()
	fd, err := unix.Openat(dirfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary file in %s: %w", dir, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(dir, tmp))
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = unix.Unlinkat(dirfd, tmp, 0)
		return fmt.Errorf("write %s: %w", filepath.Join(dir, tmp), err)
	}
	if err := unix.Renameat(dirfd, tmp, dirfd, name); err != nil {
		_ = unix.Unlinkat(dirfd, tmp, 0)
		return fmt.Errorf("rename into %s: %w", filepath.Join(dir, name), err)
	}
	return nil
}

func refuseWithin(dir, notWithin string, err error) error {
	if err != nil {
		return fmt.Errorf("check %s against %s: %w", dir, notWithin, err)
	}
	return fmt.Errorf("%s resolves inside %s", dir, notWithin)
}

// dirWithin reports whether the directory open at fd is target or lies under
// it, by walking ".." to the root and comparing device and inode. Unlike a
// path comparison, this sees through symlinks and case-insensitive names.
func dirWithin(fd int, target unix.Stat_t) (bool, error) {
	cur, err := unix.Dup(fd)
	if err != nil {
		return false, err
	}
	for {
		var st unix.Stat_t
		if err := unix.Fstat(cur, &st); err != nil {
			unix.Close(cur)
			return false, err
		}
		if st.Dev == target.Dev && st.Ino == target.Ino {
			unix.Close(cur)
			return true, nil
		}
		up, err := unix.Openat(cur, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		unix.Close(cur)
		if err != nil {
			return false, err
		}
		var ust unix.Stat_t
		if err := unix.Fstat(up, &ust); err != nil {
			unix.Close(up)
			return false, err
		}
		if ust.Dev == st.Dev && ust.Ino == st.Ino {
			unix.Close(up)
			return false, nil
		}
		cur = up
	}
}
func attemptsOf(prev *ledgerRow) int {
	if prev == nil {
		return 0
	}
	return prev.attempts
}
func contentHash(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)
}

// hashFile streams the file into a sha256 hasher so full contents are never
// retained in memory. Only the hex digest is kept per scan entry. It opens
// without following a final symlink and without blocking, and refuses
// anything but a regular file, so a FIFO swapped in cannot hang the run.
func hashFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	// Read at most one byte past the size at open, so a file that keeps
	// growing cannot keep the hash reading; a size change is an error.
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, info.Size()+1))
	if err != nil {
		return "", err
	}
	if n != info.Size() {
		return "", fmt.Errorf("%s changed size while being read", filepath.Base(path))
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// stopIfChanged re-hashes a source after the scan. It reports a read
// failure as skipped (as the scan does) and a different hash as deferred,
// and returns true in both cases so nothing is recorded under the scan's
// hash. Like the scan's hash, this read takes no context: a source mount
// that stalls mid-read holds the run (and ingest.lock) until the read
// returns or the process is stopped.
func (r *Runner) stopIfChanged(entry scanEntry, hash string, report *Report) bool {
	now, err := hashFile(entry.absPath)
	if err != nil {
		// Skipped and deferred are not state changes, so they go to
		// PerFile only, never to OnEvent (as in the scan).
		report.Skipped++
		report.PerFile = append(report.PerFile, FileResult{Path: entry.absPath, Action: actionSkipped, Error: "read: " + sourceErrorText(err)})
		return true
	}
	if now != hash {
		deferChanged(report, entry)
		return true
	}
	return false
}
func sourceErrorText(err error) string {
	if !errors.Is(err, fs.ErrPermission) {
		return err.Error()
	}
	msg := "permission denied: cannot read source"
	if runtime.GOOS == "darwin" {
		msg += `; macOS consent required, see README "Schedule zero-touch ingest"`
	}
	return msg
}
func hash8(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)[:8]
}
func containsType(types []string, ext string) bool {
	for _, t := range types {
		if t == ext {
			return true
		}
	}
	return false
}
func slugFor(absPath, hash string) string {
	base := filepath.Base(absPath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	// APFS reports Hangul file names decomposed; the slug (and the page name
	// built from it) must be NFC, and truncateNFDSafe assumes NFC input.
	base = norm.NFC.String(base)
	base = strings.ToLower(base)
	base = strings.ReplaceAll(base, " ", "-")

	var b strings.Builder
	for _, ch := range base {
		if unicode.IsLetter(ch) || unicode.IsDigit(ch) || ch == '.' || ch == '_' || ch == '-' {
			b.WriteRune(ch)
		}
	}
	slug := collapseDashes(b.String())
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return "src-" + hash[:8]
	}
	// iCloud Drive converts filenames from NFC to NFD, which can expand
	// Korean characters 2-3x in byte length (e.g. 126 → 276 bytes).
	// The filesystem filename limit is 255 bytes. Cap the slug so the
	// NFD form of "sources/<slug>-<hash8>.md" stays safely under 255.
	// Budget: 255 - len("sources/") - len("-") - 8 - len(".md") = 236.
	slug = truncateNFDSafe(slug, 220)
	slug = strings.Trim(slug, "-")
	if slug == "" {
		return "src-" + hash[:8]
	}
	return slug
}
func collapseDashes(s string) string {
	var b strings.Builder
	prevDash := false
	for _, ch := range s {
		if ch == '-' {
			if prevDash {
				continue
			}
			prevDash = true
		} else {
			prevDash = false
		}
		b.WriteRune(ch)
	}
	return b.String()
}

// truncateNFDSafe truncates s (NFC) so its NFD byte representation does not
// exceed maxBytes, without splitting a multi-byte character.
func truncateNFDSafe(s string, maxBytes int) string {
	nfd := norm.NFD.String(s)
	if len(nfd) <= maxBytes {
		return s
	}
	// Walk rune-by-rune through the NFC string, accumulating NFD byte cost.
	var nfcCut int
	var nfdLen int
	for i, r := range s {
		rNFD := norm.NFD.String(string(r))
		if nfdLen+len(rNFD) > maxBytes {
			nfcCut = i
			break
		}
		nfdLen += len(rNFD)
		nfcCut = i + utf8.RuneLen(r)
	}
	return s[:nfcCut]
}

// ErrAlreadyRunning is returned by Run when another ingest holds the flock.
// failureClass adjudicates whether a digest failure consumes a retry attempt.
// Only permanent (digest-output) problems increment attempts; transient LLM
// errors and infrastructure errors (write/index/ledger) are recorded as failed
// without consuming an attempt, so the file retries on the next run.
// DigestProfile returns the retry identity for a digest configuration.
// ExtractionContractVersion is included because text-mode provider input is
// produced by the local extractor rather than sent as a raw PDF.
// hashFile streams the file into a sha256 hasher so full contents are never
// retained in memory. Only the hex digest is kept per scan entry.

func parsePage(content string) (map[string]any, string, []byte, bool) {
	fm, title, body, err := checkPage(content)
	return fm, title, body, err == nil
}

var errNoTitle = errors.New("page missing frontmatter or title")

// checkPage validates a generated page and says why it is rejected. A YAML
// error is reported as such instead of as a missing frontmatter, so the
// attention report shows the real cause. A page that fails is checked once
// more after repairEnvelope; the original error is reported if that fails too.
func checkPage(content string) (map[string]any, string, []byte, error) {
	fm, title, body, err := checkPageExact(content)
	if err == nil {
		return fm, title, body, nil
	}
	if repaired, ok := repairEnvelope(content); ok {
		if fm, title, body, rerr := checkPageExact(repaired); rerr == nil {
			return fm, title, body, nil
		}
	}
	return nil, "", nil, err
}

func checkPageExact(content string) (map[string]any, string, []byte, error) {
	fm, body, err := terms.Parse([]byte(content))
	if err != nil {
		repaired, ok := quoteTitleLine(content)
		if !ok {
			return nil, "", nil, fmt.Errorf("frontmatter YAML: %w", err)
		}
		var rerr error
		if fm, body, rerr = terms.Parse([]byte(repaired)); rerr != nil {
			return nil, "", nil, fmt.Errorf("frontmatter YAML: %w", err)
		}
	}
	titleVal, ok := fm["title"]
	if !ok {
		return nil, "", nil, errNoTitle
	}
	title := strings.TrimSpace(fmt.Sprint(titleVal))
	if title == "" {
		return nil, "", nil, errNoTitle
	}
	return fm, title, body, nil
}

// repairEnvelope fixes two envelope mistakes seen in local-model replies
// (2026-12-03), and reports whether it changed anything:
//   - text before the first code fence, in a reply that does not start with
//     `---`: the text and the fence are dropped, keeping llm.FenceBody;
//   - frontmatter with no `---` line after the opening one: a closing `---`
//     is inserted at the first blank line, but only when the next non-blank
//     line is an ATX heading (isATXHeading) and the first line after the
//     headings and blank lines there is not a `key:` line. An ATX heading is
//     also a YAML comment, so a key right after it may be a frontmatter key
//     that the close would move into the body. A page with any later `---` is
//     left alone, because that line may be the real close.
//
// The page is stored from the parsed metadata, so a repair never reaches disk
// as written by the model.
func repairEnvelope(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	changed := false
	if inner, ok := unwrapFencedPage(lines); ok {
		lines, changed = inner, true
	}
	if closed, ok := closeFrontmatter(lines); ok {
		lines, changed = closed, true
	}
	return strings.Join(lines, "\n"), changed
}

func unwrapFencedPage(lines []string) ([]string, bool) {
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "---" {
		return nil, false
	}
	for i, line := range lines {
		if !llm.IsFence(line) {
			continue
		}
		return llm.FenceBody(line, lines[i+1:]), true
	}
	return nil, false
}

func closeFrontmatter(lines []string) ([]string, bool) {
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return nil, false
	}
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			return nil, false
		}
	}
	for i := 2; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" {
			continue
		}
		next := i + 1
		for next < len(lines) && strings.TrimSpace(lines[next]) == "" {
			next++
		}
		if next == len(lines) || !isATXHeading(lines[next]) || keyAfterComments(lines[next:]) {
			return nil, false
		}
		closed := make([]string, 0, len(lines)+1)
		closed = append(closed, lines[:i]...)
		closed = append(closed, "---")
		return append(closed, lines[i:]...), true
	}
	return nil, false
}

var yamlKeyLine = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*:(\s|$)`)

// keyAfterComments reports whether the first line of lines that is neither
// blank nor an ATX heading has the shape of a top-level YAML key.
func keyAfterComments(lines []string) bool {
	for _, line := range lines {
		if strings.TrimSpace(line) == "" || isATXHeading(line) {
			continue
		}
		return yamlKeyLine.MatchString(line)
	}
	return false
}

// isATXHeading reports whether line is a CommonMark ATX heading: at most three
// leading spaces, 1 to 6 `#`, then a space, a tab, or the end of the line.
func isATXHeading(line string) bool {
	rest := strings.TrimLeft(line, " ")
	if len(line)-len(rest) > 3 {
		return false
	}
	n := len(rest) - len(strings.TrimLeft(rest, "#"))
	if n < 1 || n > 6 {
		return false
	}
	return n == len(rest) || rest[n] == ' ' || rest[n] == '\t'
}

// quoteTitleLine rewrites the frontmatter `title:` line so its whole remainder
// is one YAML string. Models copy a headline that begins with a quote into
// `title: "headline" more words`, which is not valid YAML; the remainder is
// taken literally, outer quotes included. Only the title line is touched, and
// the page is stored from the parsed metadata, so the rewrite never reaches disk.
func quoteTitleLine(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return "", false
		}
		value, found := strings.CutPrefix(lines[i], "title:")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return "", false
		}
		quoted, err := yaml.Marshal(value)
		if err != nil {
			return "", false
		}
		lines[i] = "title: " + strings.TrimRight(string(quoted), "\n")
		return strings.Join(lines, "\n"), true
	}
	return "", false
}

func validUsageTermsRecord(metadata map[string]any) bool {
	record, ok := metadata["usage_terms"]
	if !ok {
		return true
	}
	_, ok = record.(map[string]any)
	return ok
}

func buildMeta(fm map[string]any, title string) map[string]string {
	pageType, _ := fm["type"].(string)
	category, _ := fm["category"].(string)
	return map[string]string{
		"title":    title,
		"type":     pageType,
		"category": index.NormalizeCategory(category),
		"tags":     joinTags(fm["tags"]),
	}
}

func joinTags(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, ",")
	case []string:
		return strings.Join(t, ",")
	default:
		return ""
	}
}

func acquireLock(dbPath string) (func(), error) {
	lockPath := filepath.Join(filepath.Dir(dbPath), "ingest.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ingest.Run: open lock %s: %w", lockPath, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("ingest.Run: flock %s: %w", lockPath, err)
	}
	return func() {
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

// deferChanged reports a source whose bytes no longer hash to the scan's
// hash. Nothing is recorded under the old hash (no page, ledger row, or
// archive capture keys); the next run sees the new bytes.
func deferChanged(report *Report, entry scanEntry) {
	report.Deferred++
	report.PerFile = append(report.PerFile, FileResult{Path: entry.absPath, Action: actionDeferred, Error: "changed since the scan"})
}
