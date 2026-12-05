package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/teslamint/cogvault/internal/adapter/markdown"
	"github.com/teslamint/cogvault/internal/config"
	"github.com/teslamint/cogvault/internal/evidence"
	"github.com/teslamint/cogvault/internal/extract"
	"github.com/teslamint/cogvault/internal/index"
	"github.com/teslamint/cogvault/internal/llm"
	"github.com/teslamint/cogvault/internal/storage"
)

func TestRunSetsIngestedAtFromRunClock(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "---\ntitle: T\ntype: source\ningested_at: 2024-01-15\n---\n\nbody\n"}, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	// 01:30 KST is 2026-10-25 in UTC, so this distinguishes the local date SPEC §10.1 names.
	now := time.Date(2026, 10, 26, 1, 30, 0, 0, time.FixedZone("KST", 9*3600))
	h.runner.now = func() time.Time { return now }
	src := h.write(t, "dated.md", "content")
	// The injected clock also drives the settle gate; keep the file older than it.
	if err := os.Chtimes(src, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Run(context.Background(), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	page, err := h.store.Read("sources/dated.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), "ingested_at: \"2026-10-26\"") {
		t.Fatalf("page frontmatter:\n%s", page)
	}
}

// TestRunUnlinksTargetsMissingFromWiki pins SPEC §10.1: the model cannot see
// the wiki's page list, so it invents [[links]]. Ingest keeps links that
// resolve and turns the rest into their display text before saving.
func TestRunUnlinksTargetsMissingFromWiki(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "---\ntitle: T\ntype: source\n---\n\n## 관련 페이지\n- [[keep]]\n- [[invented-page|만든 이름]]\n- [[" + req.PageSlug + "]]\n"}, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	if err := h.store.Write("concept/keep.md", []byte("---\ntitle: Keep\n---\n")); err != nil {
		t.Fatal(err)
	}
	h.write(t, "linked.md", "content")
	if _, err := h.runner.Run(context.Background(), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	page, err := h.store.Read("sources/linked.md")
	if err != nil {
		t.Fatal(err)
	}
	got := string(page)
	for _, want := range []string{"- [[keep]]\n", "- 만든 이름\n", "- [[linked]]\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("saved page missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "invented-page") {
		t.Errorf("unresolved link kept:\n%s", got)
	}
}

var errPermanent = errors.New("permanent digest failure")

type mockLLM struct {
	mu        sync.Mutex
	requests  []llm.DigestRequest
	fn        func(req llm.DigestRequest) (*llm.DigestResult, error)
	ctxFn     func(context.Context)
	inputMode llm.InputMode
}

func (m *mockLLM) Digest(ctx context.Context, req llm.DigestRequest) (*llm.DigestResult, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	ctxFn := m.ctxFn
	m.mu.Unlock()
	if ctxFn != nil {
		ctxFn(ctx)
	}
	return m.fn(req)
}

func (m *mockLLM) InputMode() llm.InputMode { return m.inputMode }

func (m *mockLLM) Name() string { return "mock" }

func validPage(title string) string {
	return "---\ntitle: " + title + "\ntype: source\ntags:\n  - alpha\n  - beta\n---\n\nbody content here\n"
}

func okLLM() *mockLLM {
	return &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: validPage(req.PageSlug)}, nil
	}}
}

type harness struct {
	runner  *Runner
	llm     *mockLLM
	srcDir  string
	wikiDir string
	dbPath  string
	store   storage.Storage
	idx     index.Index
}

func newHarness(t *testing.T, types []string, m *mockLLM) *harness {
	t.Helper()
	return newHarnessWith(t, types, m, nil)
}

// newHarnessWith is newHarness with a config change applied before New, so
// a test can exercise what New wires from the config.
func newHarnessWith(t *testing.T, types []string, m *mockLLM, mutate func(*config.Config)) *harness {
	t.Helper()
	root := t.TempDir()
	wikiDir := filepath.Join(root, "wiki")
	srcDir := filepath.Join(root, "src")
	dbPath := filepath.Join(root, "cogvault.db")
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		WikiDir:       wikiDir,
		DBPath:        dbPath,
		Sources:       []config.SourceDir{{Path: srcDir, Types: types}},
		Adapter:       "obsidian",
		MaxFileSizeMB: 32,
	}
	if mutate != nil {
		mutate(cfg)
	}
	store := storage.NewFSStorage(wikiDir, cfg)
	idx, err := index.NewSQLiteIndex(wikiDir, dbPath, cfg)
	if err != nil {
		t.Fatalf("NewSQLiteIndex: %v", err)
	}
	t.Cleanup(func() { idx.Close() })

	runner, err := New(cfg, store, idx, m, dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { runner.Close() })
	runner.settleWindow = 0 // digest fresh temp files by default

	return &harness{runner: runner, llm: m, srcDir: srcDir, wikiDir: wikiDir, dbPath: dbPath, store: store, idx: idx}
}

func (h *harness) write(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(h.srcDir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (h *harness) writeInDir(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func logFixture(t *testing.T, h *harness, extras ...string) {
	t.Helper()
	root := filepath.Dir(h.wikiDir)
	t.Logf("fixture_root=%s wiki_dir=%s src_dir=%s db_path=%s", root, h.wikiDir, h.srcDir, h.dbPath)
	for _, extra := range extras {
		t.Log(extra)
	}
}

func TestNewAttentionPermanentFailureReachesMaxAttempts(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.LLM.Model = "current-model"
	report := &Report{}
	entry := scanEntry{absPath: filepath.Join(h.srcDir, "permanent.md"), sourceDir: h.srcDir}
	prev := &ledgerRow{attempts: maxAttempts - 1, llmModel: "current-model"}

	h.runner.recordFailure(entry, "hash", "scheduled", prev, report, "validate: invalid page", classPermanent)

	want := []FileResult{{Path: entry.absPath, Action: actionFailed, Error: "validate: invalid page"}}
	if !reflect.DeepEqual(report.NewAttention, want) {
		t.Fatalf("NewAttention = %#v, want %#v", report.NewAttention, want)
	}
}

func TestNewAttentionAlreadyExhaustedCurrentModelIsExcluded(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.LLM.Model = "current-model"
	report := &Report{}
	entry := scanEntry{absPath: filepath.Join(h.srcDir, "exhausted.md"), sourceDir: h.srcDir}
	prev := &ledgerRow{attempts: maxAttempts, llmModel: "current-model"}

	h.runner.recordFailure(entry, "hash", "scheduled", prev, report, "validate: invalid page", classPermanent)

	if len(report.NewAttention) != 0 {
		t.Fatalf("NewAttention = %#v, want empty", report.NewAttention)
	}
}

func TestNewAttentionNewRefusal(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.LLM.Model = "current-model"
	report := &Report{}
	entry := scanEntry{absPath: filepath.Join(h.srcDir, "refused.md"), sourceDir: h.srcDir}

	h.runner.recordFailure(entry, "hash", "scheduled", nil, report, "digest: policy refusal", classRefused)

	want := []FileResult{{Path: entry.absPath, Action: actionRefused, Error: "digest: policy refusal"}}
	if !reflect.DeepEqual(report.NewAttention, want) {
		t.Fatalf("NewAttention = %#v, want %#v", report.NewAttention, want)
	}
}

func TestNewAttentionAlreadyRefusedCurrentModelIsExcluded(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.LLM.Model = "current-model"
	report := &Report{}
	entry := scanEntry{absPath: filepath.Join(h.srcDir, "refused.md"), sourceDir: h.srcDir}
	prev := &ledgerRow{status: "refused", llmModel: "current-model"}

	h.runner.recordFailure(entry, "hash", "scheduled", prev, report, "digest: policy refusal", classRefused)

	if len(report.NewAttention) != 0 {
		t.Fatalf("NewAttention = %#v, want empty", report.NewAttention)
	}
}

func TestNewAttentionModelChangeCarryover(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.LLM.Model = "new-model"
	report := &Report{}
	entry := scanEntry{absPath: filepath.Join(h.srcDir, "carryover.md"), sourceDir: h.srcDir}
	prev := &ledgerRow{attempts: maxAttempts, llmModel: "old-model"}

	h.runner.recordFailure(entry, "hash", "scheduled", prev, report, "validate: invalid page", classPermanent)

	want := []FileResult{{Path: entry.absPath, Action: actionFailed, Error: "validate: invalid page"}}
	if !reflect.DeepEqual(report.NewAttention, want) {
		t.Fatalf("NewAttention = %#v, want %#v", report.NewAttention, want)
	}
}

func TestNewAttentionTransientAndInfraFailuresAreExcluded(t *testing.T) {
	for _, class := range []failureClass{classTransient, classInfra} {
		t.Run(failureClassName(class), func(t *testing.T) {
			h := newHarness(t, []string{"md"}, okLLM())
			h.runner.cfg.LLM.Model = "current-model"
			report := &Report{}
			entry := scanEntry{absPath: filepath.Join(h.srcDir, "retry.md"), sourceDir: h.srcDir}
			prev := &ledgerRow{attempts: maxAttempts, llmModel: "old-model"}

			h.runner.recordFailure(entry, "hash", "scheduled", prev, report, "digest: retry", class)

			if len(report.NewAttention) != 0 {
				t.Fatalf("NewAttention = %#v, want empty", report.NewAttention)
			}
		})
	}
}

func TestNewAttentionLedgerUpsertFailureStillProducesCandidate(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.LLM.Model = "current-model"
	report := &Report{}
	entry := scanEntry{absPath: filepath.Join(h.srcDir, "closed-ledger.md"), sourceDir: h.srcDir}
	prev := &ledgerRow{attempts: maxAttempts - 1, llmModel: "current-model"}
	if err := h.runner.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	h.runner.recordFailure(entry, "hash", "scheduled", prev, report, "validate: invalid page", classPermanent)

	want := []FileResult{{Path: entry.absPath, Action: actionFailed, Error: "validate: invalid page"}}
	if !reflect.DeepEqual(report.NewAttention, want) {
		t.Fatalf("NewAttention = %#v, want %#v", report.NewAttention, want)
	}
}

func failureClassName(class failureClass) string {
	switch class {
	case classTransient:
		return "transient"
	case classInfra:
		return "infra"
	default:
		return "unknown"
	}
}

func TestRunHappyPathTwoFiles(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	a := h.write(t, "note-one.md", "content one")
	b := h.write(t, "note-two.md", "content two")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 2 || rep.Failed != 0 || rep.Skipped != 0 {
		t.Fatalf("counts = %+v", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}

	for _, p := range []string{"sources/note-one.md", "sources/note-two.md"} {
		if ok, _ := h.store.Exists(p); !ok {
			t.Fatalf("page %s missing", p)
		}
		if meta, err := h.idx.GetMeta(p); err != nil || meta == nil {
			t.Fatalf("index meta %s: %v", p, err)
		}
	}

	for _, src := range []string{a, b} {
		row, found, _ := h.runner.ledger.lookup(src, contentHash(mustRead(t, src)))
		if !found || row.status != "success" || row.runOrigin != "scheduled" {
			t.Fatalf("ledger row for %s: found=%v row=%+v", src, found, row)
		}
	}
}

func TestRunIdempotentSecondRun(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "content one")
	h.write(t, "b.md", "content two")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep.Digested != 0 || rep.Unchanged != 2 {
		t.Fatalf("second run counts = %+v, want digested=0 unchanged=2", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
	if len(h.llm.requests) != 2 {
		t.Fatalf("llm called %d times, want 2 (no re-digest)", len(h.llm.requests))
	}
}

func TestRunDeferredWithinSettleWindow(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.settleWindow = settleWindow // restore default 2m
	h.write(t, "fresh.md", "content")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Deferred != 1 || rep.Digested != 0 {
		t.Fatalf("counts = %+v, want deferred=1 digested=0", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
	if len(h.llm.requests) != 0 {
		t.Fatal("llm called for deferred file")
	}
}

func TestRunSupersedeOnContentChange(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "note.md", "original content")
	oldHash := contentHash([]byte("original content"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// change content -> new hash -> re-digest -> old row superseded
	h.write(t, "note.md", "changed content")
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("second run digested = %d, want 1", rep.Digested)
	}

	oldRow, found, _ := h.runner.ledger.lookup(src, oldHash)
	if !found || oldRow.status != "superseded" {
		t.Fatalf("old row status: found=%v row=%+v, want superseded", found, oldRow)
	}
	newRow, found, _ := h.runner.ledger.lookup(src, contentHash([]byte("changed content")))
	if !found || newRow.status != "success" {
		t.Fatalf("new row: found=%v row=%+v, want success", found, newRow)
	}
	// same page path overwritten
	if ok, _ := h.store.Exists("sources/note.md"); !ok {
		t.Fatal("sources/note.md missing after overwrite")
	}
}
func TestRunRemovesPreviousPageWhenPathChanges(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "note.md", "old source")
	oldPage := "sources/old-name.md"
	if err := h.store.Write(oldPage, []byte(validPage("Old name"))); err != nil {
		t.Fatal(err)
	}
	if err := h.idx.Add(oldPage, validPage("Old name"), buildMeta(map[string]any{"title": "Old name"}, "Old name")); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath: src, contentHash: contentHash([]byte("old source")),
		sourceDir: h.srcDir, wikiPage: oldPage, status: "success",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	h.write(t, "note.md", "changed source")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("Digested = %d, want 1", rep.Digested)
	}
	if exists, err := h.store.Exists(oldPage); err != nil || exists {
		t.Fatalf("old page exists=%v err=%v, want absent", exists, err)
	}
	if meta, err := h.idx.GetMeta(oldPage); err == nil || meta != nil {
		t.Fatalf("old index entry meta=%v err=%v, want absent", meta, err)
	}
	newRow, found, err := h.runner.ledger.lookup(src, contentHash([]byte("changed source")))
	if err != nil || !found || newRow.status != "success" || newRow.wikiPage != "sources/note.md" {
		t.Fatalf("new ledger row = %+v found=%v err=%v, want success for sources/note.md", newRow, found, err)
	}
	if exists, err := h.store.Exists(newRow.wikiPage); err != nil || !exists {
		t.Fatalf("new page exists=%v err=%v, want present", exists, err)
	}
}

func TestRunKeepsPreviousPageWhenPathIsUnchanged(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "note.md", "old source")
	page := "sources/note.md"
	oldContent := []byte(validPage("Old name"))
	if err := h.store.Write(page, oldContent); err != nil {
		t.Fatal(err)
	}
	if err := h.idx.Add(page, string(oldContent), buildMeta(map[string]any{"title": "Old name"}, "Old name")); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath: src, contentHash: contentHash([]byte("old source")),
		sourceDir: h.srcDir, wikiPage: page, status: "success",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	h.write(t, "note.md", "changed source")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if exists, err := h.store.Exists(page); err != nil || !exists {
		t.Fatalf("page exists=%v err=%v, want present", exists, err)
	}
	if meta, err := h.idx.GetMeta(page); err != nil || meta == nil {
		t.Fatalf("index entry meta=%v err=%v, want present", meta, err)
	}
}

type deleteFailStorage struct{ storage.Storage }

func (s deleteFailStorage) Delete(string) error { return errors.New("delete failed") }

func TestRunSucceedsWhenPreviousPageCleanupFails(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "note.md", "old source")
	oldPage := "sources/old-name.md"
	oldContent := []byte(validPage("Old name"))
	if err := h.store.Write(oldPage, oldContent); err != nil {
		t.Fatal(err)
	}
	if err := h.idx.Add(oldPage, string(oldContent), buildMeta(map[string]any{"title": "Old name"}, "Old name")); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath: src, contentHash: contentHash([]byte("old source")),
		sourceDir: h.srcDir, wikiPage: oldPage, status: "success",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	h.write(t, "note.md", "changed source")
	h.runner.store = deleteFailStorage{h.store}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("Digested = %d, want 1", rep.Digested)
	}
	newRow, found, err := h.runner.ledger.lookup(src, contentHash([]byte("changed source")))
	if err != nil || !found || newRow.status != "success" || newRow.wikiPage != "sources/note.md" {
		t.Fatalf("new ledger row = %+v found=%v err=%v, want success for sources/note.md", newRow, found, err)
	}
}

func TestRunRemovesPreviousIndexKeyWhenPreviousFileIsGone(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "note.md", "old source")
	oldPage := "sources/old-name.md"
	if err := h.idx.Add(oldPage, validPage("Old name"), buildMeta(map[string]any{"title": "Old name"}, "Old name")); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath: src, contentHash: contentHash([]byte("old source")),
		sourceDir: h.srcDir, wikiPage: oldPage, status: "success",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	h.write(t, "note.md", "changed source")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("Digested = %d, want 1", rep.Digested)
	}
	if meta, err := h.idx.GetMeta(oldPage); err == nil || meta != nil {
		t.Fatalf("old index entry meta=%v err=%v, want removed", meta, err)
	}
	if meta, err := h.idx.GetMeta("sources/note.md"); err != nil || meta == nil {
		t.Fatalf("new index entry meta=%v err=%v, want present", meta, err)
	}
}

func TestRunKeepsResearchEvidenceOnRedigest(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "note.md", "old source")
	page := "sources/note.md"
	evidenceRecord := "research_evidence:\n  version: 1\n  claims:\n    - id: c1\n      text: claim\n      kind: empirical\n      sources:\n        - ref: sources/note.md\n"
	seedPage(t, h, page, "---\ntitle: Old\ntype: source\n"+evidenceRecord+"---\n\nold body\n")
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath: src, contentHash: contentHash([]byte("old source")),
		sourceDir: h.srcDir, wikiPage: page, status: "success",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	h.write(t, "note.md", "changed source")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	saved, err := h.store.Read(page)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "old body") {
		t.Fatalf("page was not regenerated: %q", saved)
	}
	if got := evidence.Summarize(saved); got.Status != "recorded" || got.ClaimCount != 1 || got.Claims[0].ID != "c1" {
		t.Fatalf("research_evidence after re-digest = %#v, want the previous record", got)
	}
}

// sameFileStorage reports alias as the same file as target, standing in for
// normalization-equivalent names on APFS.
type sameFileStorage struct {
	storage.Storage
	alias, target string
}

func (s sameFileStorage) SameFile(a, b string) (bool, error) {
	if a == s.alias && b == s.target {
		return true, nil
	}
	return s.Storage.SameFile(a, b)
}

func seedPage(t *testing.T, h *harness, path, content string) {
	t.Helper()
	if err := h.store.Write(path, []byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := h.idx.Add(path, content, buildMeta(map[string]any{"title": "T"}, "T")); err != nil {
		t.Fatal(err)
	}
}

func TestRemovePreviousPageDeletesDistinctFileWithEqualBytes(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	content := validPage("Same")
	seedPage(t, h, "sources/old-name.md", content)
	seedPage(t, h, "sources/note.md", content)

	h.runner.removePreviousPage("sources/old-name.md", "sources/note.md")

	if exists, err := h.store.Exists("sources/old-name.md"); err != nil || exists {
		t.Fatalf("old page exists=%v err=%v, want deleted", exists, err)
	}
	if meta, err := h.idx.GetMeta("sources/old-name.md"); err == nil || meta != nil {
		t.Fatalf("old index entry meta=%v err=%v, want removed", meta, err)
	}
	if exists, err := h.store.Exists("sources/note.md"); err != nil || !exists {
		t.Fatalf("new page exists=%v err=%v, want present", exists, err)
	}
}

func TestRemovePreviousPageKeepsAliasFileButDropsItsIndexKey(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	seedPage(t, h, "sources/old-alias.md", validPage("Old"))
	seedPage(t, h, "sources/note.md", validPage("New"))
	h.runner.store = sameFileStorage{Storage: h.store, alias: "sources/old-alias.md", target: "sources/note.md"}

	h.runner.removePreviousPage("sources/old-alias.md", "sources/note.md")

	if exists, err := h.store.Exists("sources/old-alias.md"); err != nil || !exists {
		t.Fatalf("alias file exists=%v err=%v, want kept", exists, err)
	}
	if meta, err := h.idx.GetMeta("sources/old-alias.md"); err == nil || meta != nil {
		t.Fatalf("alias index entry meta=%v err=%v, want removed", meta, err)
	}
	if meta, err := h.idx.GetMeta("sources/note.md"); err != nil || meta == nil {
		t.Fatalf("new index entry meta=%v err=%v, want present", meta, err)
	}
}

func TestRunSlugCollisionDifferentSource(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	// second source dir with a same-basename file
	srcDir2 := filepath.Join(filepath.Dir(h.srcDir), "src2")
	if err := os.MkdirAll(srcDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	h.runner.cfg.Sources = append(h.runner.cfg.Sources, config.SourceDir{Path: srcDir2, Types: []string{"md"}})
	h.write(t, "note.md", "first")
	other := filepath.Join(srcDir2, "note.md")
	if err := os.WriteFile(other, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 2 {
		t.Fatalf("digested = %d, want 2", rep.Digested)
	}
	if ok, _ := h.store.Exists("sources/note.md"); !ok {
		t.Fatal("base page missing")
	}
	suffixed := "sources/note-" + hash8([]byte(other)) + ".md"
	if ok, _ := h.store.Exists(suffixed); !ok {
		t.Fatalf("collision page %s missing", suffixed)
	}
}

func TestRunOversizedAndTypeExcluded(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.maxFileSize = 8
	h.write(t, "image.png", "not markdown type")
	h.write(t, "big.md", "this content exceeds eight bytes")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Skipped != 2 || rep.Digested != 0 {
		t.Fatalf("counts = %+v, want skipped=2 digested=0", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
	// neither persisted to ledger
	var count int
	if err := h.runner.ledger.db.QueryRow(`SELECT COUNT(1) FROM ingest_ledger`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("ledger rows = %d, want 0", count)
	}
}

func TestRunSymlinkSilentlySkipped(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "real.md", "content")
	target := filepath.Join(h.srcDir, "real.md")
	link := filepath.Join(h.srcDir, "link.md")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Scanned != 1 {
		t.Errorf("scanned = %d, want 1 (symlink silently skipped pre-scan)", rep.Scanned)
	}
	if rep.Digested != 1 {
		t.Errorf("digested = %d, want 1 (only real.md)", rep.Digested)
	}
}

func TestRunConfigMaxFileSize(t *testing.T) {
	root := t.TempDir()
	wikiDir := filepath.Join(root, "wiki")
	srcDir := filepath.Join(root, "src")
	dbPath := filepath.Join(root, "cogvault.db")
	if err := os.MkdirAll(wikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		WikiDir:       wikiDir,
		DBPath:        dbPath,
		Sources:       []config.SourceDir{{Path: srcDir, Types: []string{"md"}}},
		Adapter:       "obsidian",
		MaxFileSizeMB: 1,
	}
	store := storage.NewFSStorage(wikiDir, cfg)
	idx, err := index.NewSQLiteIndex(wikiDir, dbPath, cfg)
	if err != nil {
		t.Fatalf("NewSQLiteIndex: %v", err)
	}
	t.Cleanup(func() { idx.Close() })

	m := okLLM()
	runner, err := New(cfg, store, idx, m, dbPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { runner.Close() })
	runner.settleWindow = 0

	if runner.maxFileSize != int64(1)<<20 {
		t.Fatalf("maxFileSize = %d, want %d (1MB from config)", runner.maxFileSize, int64(1)<<20)
	}

	if err := os.WriteFile(filepath.Join(srcDir, "small.md"), []byte("fits"), 0o644); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, (1<<20)+1)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(srcDir, "big.md"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	if rep.Skipped != 1 {
		t.Fatalf("skipped = %d, want 1", rep.Skipped)
	}
}

func TestRunLimitOne(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")
	h.write(t, "b.md", "two")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled", Limit: 1})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	if len(h.llm.requests) != 1 {
		t.Fatalf("llm called %d times, want 1", len(h.llm.requests))
	}
}

func TestRunDryRunWritesNothing(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")
	h.write(t, "b.md", "two")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled", DryRun: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 2 {
		t.Fatalf("digested = %d, want 2 (would-digest)", rep.Digested)
	}
	if len(h.llm.requests) != 0 {
		t.Fatal("llm invoked during dry run")
	}
	if ok, _ := h.store.Exists("sources/a.md"); ok {
		t.Fatal("dry run wrote a page")
	}
	var count int
	h.runner.ledger.db.QueryRow(`SELECT COUNT(1) FROM ingest_ledger`).Scan(&count)
	if count != 0 {
		t.Fatalf("dry run wrote %d ledger rows", count)
	}
}

func TestRunTransientErrorNoAttemptIncrement(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrTransient
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "a.md", "one")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Failed != 1 {
		t.Fatalf("failed = %d, want 1", rep.Failed)
	}
	row, found, _ := h.runner.ledger.lookup(src, contentHash([]byte("one")))
	if !found || row.status != "failed" || row.attempts != 0 {
		t.Fatalf("row = %+v, want failed attempts=0", row)
	}
}

func TestRunPermanentErrorExhausts(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, errPermanent
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "a.md", "one")
	hash := contentHash([]byte("one"))

	for i := 1; i <= 3; i++ {
		rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if rep.Failed != 1 {
			t.Fatalf("run %d failed = %d, want 1", i, rep.Failed)
		}
		row, _, _ := h.runner.ledger.lookup(src, hash)
		if row.attempts != i {
			t.Fatalf("run %d attempts = %d, want %d", i, row.attempts, i)
		}
	}

	// 4th run: attempts >= maxAttempts -> exhausted skip, no new llm call
	callsBefore := len(m.requests)
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("run 4: %v", err)
	}
	if rep.Skipped != 1 || rep.Failed != 0 {
		t.Fatalf("run 4 counts = %+v, want skipped=1 failed=0", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
	if len(m.requests) != callsBefore {
		t.Fatal("exhausted file was re-digested")
	}
	if len(rep.PerFile) != 1 || rep.PerFile[0].Action != actionExhausted {
		t.Fatalf("perfile = %+v, want exhausted", rep.PerFile)
	}
}

func TestRunClaudeCodeStdoutOverflowExhaustsPermanentAttempts(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "overflow.md", "unchanged source")
	hash := contentHash([]byte("unchanged source"))
	binPath, countFile, marker := setupOverflowClaudeCode(t)
	h.runner.llm = llm.NewClaudeCode(binPath, "")

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		removeOverflowMarker(t, marker, attempt)
		rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
		if err != nil {
			t.Fatalf("run %d: %v", attempt, err)
		}
		assertOverflowAttempt(t, h, rep, src, hash, overflowFiles{marker: marker, count: countFile}, attempt)
	}

	removeOverflowMarker(t, marker, 4)
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("run 4: %v", err)
	}
	if rep.Skipped != 1 || rep.Failed != 0 || len(rep.PerFile) != 1 || rep.PerFile[0].Action != actionExhausted {
		t.Fatalf("run 4 report = %+v, want exhausted skip", rep)
	}
	row, found, err := h.runner.ledger.lookup(src, hash)
	if err != nil || !found || row.attempts != maxAttempts {
		t.Fatalf("run 4 ledger row = %+v, found=%v err=%v; want attempts=%d", row, found, err, maxAttempts)
	}
	assertOverflowInvocationCount(t, countFile, maxAttempts, 4)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("run 4 fake CLI completion marker exists or unexpected stat error: %v", err)
	}
}

func setupOverflowClaudeCode(t *testing.T) (binPath, countFile, marker string) {
	t.Helper()
	// go test runs in the package directory, so this holds under -trimpath too.
	binPath, err := filepath.Abs(filepath.Join("..", "llm", "testdata", "bin", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	countFile = filepath.Join(t.TempDir(), "invocations")
	marker = filepath.Join(t.TempDir(), "complete")
	t.Setenv("CLAUDE_FAKE_MODE", "overflow_stdout")
	t.Setenv("CLAUDE_FAKE_COUNT_FILE", countFile)
	t.Setenv("CLAUDE_FAKE_MARKER_FILE", marker)
	return binPath, countFile, marker
}

func removeOverflowMarker(t *testing.T, marker string, run int) {
	t.Helper()
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("run %d remove completion marker: %v", run, err)
	}
}

// overflowFiles names the fake CLI's completion marker and invocation count file.
type overflowFiles struct{ marker, count string }

func assertOverflowAttempt(t *testing.T, h *harness, rep *Report, src, hash string, files overflowFiles, attempt int) {
	t.Helper()
	marker, countFile := files.marker, files.count
	if rep.Failed != 1 || len(rep.PerFile) != 1 || rep.PerFile[0].Action != actionFailed ||
		!strings.Contains(rep.PerFile[0].Error, "stdout exceeded") {
		t.Fatalf("run %d report = %+v, want permanent stdout-overflow failure", attempt, rep)
	}
	row, found, err := h.runner.ledger.lookup(src, hash)
	if err != nil || !found || row.status != "failed" || row.attempts != attempt {
		t.Fatalf("run %d ledger row = %+v, found=%v err=%v", attempt, row, found, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("run %d fake CLI did not reach completion marker: %v", attempt, err)
	}
	assertOverflowInvocationCount(t, countFile, attempt, attempt)
	if _, err := os.Stat(filepath.Join(h.wikiDir, "sources", "overflow.md")); !os.IsNotExist(err) {
		t.Fatalf("run %d wrote wiki page or unexpected stat error: %v", attempt, err)
	}
}

func assertOverflowInvocationCount(t *testing.T, countFile string, want, run int) {
	t.Helper()
	count, err := os.ReadFile(countFile)
	if err != nil || strings.Count(string(count), "x\n") != want {
		t.Fatalf("run %d invocations = %q, err=%v; want %d", run, count, err, want)
	}
}

func TestRunRefusedTerminalNoAttempt(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrRefused
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "a.md", "one")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Refused != 1 || rep.Failed != 0 {
		t.Fatalf("counts = %+v, want refused=1 failed=0", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
	row, found, _ := h.runner.ledger.lookup(src, contentHash([]byte("one")))
	if !found || row.status != "refused" || row.attempts != 0 {
		t.Fatalf("row = %+v, want refused attempts=0", row)
	}
	if len(rep.PerFile) != 1 || rep.PerFile[0].Action != actionRefused {
		t.Fatalf("perfile = %+v, want refused action", rep.PerFile)
	}
}

func TestRunRefusedSkippedWhenModelMatches(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrRefused
	}}
	h := newHarness(t, []string{"md"}, m)
	h.write(t, "a.md", "one")

	// First run with default model "" -> refused row llmModel="".
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	callsBefore := len(m.requests)

	// Second run, same model "" -> skip, no new llm call.
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(m.requests) != callsBefore {
		t.Fatal("refused file re-digested despite matching model")
	}
	if rep.Refused != 0 || rep.Skipped != 1 {
		t.Fatalf("counts = %+v, want refused=0 skipped=1", rep)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
}

func TestRunRefusedReattemptedOnModelChange(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrRefused
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "a.md", "one")

	// First run with default model "" -> refused row llmModel="".
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Switch to a passing digest on a new model.
	m.mu.Lock()
	m.fn = func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: validPage(req.PageSlug)}, nil
	}
	m.mu.Unlock()
	h.runner.cfg.LLM.Model = "opus"
	callsBefore := len(m.requests)

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(m.requests) == callsBefore {
		t.Fatal("refused file not re-attempted on model change")
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1 (re-attempt succeeded)", rep.Digested)
	}
	row, _, _ := h.runner.ledger.lookup(src, contentHash([]byte("one")))
	if row.status != "success" || row.llmModel != "opus" {
		t.Fatalf("row = %+v, want success llmModel=opus", row)
	}
}

func TestRunRefusedRowRecordsConfiguredModel(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrRefused
	}}
	h := newHarness(t, []string{"md"}, m)
	h.runner.cfg.LLM.Model = "opus"
	src := h.write(t, "a.md", "one")
	hash := contentHash([]byte("one"))

	// First run under "opus": the refusal upsert must thread the configured model
	// into the ledger row (attempts=0, terminal-under-same-model).
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep.Refused != 1 || rep.Failed != 0 {
		t.Fatalf("counts = %+v, want refused=1 failed=0", rep)
	}
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "refused" || row.attempts != 0 || row.llmModel != "opus" {
		t.Fatalf("row = %+v found=%v, want refused attempts=0 llmModel=opus", row, found)
	}

	// Second run, still under "opus": the stored model matches the configured
	// model, so the refused file is skipped before the LLM runs (no new calls).
	callsBefore := len(m.requests)
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(m.requests) != callsBefore {
		t.Fatal("refused file re-digested despite matching model")
	}
	if rep2.Refused != 0 || rep2.Skipped != 1 {
		t.Fatalf("counts = %+v, want refused=0 skipped=1", rep2)
	}
}

func TestRunSuccessNotReattemptedOnModelChange(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	callsBefore := len(h.llm.requests)

	h.runner.cfg.LLM.Model = "opus"
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep.Unchanged != 1 || rep.Digested != 0 {
		t.Fatalf("counts = %+v, want unchanged=1 digested=0", rep)
	}
	if len(h.llm.requests) != callsBefore {
		t.Fatal("success file re-digested on model change")
	}
}

func TestRunExhaustedReattemptedOnModelChange(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, errPermanent
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "a.md", "one")
	hash := contentHash([]byte("one"))

	for i := 0; i < 3; i++ {
		if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	row, _, _ := h.runner.ledger.lookup(src, hash)
	if row.attempts != 3 {
		t.Fatalf("attempts = %d, want 3", row.attempts)
	}

	// Same model -> exhausted skip, no new llm call.
	callsBefore := len(m.requests)
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("run 4: %v", err)
	}
	if len(m.requests) != callsBefore || rep.Skipped != 1 {
		t.Fatalf("run 4: calls changed or not skipped, rep=%+v", rep)
	}

	// Model change -> re-attempt.
	h.runner.cfg.LLM.Model = "opus"
	callsBefore = len(m.requests)
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("run 5: %v", err)
	}
	if len(m.requests) == callsBefore {
		t.Fatal("exhausted file not re-attempted on model change")
	}
	if rep2.Failed != 1 {
		t.Fatalf("run 5 failed = %d, want 1 (re-attempt failed permanent)", rep2.Failed)
	}
}

func TestRunUnparsableFrontmatterPermanentNoWrite(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "plain text, no frontmatter, no title"}, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "a.md", "one")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Failed != 1 || rep.Digested != 0 {
		t.Fatalf("counts = %+v, want failed=1 digested=0", rep)
	}
	row, _, _ := h.runner.ledger.lookup(src, contentHash([]byte("one")))
	if row.status != "failed" || row.attempts != 1 {
		t.Fatalf("row = %+v, want failed attempts=1 (permanent)", row)
	}
	// nothing written under the wiki root sources dir
	if entries, err := os.ReadDir(filepath.Join(h.wikiDir, "sources")); err == nil && len(entries) > 0 {
		t.Fatalf("wiki sources not empty: %v", entries)
	}
}

// rejectedReplyRun runs the real openai adapter and the real ingest against a
// reply that fails validation. prepare may set up the rejected-replies
// directory first. It returns the response body and the path the reply is
// saved to.
func rejectedReplyRun(t *testing.T, prepare func(dir, saved string)) (raw []byte, saved string) {
	return rejectedReplyRunNamed(t, "a.md", "preamble\n```yaml\ntitle missing\n```\n", prepare)
}

// rejectedReplyRunNamed is rejectedReplyRun with the source name and the
// model's message content chosen by the caller.
func rejectedReplyRunNamed(t *testing.T, sourceName, content string, prepare func(dir, saved string)) (raw []byte, saved string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": content}}}, "usage": map[string]int{"completion_tokens": 9}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	h := newHarnessWith(t, []string{"md"}, okLLM(), func(c *config.Config) { c.LLM.MaxInputChars = 100 })
	h.runner.llm = llm.NewOpenAI(srv.URL, "m", "")
	src := h.write(t, sourceName, "one")
	hash := contentHash([]byte("one"))
	pathID := fmt.Sprintf("%x", sha256.Sum256([]byte(src)))[:8]
	dir := filepath.Join(filepath.Dir(h.dbPath), "rejected-replies")
	saved = filepath.Join(dir, slugFor(src, hash)+"-"+hash[:12]+"-"+pathID+".raw")
	if prepare != nil {
		prepare(dir, saved)
	}
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Failed != 1 {
		t.Fatalf("counts = %+v, want failed=1", rep)
	}
	return raw, saved
}

func mustSaved(t *testing.T, saved string, raw []byte) {
	t.Helper()
	info, err := os.Lstat(saved)
	if err != nil {
		t.Fatalf("rejected reply not saved: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved mode = %v, want regular 0600", info.Mode())
	}
	if got, _ := os.ReadFile(saved); !bytes.Equal(got, raw) {
		t.Fatalf("saved = %q, want response body %q", got, raw)
	}
}

// A rejected reply is kept outside the wiki so a later look can tell why the
// model's output failed; the ledger keeps only the error text. The real openai
// adapter strips the fence and drops the HTTP envelope before validation, so
// the saved file must hold the response body byte-for-byte, not PageContent.
func TestRunValidationFailureSavesRawOpenAIReply(t *testing.T) {
	raw, saved := rejectedReplyRun(t, nil)
	mustSaved(t, saved, raw)
	if info, err := os.Stat(filepath.Dir(saved)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v err=%v, want 0700", info.Mode().Perm(), err)
	}
}

// slugFor caps a slug at 220 bytes, which makes a 246-byte final name; the
// temporary file must still fit the 255-byte file-name limit.
func TestRunRejectedReplySavedForLongestSlug(t *testing.T) {
	raw, saved := rejectedReplyRunNamed(t, strings.Repeat("a", 240)+".md", "preamble\n```yaml\ntitle missing\n```\n", nil)
	if n := len(filepath.Base(saved)); n != 246 {
		t.Fatalf("final name length = %d, want 246 (220-byte slug)", n)
	}
	mustSaved(t, saved, raw)
}

// A page that passes checkPage can still be rejected later for a malformed
// usage_terms record; that reply is kept too.
func TestRunRejectedReplySavedForMalformedUsageTerms(t *testing.T) {
	raw, saved := rejectedReplyRunNamed(t, "a.md", "---\ntitle: T\ntype: source\nusage_terms: unknown\n---\n\nbody\n", nil)
	mustSaved(t, saved, raw)
}

// A reply with no usable choice never reaches checkPage; the adapter returns
// its body with the error, and that reply is kept too.
func TestRunRejectedReplySavedForNoUsableChoice(t *testing.T) {
	raw, saved := rejectedReplyRunNamed(t, "a.md", "```\n```", nil)
	mustSaved(t, saved, raw)
}

func TestRunRejectedReplyReplacesSymlinkWithoutWritingThrough(t *testing.T) {
	victim := filepath.Join(t.TempDir(), "victim")
	raw, saved := rejectedReplyRun(t, func(dir, saved string) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, saved); err != nil {
			t.Fatal(err)
		}
	})
	mustSaved(t, saved, raw)
	if got, _ := os.ReadFile(victim); string(got) != "keep" {
		t.Fatalf("symlink target = %q, want unchanged", got)
	}
	if info, _ := os.Stat(victim); info.Mode().Perm() != 0o644 {
		t.Fatalf("symlink target mode = %v, want unchanged 0644", info.Mode().Perm())
	}
}

func TestRunRejectedReplyReplacesLooseFile(t *testing.T) {
	raw, saved := rejectedReplyRun(t, func(dir, saved string) {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(saved, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(saved, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	mustSaved(t, saved, raw)
}

func TestRunRejectedReplyRefusesLooseOrSymlinkedDir(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dir string) (checkEmpty string)
	}{
		{"group-readable dir", func(t *testing.T, dir string) string {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"symlinked dir", func(t *testing.T, dir string) string {
			// A private decoy, so only the symlink check can refuse it.
			other := t.TempDir()
			if err := os.Chmod(other, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, dir); err != nil {
				t.Fatal(err)
			}
			return other
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checkEmpty string
			rejectedReplyRun(t, func(dir, saved string) { checkEmpty = tc.prepare(t, dir) })
			if entries, err := os.ReadDir(checkEmpty); err != nil || len(entries) != 0 {
				t.Fatalf("entries = %v err=%v, want nothing written", entries, err)
			}
		})
	}
}

// SPEC §10.1 keeps rejected replies out of the wiki. A path check cannot see a
// symlink, so the save must refuse a destination that resolves into the wiki,
// and create nothing there.
func TestWritePrivateFileRefusesDestinationInsideWiki(t *testing.T) {
	private := func(t *testing.T, p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("state parent is an alias into the wiki", func(t *testing.T) {
		root := t.TempDir()
		wiki := filepath.Join(root, "wiki")
		private(t, filepath.Join(wiki, "state"))
		alias := filepath.Join(root, "state-alias")
		if err := os.Symlink(filepath.Join(wiki, "state"), alias); err != nil {
			t.Fatal(err)
		}
		err := writePrivateFile(filepath.Join(alias, "rejected-replies"), "r.raw", []byte("x"), wiki)
		if err == nil || !strings.Contains(err.Error(), "inside") {
			t.Fatalf("err = %v, want refusal", err)
		}
		if entries, _ := os.ReadDir(filepath.Join(wiki, "state")); len(entries) != 0 {
			t.Fatalf("wiki gained %v, want nothing created", entries)
		}
	})
	t.Run("wiki is an alias to rejected-replies", func(t *testing.T) {
		root := t.TempDir()
		rejected := filepath.Join(root, "state", "rejected-replies")
		private(t, rejected)
		wikiAlias := filepath.Join(root, "wiki")
		if err := os.Symlink(rejected, wikiAlias); err != nil {
			t.Fatal(err)
		}
		err := writePrivateFile(rejected, "r.raw", []byte("x"), wikiAlias)
		if err == nil || !strings.Contains(err.Error(), "inside") {
			t.Fatalf("err = %v, want refusal", err)
		}
		if entries, _ := os.ReadDir(rejected); len(entries) != 0 {
			t.Fatalf("rejected-replies gained %v, want nothing written", entries)
		}
	})
	t.Run("unrelated wiki still saves", func(t *testing.T) {
		root := t.TempDir()
		private(t, filepath.Join(root, "state"))
		private(t, filepath.Join(root, "wiki"))
		dir := filepath.Join(root, "state", "rejected-replies")
		if err := writePrivateFile(dir, "r.raw", []byte("x"), filepath.Join(root, "wiki")); err != nil {
			t.Fatal(err)
		}
		mustSaved(t, filepath.Join(dir, "r.raw"), []byte("x"))
	})
}

func TestRunValidPageSavesNoRejectedReply(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.dbPath), "rejected-replies")); !os.IsNotExist(err) {
		t.Fatalf("rejected-replies exists after a valid page: err=%v", err)
	}
}

func TestRunMissingFrontmatterTitlePermanent(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "---\ntype: source\n---\n\nbody\n"}, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	h.write(t, "a.md", "one")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Failed != 1 {
		t.Fatalf("failed = %d, want 1 (missing title)", rep.Failed)
	}
}

func TestRunAlreadyRunningLock(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")

	lockPath := filepath.Join(filepath.Dir(h.dbPath), "ingest.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("test-side flock: %v", err)
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN)

	_, err = h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != ErrAlreadyRunning {
		t.Fatalf("err = %v, want ErrAlreadyRunning", err)
	}
}

// failWriteStorage wraps a Storage and forces Write to fail, exercising the
// infrastructure-failure class (attempts must not be consumed).
type failWriteStorage struct {
	storage.Storage
	err error
}

func (f failWriteStorage) Write(string, []byte) error { return f.err }

func TestRunInfraWriteFailureSparesAttempts(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	writeErr := errors.New("disk full")
	h.runner.store = failWriteStorage{Storage: h.store, err: writeErr}
	src := h.write(t, "a.md", "one")
	hash := contentHash([]byte("one"))

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Failed != 1 || rep.Digested != 0 {
		t.Fatalf("counts = %+v, want failed=1 digested=0", rep)
	}
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "failed" || row.attempts != 0 {
		t.Fatalf("row = %+v found=%v, want failed attempts=0 (infra failure spares attempts)", row, found)
	}
	if !strings.Contains(row.lastError, "write:") {
		t.Fatalf("lastError = %q, want write: prefix", row.lastError)
	}

	// Repair the store: the file must retry (attempts were not consumed) and succeed.
	h.runner.store = h.store
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if rep2.Digested != 1 {
		t.Fatalf("second run digested = %d, want 1 (file retried after infra failure)", rep2.Digested)
	}
	row2, _, _ := h.runner.ledger.lookup(src, hash)
	if row2.status != "success" {
		t.Fatalf("row after repair = %+v, want success", row2)
	}
}

func TestRunCancelAfterFirstFile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		calls++
		res := &llm.DigestResult{PageContent: validPage(req.PageSlug)}
		if calls == 1 {
			cancel() // cancel the shared ctx after completing the first file's digest
		}
		return res, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	// sorted by absPath: a-first before b-second
	a := h.write(t, "a-first.md", "content one")
	b := h.write(t, "b-second.md", "content two")

	rep, err := h.runner.Run(ctx, RunOptions{Origin: "scheduled"})
	if err == nil {
		t.Fatal("expected wrapped context error after mid-run cancel")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want wrapped context.Canceled", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("Digested = %d, want 1 (only first file digested)", rep.Digested)
	}
	if calls != 1 {
		t.Fatalf("llm calls = %d, want 1 (second file never digested)", calls)
	}

	// First file: success ledger row.
	rowA, foundA, _ := h.runner.ledger.lookup(a, contentHash([]byte("content one")))
	if !foundA || rowA.status != "success" {
		t.Fatalf("first file row = %+v found=%v, want success", rowA, foundA)
	}
	// Second file: no ledger row at all.
	if _, foundB, _ := h.runner.ledger.lookup(b, contentHash([]byte("content two"))); foundB {
		t.Fatal("second file must have no ledger row")
	}

	// Lock released on abort: a subsequent Run acquires cleanly and finishes the backlog.
	m.mu.Lock()
	m.fn = func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: validPage(req.PageSlug)}, nil
	}
	m.mu.Unlock()
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("subsequent Run: %v (lock not released on abort?)", err)
	}
	if rep2.Digested != 1 || rep2.Unchanged != 1 {
		t.Fatalf("second run counts = %+v, want digested=1 unchanged=1", rep2)
	}
}

func TestRunContextCanceled(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep, err := h.runner.Run(ctx, RunOptions{Origin: "scheduled"})
	if err == nil {
		t.Fatal("expected error on canceled context")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if rep == nil {
		t.Fatal("partial report should be non-nil")
	}
	if len(h.llm.requests) != 0 {
		t.Fatal("digest attempted after cancel")
	}
}

func TestRunContextCanceledWithoutOrphanCandidates(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	logFixture(t, h, "boundary_sentinel="+h.srcDir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rep, err := h.runner.Run(ctx, RunOptions{Origin: "scheduled"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if rep == nil {
		t.Fatal("report should be non-nil")
	}
}

func TestRunReturnsSweepLedgerQueryFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "known.md", "known content")
	h.write(t, "pending.md", "pending content")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "known.md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	knownResults, err := h.idx.Search("known", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(knownResults) == 0 {
		t.Fatal("expected known page in index before failure")
	}
	callsBefore := len(h.llm.requests)
	beforeWiki := snapshotPaths(t, h.wikiDir)
	beforeRows := ledgerCount(t, h.runner.ledger)
	if err := h.runner.ledger.close(); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "ingest.ledger.successRows") {
		t.Fatalf("err = %v, want successRows cause", err)
	}
	if rep == nil {
		t.Fatal("report = nil, want partial report")
	}
	if len(rep.PerFile) != 0 {
		t.Fatalf("per-file = %+v, want empty", rep.PerFile)
	}
	if rep.Digested != 0 || rep.Failed != 0 || rep.Archived != 0 || rep.SourceErrors != 0 || rep.Unchanged != 0 || rep.Skipped != 0 || rep.Deferred != 0 || rep.Refused != 0 {
		t.Fatalf("report = %+v, want empty counts", rep)
	}
	if len(h.llm.requests) != callsBefore {
		t.Fatalf("llm calls = %d, want %d total (no extra calls after forced failure)", len(h.llm.requests), callsBefore)
	}
	afterWiki := snapshotPaths(t, h.wikiDir)
	if !reflect.DeepEqual(beforeWiki, afterWiki) {
		t.Fatalf("wiki changed across forced failure: before=%v after=%v", beforeWiki, afterWiki)
	}
	knownResultsAfter, err := h.idx.Search("known", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(knownResultsAfter) != len(knownResults) {
		t.Fatalf("index changed across forced failure: before=%d after=%d", len(knownResults), len(knownResultsAfter))
	}
	if count := ledgerCountClosedOK(t, h.dbPath); count != beforeRows {
		t.Fatalf("ledger rows changed across forced failure: before=%d after=%d", beforeRows, count)
	}
	row, found, err := lookupWithFreshLedger(h.dbPath, src, contentHash([]byte("known content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("row after forced failure: found=%v row=%+v, want preserved success", found, row)
	}
}

func TestRunRetriesAfterSweepLedgerQueryFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "retry.md", "retry content")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "retry.md"))

	if err := h.runner.ledger.close(); err != nil {
		t.Fatal(err)
	}
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err == nil {
		t.Fatal("expected first-run error")
	}
	if rep == nil || len(rep.PerFile) != 0 {
		t.Fatalf("rep = %+v, want empty partial report", rep)
	}

	reopened, err := openLedger(h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h.runner.ledger = reopened

	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("recovery run: %v", err)
	}
	if rep2.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep2.Digested)
	}
	if len(h.llm.requests) != 1 {
		t.Fatalf("llm calls = %d, want 1 after recovery rerun", len(h.llm.requests))
	}
	if ok, _ := h.store.Exists("sources/retry.md"); !ok {
		t.Fatal("recovery run should reacquire lock and write the page")
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("retry content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("row after recovery: found=%v row=%+v, want success", found, row)
	}
}

func TestRunScheduledReturnsSweepLedgerQueryFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "known.md", "known content")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.srcDir, "known.md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.ledger.close(); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "ingest.ledger.successRows") {
		t.Fatalf("err = %v, want successRows cause", err)
	}
	if rep == nil || len(rep.PerFile) != 0 {
		t.Fatalf("rep = %+v, want empty partial report", rep)
	}
	if len(h.llm.requests) != 1 {
		t.Fatalf("llm calls = %d, want unchanged pre-failure count", len(h.llm.requests))
	}
}

func TestRunSourceDirReadError(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "note.md", "content")

	// Prepend a nonexistent source dir; the valid one must still process and the
	// read failure must surface in the report while the run exits without error.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	_, wantReadErr := os.ReadDir(missing)
	if wantReadErr == nil {
		t.Fatal("ReadDir missing source: got nil error")
	}
	h.runner.cfg.Sources = append([]config.SourceDir{{Path: missing, Types: []string{"md"}}}, h.runner.cfg.Sources...)

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.SourceErrors != 1 {
		t.Fatalf("SourceErrors = %d, want 1", rep.SourceErrors)
	}
	if rep.Digested != 1 {
		t.Fatalf("Digested = %d, want 1 (other sources must still process)", rep.Digested)
	}
	var found bool
	for _, f := range rep.PerFile {
		if f.Action == actionSourceError && f.Path == missing {
			if f.Error != wantReadErr.Error() {
				t.Fatalf("source error = %q, want %q", f.Error, wantReadErr.Error())
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("no source-error entry for %s in %+v", missing, rep.PerFile)
	}
}

func TestRunSourcePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode bits")
	}

	const permissionDiagnostic = "permission denied: cannot read source"
	permissionError := permissionDiagnostic
	if runtime.GOOS == "darwin" {
		permissionError += `; macOS consent required, see README "Schedule zero-touch ingest"`
	}

	tests := []struct {
		name             string
		prepare          func(t *testing.T, h *harness) string
		wantAction       string
		wantSourceErrors int
		wantEntries      int
	}{
		{
			name: "dir",
			prepare: func(t *testing.T, h *harness) string {
				h.write(t, "note.md", "content")
				if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
					t.Fatalf("first Run: %v", err)
				}
				if err := os.Chmod(h.srcDir, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(h.srcDir, 0o755) })
				return h.srcDir
			},
			wantAction:       actionSourceError,
			wantSourceErrors: 2,
			wantEntries:      2,
		},
		{
			name: "dir-unswept",
			prepare: func(t *testing.T, h *harness) string {
				if err := os.Chmod(h.srcDir, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(h.srcDir, 0o755) })
				return h.srcDir
			},
			wantAction:       actionSourceError,
			wantSourceErrors: 1,
			wantEntries:      1,
		},
		{
			name: "file",
			prepare: func(t *testing.T, h *harness) string {
				path := h.write(t, "note.md", "content")
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
				return path
			},
			wantAction:       actionSkipped,
			wantSourceErrors: 0,
			wantEntries:      1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, []string{"md"}, okLLM())
			path := tt.prepare(t, h)

			rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if rep.SourceErrors != tt.wantSourceErrors {
				t.Fatalf("SourceErrors = %d, want %d", rep.SourceErrors, tt.wantSourceErrors)
			}

			var entries []FileResult
			for _, result := range rep.PerFile {
				if result.Path == path && result.Action == tt.wantAction {
					entries = append(entries, result)
				}
			}
			if len(entries) != tt.wantEntries {
				t.Fatalf("entries = %+v, want %d %s entries for %s", entries, tt.wantEntries, tt.wantAction, path)
			}
			wantError := permissionError
			if tt.wantAction == actionSkipped {
				wantError = "read: " + wantError
			}
			for _, entry := range entries {
				if entry.Error != wantError {
					t.Fatalf("error = %q, want %q", entry.Error, wantError)
				}
			}
		})
	}
}

func TestSourceErrorTextPermissionDenied(t *testing.T) {
	want := "permission denied: cannot read source"
	if runtime.GOOS == "darwin" {
		want += `; macOS consent required, see README "Schedule zero-touch ingest"`
	}
	if got := sourceErrorText(fs.ErrPermission); got != want {
		t.Fatalf("sourceErrorText(fs.ErrPermission) = %q, want %q", got, want)
	}
}

func TestSweepOrphansSourceDeleted(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "still here")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.srcDir, "survivor.md"))

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if rep.Digested != 2 {
		t.Fatalf("digested = %d, want 2", rep.Digested)
	}

	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if rep2.Archived != 1 {
		t.Fatalf("archived = %d, want 1", rep2.Archived)
	}

	if ok, _ := h.store.Exists("sources/victim.md"); ok {
		t.Fatal("original page should be gone")
	}

	hash := contentHash([]byte("content"))
	archivePath := "sources/_archived/victim-" + hash[:8] + ".md"
	if ok, err := h.store.Exists(archivePath); err != nil || !ok {
		t.Fatalf("archive exists=%v err=%v, want true nil", ok, err)
	}
	archivedBody, err := h.store.Read(archivePath)
	if err != nil {
		t.Fatalf("Read(%q): %v", archivePath, err)
	}
	if !strings.Contains(string(archivedBody), "title: victim") {
		t.Fatalf("archive body missing victim title: %q", string(archivedBody))
	}
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "superseded" {
		t.Fatalf("ledger: found=%v status=%v, want superseded", found, row.status)
	}
}

func TestSweepOrphansAllPresent(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "keep.md", "content")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
}

func TestSweepOrphansDryRun(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "dry.md", "content")
	h.write(t, "survivor.md", "still here")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{DryRun: true, Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1", rep.Archived)
	}

	found := false
	for _, f := range rep.PerFile {
		if f.Action == actionWouldArchive {
			found = true
		}
	}
	if !found {
		t.Fatal("expected would-archive action in report")
	}

	if ok, _ := h.store.Exists("sources/dry.md"); !ok {
		t.Fatal("dry-run should not move the page")
	}
	if ok, _ := h.store.Exists("sources/_archived/dry-" + contentHash([]byte("content"))[:8] + ".md"); ok {
		t.Fatal("dry-run should not create an archive destination")
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v status=%v, want success", found, row.status)
	}
}

func TestSweepOrphansSourceDirMissing(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "orphan.md", "content")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(h.srcDir); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0 (dir missing = skip)", rep.Archived)
	}
}

func TestSweepOrphansWikiPageAlreadyGone(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "gone.md", "content")
	h.write(t, "survivor.md", "still here")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "_archived", "gone-"+contentHash([]byte("content"))[:8]+".md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	livePath := filepath.Join(h.wikiDir, "sources", "gone.md")
	archivePath := filepath.Join(h.wikiDir, "sources", "_archived", "gone-"+contentHash([]byte("content"))[:8]+".md")
	archivedBody, err := os.ReadFile(livePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, archivedBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(livePath); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1 (ledger still updated)", rep.Archived)
	}

	hash := contentHash([]byte("content"))
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "superseded" {
		t.Fatalf("ledger: found=%v status=%v, want superseded", found, row.status)
	}
	archivedBodyAfter, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(archivedBodyAfter) != string(archivedBody) {
		t.Fatalf("archive bytes changed across rerun")
	}
}

func TestSweepOrphansSearchExclusion(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.runner.cfg.Exclude = []string{"sources/_archived"}
	src := h.write(t, "searchme.md", "unique-search-term-xyz")
	h.write(t, "survivor.md", "still here")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}

	results, err := h.idx.Search("searchme", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected search hit before archive")
	}

	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}

	adpt := &markdown.MarkdownAdapter{}
	sqlIdx := h.idx.(*index.SQLiteIndex)
	if _, _, _, err := sqlIdx.CheckConsistency(h.store, adpt, true); err != nil {
		t.Fatalf("CheckConsistency: %v", err)
	}

	results, err = h.idx.Search("searchme", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Fatalf("expected 0 search results after archive, got %d", len(results))
	}
}

func TestSweepOrphansSkipsWhenNoSurvivorRemains(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	first := h.write(t, "first.md", "one")
	second := h.write(t, "second.md", "two")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	for _, page := range []string{"sources/first.md", "sources/second.md"} {
		if ok, _ := h.store.Exists(page); !ok {
			t.Fatalf("%s missing; ambiguous no-survivor state must keep pages live", page)
		}
	}
}

func TestSweepOrphansSkipsWhenSeveralRowsAreMissing(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	survivor := h.write(t, "survivor.md", "keep")
	missingOne := h.write(t, "missing-one.md", "one")
	missingTwo := h.write(t, "missing-two.md", "two")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{missingOne, missingTwo} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	if _, err := os.Stat(survivor); err != nil {
		t.Fatalf("survivor stat: %v", err)
	}
	for _, page := range []string{"sources/missing-one.md", "sources/missing-two.md"} {
		if ok, _ := h.store.Exists(page); !ok {
			t.Fatalf("%s missing; multi-missing state must keep pages live", page)
		}
	}
}

func TestSweepOrphansRestoredBeforeMoveCancelsArchive(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	defaultReadDir := os.ReadDir
	var calls int
	h.runner.readDir = func(path string) ([]os.DirEntry, error) {
		calls++
		entries, err := defaultReadDir(path)
		if err != nil {
			return nil, err
		}
		if calls == 1 {
			return entries, nil
		}
		if err := os.WriteFile(src, []byte("content"), 0o644); err != nil {
			t.Fatalf("restore source: %v", err)
		}
		return defaultReadDir(path)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	if ok, _ := h.store.Exists("sources/victim.md"); !ok {
		t.Fatal("restored source must cancel archive move")
	}
	hash := contentHash([]byte("content"))
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v status=%v, want success", found, row.status)
	}
}

func TestSweepOrphansReadFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("snapshot read failed")
	h.runner.readDir = func(string) ([]os.DirEntry, error) {
		return nil, wantErr
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep == nil {
		t.Fatal("report = nil, want partial report")
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	foundReport := false
	for _, file := range rep.PerFile {
		if file.Action == actionSourceError && file.Path == h.srcDir && strings.Contains(file.Error, wantErr.Error()) {
			foundReport = true
			break
		}
	}
	if !foundReport {
		t.Fatalf("missing source-error report entry for snapshot failure: %+v", rep.PerFile)
	}
	if ok, _ := h.store.Exists("sources/victim.md"); !ok {
		t.Fatal("read failure must preserve live page")
	}
	hash := contentHash([]byte("content"))
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v status=%v, want success", found, row.status)
	}
}

func TestSweepOrphansMoveFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "victim.md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	h.runner.cfg.ExcludeRead = []string{"sources/_archived"}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	if ok, _ := h.store.Exists("sources/victim.md"); !ok {
		t.Fatal("move failure must preserve live page")
	}
	hash := contentHash([]byte("content"))
	row, found, _ := h.runner.ledger.lookup(src, hash)
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v status=%v, want success", found, row.status)
	}
}

func TestSweepOrphansLedgerSupersedeFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "victim.md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := installSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	archivePath := "sources/_archived/victim-" + contentHash([]byte("content"))[:8] + ".md"
	if ok, _ := h.store.Exists(archivePath); !ok {
		t.Fatalf("expected archived page at %s", archivePath)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v status=%v, want success", found, row.status)
	}
}

func TestSweepOrphansLedgerFailureMissingSourceRerun(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "_archived", "victim-"+contentHash([]byte("content"))[:8]+".md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := installSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := dropSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1", rep.Archived)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "superseded" {
		t.Fatalf("ledger: found=%v status=%v, want superseded", found, row.status)
	}
}

func TestSweepOrphansLedgerFailureRestoredSource(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := installSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := dropSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	if ok, _ := h.store.Exists("sources/victim.md"); !ok {
		t.Fatal("restored source should rebuild live page")
	}
	after, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("source mtime changed during recovery: before=%v after=%v", before.ModTime(), after.ModTime())
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" || row.wikiPage != "sources/victim.md" {
		t.Fatalf("ledger: found=%v row=%+v, want success bound to sources/victim.md", found, row)
	}
}

func TestSweepOrphansLedgerFailureScheduledRecovery(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := installSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatal(err)
	}
	if err := dropSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" || row.runOrigin != "scheduled" {
		t.Fatalf("ledger: found=%v row=%+v, want scheduled success", found, row)
	}
}

func TestSweepOrphansScheduled(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.srcDir, "survivor.md"))

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1", rep.Archived)
	}
}

func TestSweepOrphansCancellationBetweenCandidates(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	srcDir2 := filepath.Join(filepath.Dir(h.srcDir), "src2")
	if err := os.MkdirAll(srcDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	h.runner.cfg.Sources = []config.SourceDir{
		{Path: h.srcDir, Types: []string{"md"}},
		{Path: srcDir2, Types: []string{"md"}},
	}
	logFixture(t, h, "boundary_sentinel="+filepath.Join(h.wikiDir, "sources", "second-missing.md"))

	firstMissing := h.write(t, "first-missing.md", "one")
	h.write(t, "first-survivor.md", "keep one")
	secondMissing := h.writeInDir(t, srcDir2, "second-missing.md", "two")
	h.writeInDir(t, srcDir2, "second-survivor.md", "keep two")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{firstMissing, secondMissing} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defaultReadDir := os.ReadDir
	var calls atomic.Int32
	h.runner.readDir = func(path string) ([]os.DirEntry, error) {
		n := calls.Add(1)
		entries, err := defaultReadDir(path)
		if err != nil {
			return nil, err
		}
		if n == 3 {
			cancel()
		}
		return entries, nil
	}

	rep, err := h.runner.Run(ctx, RunOptions{Origin: "interactive"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if rep == nil {
		t.Fatal("report = nil, want partial report")
	}
	firstHash := contentHash([]byte("one"))
	firstRow, found, _ := h.runner.ledger.lookup(firstMissing, firstHash)
	if !found || firstRow.status != "superseded" {
		t.Fatalf("first row: found=%v status=%v, want superseded", found, firstRow.status)
	}
	secondHash := contentHash([]byte("two"))
	secondRow, found, _ := h.runner.ledger.lookup(secondMissing, secondHash)
	if !found || secondRow.status != "success" {
		t.Fatalf("second row: found=%v status=%v, want success", found, secondRow.status)
	}
	if ok, _ := h.store.Exists("sources/second-missing.md"); !ok {
		t.Fatal("second candidate page must remain live after cancellation")
	}
}

func TestSweepOrphansCanceledAfterFinalRecheck(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defaultReadDir := os.ReadDir
	var calls int
	h.runner.readDir = func(path string) ([]os.DirEntry, error) {
		calls++
		entries, err := defaultReadDir(path)
		if err != nil {
			return nil, err
		}
		if calls == 2 {
			cancel()
		}
		return entries, nil
	}

	rep, err := h.runner.Run(ctx, RunOptions{Origin: "interactive"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if rep == nil {
		t.Fatal("report = nil, want partial report")
	}
	if rep.Archived != 0 {
		t.Fatalf("archived = %d, want 0", rep.Archived)
	}
	if ok, _ := h.store.Exists("sources/victim.md"); !ok {
		t.Fatal("cancellation after final recheck must preserve live page")
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v row=%+v, want preserved success row", found, row)
	}
}

func TestSweepOrphansArchivesTwoSameBasenameVersionsSeparately(t *testing.T) {
	m := &mockLLM{fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		body, err := os.ReadFile(req.SourcePath)
		if err != nil {
			return nil, err
		}
		label := strings.TrimSpace(string(body))
		return &llm.DigestResult{PageContent: "---\ntitle: " + label + "\ntype: source\n---\n\nbody " + label + "\n"}, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "victim.md", "v1")
	h.write(t, "survivor.md", "keep")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := installSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := dropSupersedeAbortTrigger(h.runner.ledger); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1", rep.Archived)
	}
	hash1 := contentHash([]byte("v1"))
	hash2 := contentHash([]byte("v2"))
	archive1 := "sources/_archived/victim-" + hash1[:8] + ".md"
	archive2 := "sources/_archived/victim-" + hash2[:8] + ".md"
	if archive1 == archive2 {
		t.Fatal("archive paths should differ by content hash")
	}
	body1, err := h.store.Read(archive1)
	if err != nil {
		t.Fatalf("Read(%q): %v", archive1, err)
	}
	body2, err := h.store.Read(archive2)
	if err != nil {
		t.Fatalf("Read(%q): %v", archive2, err)
	}
	if string(body1) == string(body2) {
		t.Fatalf("archived bodies should differ between versions")
	}
	if !strings.Contains(string(body1), "title: v1") || !strings.Contains(string(body2), "title: v2") {
		t.Fatalf("unexpected archived bodies: body1=%q body2=%q", string(body1), string(body2))
	}
	row1, found, err := h.runner.ledger.lookup(src, hash1)
	if err != nil {
		t.Fatal(err)
	}
	if !found || row1.status != "superseded" {
		t.Fatalf("row1: found=%v row=%+v, want superseded", found, row1)
	}
	row2, found, err := h.runner.ledger.lookup(src, hash2)
	if err != nil {
		t.Fatal(err)
	}
	if !found || row2.status != "superseded" {
		t.Fatalf("row2: found=%v row=%+v, want superseded", found, row2)
	}
}

func TestSweepOrphansExactSnapshotUsesTrackedPaths(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "victim.md", "content")
	h.write(t, "survivor.md", "keep")

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.srcDir, "victim-copy.md"), []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}

	defaultReadDir := os.ReadDir
	var snapshots [][]string
	h.runner.readDir = func(path string) ([]os.DirEntry, error) {
		entries, err := defaultReadDir(path)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		snapshots = append(snapshots, names)
		return entries, nil
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Archived != 1 {
		t.Fatalf("archived = %d, want 1", rep.Archived)
	}
	if len(snapshots) < 2 || !reflect.DeepEqual(snapshots[0], snapshots[1]) {
		t.Fatalf("snapshots = %#v, want identical pre-move recheck", snapshots)
	}
}

func TestRunRebuildsMissingSuccessPage(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.wikiDir, "sources", "missing-page.md")); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Digested != 1 || rep.Unchanged != 0 {
		t.Fatalf("counts = %+v, want digested=1 unchanged=0", rep)
	}
	if ok, _ := h.store.Exists("sources/missing-page.md"); !ok {
		t.Fatal("missing success page should be rebuilt")
	}
	if meta, err := h.idx.GetMeta("sources/missing-page.md"); err != nil || meta == nil {
		t.Fatalf("index meta: %v", err)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" || row.wikiPage != "sources/missing-page.md" {
		t.Fatalf("ledger: found=%v row=%+v, want rebuilt success row", found, row)
	}
}

func TestRunMissingSuccessPageDigestFailure(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.wikiDir, "sources", "missing-page.md")); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.fn = func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrTransient
	}
	m.mu.Unlock()

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Unchanged != 0 || rep.Failed != 1 {
		t.Fatalf("counts = %+v, want unchanged=0 failed=1", rep)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "failed" || row.attempts != 0 {
		t.Fatalf("ledger: found=%v row=%+v, want retryable failed row", found, row)
	}
}

func TestRunMissingSuccessPageRetry(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.wikiDir, "sources", "missing-page.md")); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.fn = func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrTransient
	}
	m.mu.Unlock()
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.fn = func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: validPage(req.PageSlug)}, nil
	}
	m.mu.Unlock()

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	if ok, _ := h.store.Exists("sources/missing-page.md"); !ok {
		t.Fatal("retry should rebuild live page")
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v row=%+v, want success", found, row)
	}
}

func TestRunMissingSuccessPageWriteFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.wikiDir, "sources", "missing-page.md")); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("disk full")
	h.runner.store = failWriteStorage{Storage: h.store, err: writeErr}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || rep.Unchanged != 0 {
		t.Fatalf("counts = %+v, want failed=1 unchanged=0", rep)
	}
	if ok, _ := h.store.Exists("sources/missing-page.md"); ok {
		t.Fatal("write failure should not leave a partial page")
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "failed" {
		t.Fatalf("ledger: found=%v row=%+v, want failed", found, row)
	}

	h.runner.store = h.store
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Digested != 1 {
		t.Fatalf("retry digested = %d, want 1", rep2.Digested)
	}
}

func TestRunMissingSuccessPageScheduled(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.wikiDir, "sources", "missing-page.md")); err != nil {
		t.Fatal(err)
	}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" || row.runOrigin != "scheduled" {
		t.Fatalf("ledger: found=%v row=%+v, want scheduled success", found, row)
	}
}

func TestRunMissingSuccessPageCanceled(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.wikiDir, "sources", "missing-page.md")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rep, err := h.runner.Run(ctx, RunOptions{Origin: "interactive"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if rep == nil {
		t.Fatal("report = nil, want partial report")
	}
	if ok, _ := h.store.Exists("sources/missing-page.md"); ok {
		t.Fatal("cancellation should prevent a rebuilt page")
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v row=%+v, want original success row", found, row)
	}
}

func TestRunMissingSuccessPageStatPermissionFailure(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	h.runner.cfg.ExcludeRead = []string{"sources"}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || rep.Unchanged != 0 {
		t.Fatalf("counts = %+v, want failed=1 unchanged=0", rep)
	}
	foundFailed := false
	for _, file := range rep.PerFile {
		if file.Action == actionFailed && file.Path == src && strings.Contains(file.Error, "stat wiki page:") {
			foundFailed = true
			break
		}
	}
	if !foundFailed {
		t.Fatalf("missing stat failure entry: %+v", rep.PerFile)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v row=%+v, want preserved success row", found, row)
	}
}

func TestRunMissingSuccessPageStatErrorPreservesSuccessRow(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	src := h.write(t, "missing-page.md", "content")
	logFixture(t, h, "boundary_sentinel="+src)

	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"}); err != nil {
		t.Fatal(err)
	}
	h.runner.store = failStatStorage{Storage: h.store, target: "sources/missing-page.md", err: errors.New("stat exploded")}

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "interactive"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 1 || rep.Unchanged != 0 {
		t.Fatalf("counts = %+v, want failed=1 unchanged=0", rep)
	}
	foundFailed := false
	for _, file := range rep.PerFile {
		if file.Action == actionFailed && file.Path == src && strings.Contains(file.Error, "stat wiki page: stat exploded") {
			foundFailed = true
			break
		}
	}
	if !foundFailed {
		t.Fatalf("missing explicit stat failure entry: %+v", rep.PerFile)
	}
	row, found, err := h.runner.ledger.lookup(src, contentHash([]byte("content")))
	if err != nil {
		t.Fatal(err)
	}
	if !found || row.status != "success" {
		t.Fatalf("ledger: found=%v row=%+v, want preserved success row", found, row)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func snapshotPaths(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, rel)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return paths
}

func ledgerCount(t *testing.T, l *ledger) int {
	t.Helper()
	var count int
	if err := l.db.QueryRow(`SELECT COUNT(1) FROM ingest_ledger`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func ledgerCountClosedOK(t *testing.T, dbPath string) int {
	t.Helper()
	l, err := openLedger(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer l.close()
	return ledgerCount(t, l)
}

func lookupWithFreshLedger(dbPath, sourcePath, hash string) (*ledgerRow, bool, error) {
	l, err := openLedger(dbPath)
	if err != nil {
		return nil, false, err
	}
	defer l.close()
	return l.lookup(sourcePath, hash)
}

func installSupersedeAbortTrigger(l *ledger) error {
	_, err := l.db.Exec(`CREATE TRIGGER reject_superseded BEFORE INSERT ON ingest_ledger
FOR EACH ROW WHEN NEW.status = 'superseded'
BEGIN
	SELECT RAISE(ABORT, 'reject superseded');
END;`)
	return err
}

func dropSupersedeAbortTrigger(l *ledger) error {
	_, err := l.db.Exec(`DROP TRIGGER IF EXISTS reject_superseded`)
	return err
}

type failStatStorage struct {
	storage.Storage
	target string
	err    error
}

func (f failStatStorage) Stat(path string) (int64, time.Time, error) {
	if path == f.target {
		return 0, time.Time{}, f.err
	}
	return f.Storage.Stat(path)
}

func TestSumCheckUnit(t *testing.T) {
	t.Run("balanced", func(t *testing.T) {
		r := &Report{Scanned: 5, Digested: 2, Failed: 1, Skipped: 1, Unchanged: 1}
		if err := r.SumCheck(); err != nil {
			t.Fatalf("SumCheck: %v", err)
		}
	})
	t.Run("with not-examined", func(t *testing.T) {
		r := &Report{Scanned: 5, Digested: 1, NotExamined: 4}
		if err := r.SumCheck(); err != nil {
			t.Fatalf("SumCheck: %v", err)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		r := &Report{Scanned: 5, Digested: 2}
		if err := r.SumCheck(); err == nil {
			t.Fatal("SumCheck should fail on mismatch")
		}
	})
	t.Run("archived excluded", func(t *testing.T) {
		r := &Report{Scanned: 2, Digested: 2, Archived: 3}
		if err := r.SumCheck(); err != nil {
			t.Fatalf("SumCheck should ignore Archived: %v", err)
		}
	})
	t.Run("source-errors excluded", func(t *testing.T) {
		r := &Report{Scanned: 2, Digested: 2, SourceErrors: 1}
		if err := r.SumCheck(); err != nil {
			t.Fatalf("SumCheck should ignore SourceErrors: %v", err)
		}
	})
	t.Run("zero scanned zero sum", func(t *testing.T) {
		r := &Report{}
		if err := r.SumCheck(); err != nil {
			t.Fatalf("SumCheck: %v", err)
		}
	})
	t.Run("all refused", func(t *testing.T) {
		r := &Report{Scanned: 3, Refused: 3}
		if err := r.SumCheck(); err != nil {
			t.Fatalf("SumCheck: %v", err)
		}
	})
}

func TestSumCheckIntegrationHappyPath(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")
	h.write(t, "b.md", "two")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Scanned != 2 {
		t.Fatalf("scanned = %d, want 2", rep.Scanned)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("unexpected sum mismatch: %s", rep.SumMismatch)
	}
}

func TestSumCheckWithLimit(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "a.md", "one")
	h.write(t, "b.md", "two")
	h.write(t, "c.md", "three")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test", Limit: 1})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Scanned != 3 {
		t.Fatalf("scanned = %d, want 3", rep.Scanned)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	if rep.NotExamined != 2 {
		t.Fatalf("not-examined = %d, want 2", rep.NotExamined)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("unexpected sum mismatch: %s", rep.SumMismatch)
	}
}

func TestSumCheckSkippedType(t *testing.T) {
	h := newHarness(t, []string{"pdf"}, okLLM())
	h.write(t, "a.txt", "wrong type")
	h.write(t, "b.pdf", "right type")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Scanned != 2 {
		t.Fatalf("scanned = %d, want 2", rep.Scanned)
	}
	if rep.Skipped != 1 {
		t.Fatalf("skipped = %d, want 1", rep.Skipped)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("unexpected sum mismatch: %s", rep.SumMismatch)
	}
}

func TestSumCheckStringOutput(t *testing.T) {
	r := &Report{Scanned: 3, Digested: 2, Skipped: 1}
	s := r.String()
	if !strings.Contains(s, "scanned=3") {
		t.Fatalf("String() missing scanned=3: %s", s)
	}
	if strings.Contains(s, "not-examined=") {
		t.Fatalf("String() should omit not-examined when zero: %s", s)
	}

	r2 := &Report{Scanned: 5, Digested: 1, NotExamined: 4}
	s2 := r2.String()
	if !strings.Contains(s2, "not-examined=4") {
		t.Fatalf("String() missing not-examined=4: %s", s2)
	}
}

func TestSumCheckMismatchInString(t *testing.T) {
	r := &Report{Scanned: 5, Digested: 2, SumMismatch: "report sum mismatch: scanned=5 sum=2"}
	s := r.String()
	if !strings.Contains(s, "!!") {
		t.Fatalf("String() should show !! for mismatch: %s", s)
	}
	if !strings.Contains(s, "report sum mismatch") {
		t.Fatalf("String() should include mismatch message: %s", s)
	}
}

func TestSumCheckReadPermissionError(t *testing.T) {
	h := newHarness(t, []string{"md"}, okLLM())
	h.write(t, "good.md", "content")
	bad := filepath.Join(h.srcDir, "bad.md")
	os.WriteFile(bad, []byte("x"), 0o644)
	os.Chmod(bad, 0o000)
	t.Cleanup(func() { os.Chmod(bad, 0o644) })

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Scanned != 2 {
		t.Fatalf("scanned = %d, want 2 (good.md + bad.md)", rep.Scanned)
	}
	if rep.Skipped != 1 {
		t.Fatalf("skipped = %d, want 1 (bad.md read error)", rep.Skipped)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1 (good.md)", rep.Digested)
	}
	if rep.SumMismatch != "" {
		t.Fatalf("sum mismatch: %s", rep.SumMismatch)
	}
	found := false
	for _, f := range rep.PerFile {
		if f.Path == bad && f.Action == actionSkipped && strings.Contains(f.Error, "read:") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected skipped entry for bad.md with read error, got: %+v", rep.PerFile)
	}
}

func TestDigestSourceExtPassedToLLM(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	h.write(t, "notes.md", "some markdown content")

	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Digested != 1 {
		t.Fatalf("digested = %d, want 1", rep.Digested)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) != 1 {
		t.Fatalf("llm requests = %d, want 1", len(m.requests))
	}
	if got := m.requests[0].SourceExt; got != ".md" {
		t.Errorf("SourceExt = %q, want %q", got, ".md")
	}
}

type mockExtractor struct {
	called  int
	text    string
	err     error
	advance func()
}

func (m *mockExtractor) Extract(context.Context, string) (string, error) {
	m.called++
	if m.advance != nil {
		m.advance()
	}
	return m.text, m.err
}

// Items exhausted under the markdown reply format must be retried once the
// openai adapter asks for page JSON, so the reply contract is part of the
// openai digest profile. A transient failure on that retry must not use it
// up: the row keeps its old profile, so the next run tries again.
func TestRunRetriesItemExhaustedUnderPreviousOpenAIReplyFormat(t *testing.T) {
	calls := 0
	m := &mockLLM{fn: func(llm.DigestRequest) (*llm.DigestResult, error) {
		calls++
		if calls == 1 {
			return nil, fmt.Errorf("HTTP 503: %w", llm.ErrTransient)
		}
		return &llm.DigestResult{PageContent: validPage("Retried")}, nil
	}}
	h := newHarness(t, []string{"md"}, m)
	h.runner.cfg.LLM.Backend = "openai"
	h.runner.cfg.LLM.Model = "fixed-model"
	h.runner.cfg.LLM.BaseURL = "http://127.0.0.1:1"
	h.runner.cfg.LLM.MaxInputChars = 100
	src := h.write(t, "note.md", "content")
	c := h.runner.cfg.LLM
	before := fmt.Sprintf("%s|%s|%s|%d|%s", c.Backend, c.Model, c.BaseURL, c.MaxInputChars, extract.ExtractionContractVersion)
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath: src, contentHash: contentHash([]byte("content")), sourceDir: h.srcDir,
		status: "failed", attempts: maxAttempts, lastError: "validate: page missing frontmatter or title",
		llmModel: c.Model, digestProfile: before,
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	for run, want := range []int{0, 1} {
		rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Digested != want || calls != run+1 {
			t.Fatalf("run %d: report=%+v llm calls=%d, want the exhausted item retried", run+1, rep, calls)
		}
	}
}

func TestRunProfileChangeRetriesExhaustedFailureAndNotifiesOncePerProfile(t *testing.T) {
	for _, change := range []struct {
		name  string
		apply func(*config.LLMConfig)
	}{
		{name: "base URL", apply: func(c *config.LLMConfig) { c.BaseURL = "http://127.0.0.1:2/" }},
		{name: "max input chars", apply: func(c *config.LLMConfig) { c.MaxInputChars = 200 }},
	} {
		t.Run(change.name, func(t *testing.T) {
			m := &mockLLM{fn: func(llm.DigestRequest) (*llm.DigestResult, error) { return nil, errPermanent }}
			h := newHarness(t, []string{"md"}, m)
			h.runner.cfg.LLM.Backend = "openai"
			h.runner.cfg.LLM.Model = "fixed-model"
			h.runner.cfg.LLM.BaseURL = "http://127.0.0.1:1"
			h.runner.cfg.LLM.MaxInputChars = 100
			h.write(t, "broken.md", "content")
			notifications := 0
			h.runner.notifyFunc = func(string, string) error { notifications++; return nil }
			oldProfile := DigestProfile(h.runner.cfg)
			for i := 0; i < maxAttempts; i++ {
				rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
				if err != nil {
					t.Fatal(err)
				}
				h.runner.Notify(rep)
			}
			if notifications != 1 {
				t.Fatalf("notifications before profile change = %d, want 1", notifications)
			}
			change.apply(&h.runner.cfg.LLM)
			newProfile := DigestProfile(h.runner.cfg)
			if oldProfile == newProfile {
				t.Fatal("profile did not change")
			}
			rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.NewAttention) != 1 {
				t.Fatalf("new attention = %+v, want one", rep.NewAttention)
			}
			h.runner.Notify(rep)
			if notifications != 2 {
				t.Fatalf("notifications after profile change = %d, want 2", notifications)
			}
			oldRows, err := AttentionRows(h.dbPath, "fixed-model", oldProfile)
			if err != nil {
				t.Fatal(err)
			}
			if len(oldRows) != 0 {
				t.Fatalf("old-profile attention = %+v, want empty", oldRows)
			}
			newRows, err := AttentionRows(h.dbPath, "fixed-model", newProfile)
			if err != nil {
				t.Fatal(err)
			}
			if len(newRows) != 1 {
				t.Fatalf("new-profile attention = %+v, want one", newRows)
			}
		})
	}
}

func TestRunTextInputExtractsPDFAndSharesContext(t *testing.T) {
	m := okLLM()
	m.inputMode = llm.TextInput
	h := newHarness(t, []string{"pdf"}, m)
	h.write(t, "scan.pdf", "pdf bytes")
	ex := &mockExtractor{text: "complete extracted text"}
	h.runner.extractor = ex
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Digested != 1 {
		t.Fatalf("Run: report=%+v err=%v", rep, err)
	}
	if ex.called != 1 || len(m.requests) != 1 || m.requests[0].SourceText != ex.text {
		t.Fatalf("extractor=%d requests=%+v", ex.called, m.requests)
	}
}

func TestPDFProvenanceCannotComeFromModelOutput(t *testing.T) {
	m := &mockLLM{inputMode: llm.TextInput, fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		if !strings.Contains(req.SchemaText, "Distinguish the author's observations") {
			t.Fatal("source-fidelity guidance missing from digest request")
		}
		return &llm.DigestResult{PageContent: "---\ntitle: Test\ntype: source\nauthor: Invented author\nurl: https://invented.invalid/\nsource_url: https://invented.invalid/source\ncanonical_url: https://invented.invalid/canonical\npdf_author: Invented author\npdf_links:\n  - https://invented.invalid/\npdf_metadata_status: extracted\n---\n\n## 요약\nbody\n"}, nil
	}}
	h := newHarness(t, []string{"pdf"}, m)
	h.write(t, "not-a-real.pdf", "invalid PDF bytes")
	h.runner.extractor = &mockExtractor{text: "source text"}
	rep, err := h.runner.Run(context.Background(), RunOptions{})
	if err != nil || rep.Digested != 1 {
		t.Fatalf("Run: report=%+v err=%v", rep, err)
	}
	page, err := h.store.Read("sources/not-a-real.md")
	if err != nil {
		t.Fatal(err)
	}
	got := string(page)
	if strings.Contains(got, "Invented author") || strings.Contains(got, "invented.invalid") || !strings.Contains(got, "pdf_metadata_status: unavailable") {
		t.Fatalf("untrusted model metadata survived: %s", got)
	}
}

func TestPDFRedigestKeepsExistingPageAttribution(t *testing.T) {
	m := &mockLLM{inputMode: llm.TextInput, fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "---\ntitle: Test\ntype: source\nauthor: Model guess\nurl: https://model.invalid/\n---\n\n## 요약\nbody\n"}, nil
	}}
	h := newHarness(t, []string{"pdf"}, m)
	h.runner.extractor = &mockExtractor{text: "source text"}
	h.write(t, "source.pdf", "first invalid PDF")
	if _, err := h.runner.Run(context.Background(), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	page := "sources/source.md"
	if err := h.store.Write(page, []byte("---\ntitle: Test\ntype: source\nauthor: Editor\nurl: https://editor.example/\n---\n\n## 요약\neditorial addition\n")); err != nil {
		t.Fatal(err)
	}
	h.write(t, "source.pdf", "second invalid PDF")
	if _, err := h.runner.Run(context.Background(), RunOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := h.store.Read(page)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "author: Editor") || !strings.Contains(string(got), "url: https://editor.example/") || strings.Contains(string(got), "model.invalid") {
		t.Fatalf("existing attribution was overwritten: %s", got)
	}
}

func TestPDFMetadataIsWrittenFromPDFBytes(t *testing.T) {
	m := &mockLLM{inputMode: llm.TextInput, fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "---\ntitle: Test\ntype: source\nurl: https://model.invalid/\n---\n\n## 요약\nbody\n"}, nil
	}}
	h := newHarness(t, []string{"pdf"}, m)
	h.runner.extractor = &mockExtractor{text: "source text"}
	h.runner.pdfCommands = extract.Commands{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if name != "pdfinfo" || len(args) == 0 || args[len(args)-1] != "/dev/fd/3" {
			t.Errorf("unexpected pdfinfo call: %s %v", name, args)
		}
		// The title is the source file's bytes read through fd 3, which
		// proves pdfinfo gets the scanned file's descriptor.
		script := `printf 'Title: %s\nAuthor: Declared author\n' "$(cat /dev/fd/3)"`
		if len(args) > 0 && args[0] == "-url" {
			script = `printf 'Page  Type          URL\n   1  Annotation    https://example.org/a\n   2  Annotation    https://example.org/b\n'`
		}
		return exec.CommandContext(ctx, "sh", "-c", script)
	}}
	h.write(t, "declared.pdf", "Declared title")
	if rep, err := h.runner.Run(context.Background(), RunOptions{}); err != nil || rep.Digested != 1 {
		t.Fatalf("Run: report=%+v err=%v", rep, err)
	}
	got, err := h.store.Read("sources/declared.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pdf_metadata_status: extracted", "pdf_title: Declared title", "pdf_author: Declared author", "- https://example.org/a", "- https://example.org/b"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("page lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "model.invalid") {
		t.Fatalf("model URL survived on a new PDF page:\n%s", got)
	}
}

func TestPDFLinkFailureKeepsDeclaredFields(t *testing.T) {
	m := &mockLLM{inputMode: llm.TextInput, fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
		return &llm.DigestResult{PageContent: "---\ntitle: Test\ntype: source\n---\n\n## 요약\nbody\n"}, nil
	}}
	h := newHarness(t, []string{"pdf"}, m)
	h.runner.extractor = &mockExtractor{text: "source text"}
	h.runner.pdfCommands = extract.Commands{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if len(args) > 0 && args[0] == "-url" {
			return exec.CommandContext(ctx, "false")
		}
		return exec.CommandContext(ctx, "sh", "-c", `printf 'Title: Declared title\nAuthor: Declared author\n'`)
	}}
	h.write(t, "partial.pdf", "PDF bytes")
	if rep, err := h.runner.Run(context.Background(), RunOptions{}); err != nil || rep.Digested != 1 {
		t.Fatalf("Run: report=%+v err=%v", rep, err)
	}
	got, err := h.store.Read("sources/partial.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pdf_metadata_status: partial", "pdf_title: Declared title", "pdf_author: Declared author"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("page lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "pdf_links") {
		t.Fatalf("links written although the link listing failed:\n%s", got)
	}
}

// A hung pdfinfo must not spend the digest budget, whether its own deadline
// is shorter or longer than the budget: the metadata read ends before the
// budget starts, and the model call still gets a live context.
func TestHungPDFInfoLeavesTheDigestBudget(t *testing.T) {
	for _, tc := range []struct {
		name            string
		metadataTimeout time.Duration
	}{
		{"deadline shorter than budget", 50 * time.Millisecond},
		{"deadline longer than budget", 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var digestCtxErr error
			m := &mockLLM{inputMode: llm.TextInput, ctxFn: func(ctx context.Context) { digestCtxErr = ctx.Err() }, fn: func(req llm.DigestRequest) (*llm.DigestResult, error) {
				return &llm.DigestResult{PageContent: "---\ntitle: Test\ntype: source\n---\n\n## 요약\nbody\n"}, nil
			}}
			h := newHarnessWith(t, []string{"pdf"}, m, func(c *config.Config) { c.LLM.TimeoutSeconds = 1 })
			h.runner.extractor = &mockExtractor{text: "source text"}
			h.runner.pdfMetadataTimeout = tc.metadataTimeout
			h.runner.pdfCommands = extract.Commands{CommandContext: func(ctx context.Context, name string, args ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "sleep", "3")
			}}
			h.write(t, "hung.pdf", "PDF bytes")
			if rep, err := h.runner.Run(context.Background(), RunOptions{}); err != nil || rep.Digested != 1 {
				t.Fatalf("Run: report=%+v err=%v", rep, err)
			}
			if digestCtxErr != nil {
				t.Fatalf("digest context already done after the metadata read: %v", digestCtxErr)
			}
			got, err := h.store.Read("sources/hung.md")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), "pdf_metadata_status: unavailable") {
				t.Fatalf("hung pdfinfo not recorded as unavailable:\n%s", got)
			}
		})
	}
}

func TestRunTextInputDigestsMarkdownSourceVerbatim(t *testing.T) {
	m := okLLM()
	m.inputMode = llm.TextInput
	h := newHarness(t, []string{"md"}, m)
	content := "---\ntitle: Note\n---\n\n# Note\n\nComplete markdown body.\n"
	h.write(t, "note.md", content)
	h.runner.extractor = extract.NewExtractor(1000, extract.Commands{})
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Digested != 1 {
		t.Fatalf("Run: report=%+v err=%v", rep, err)
	}
	if len(m.requests) != 1 || m.requests[0].SourceText != content {
		t.Fatalf("requests=%+v", m.requests)
	}
}

// TestRunTextInputUsesTheExtractorNewBuilds runs the runner New built,
// without replacing its extractor, so New's wiring from llm.max_input_chars
// is what digests the Markdown source.
func TestRunTextInputUsesTheExtractorNewBuilds(t *testing.T) {
	m := okLLM()
	m.inputMode = llm.TextInput
	content := "---\ntitle: Note\n---\n\n# Note\n\nComplete markdown body.\n"
	h := newHarnessWith(t, []string{"md"}, m, func(c *config.Config) { c.LLM.MaxInputChars = len(content) })
	h.write(t, "note.md", content)
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Digested != 1 {
		t.Fatalf("Run: report=%+v err=%v", rep, err)
	}
	if len(m.requests) != 1 || m.requests[0].SourceText != content {
		t.Fatalf("requests=%+v", m.requests)
	}
}

// changingExtractor rewrites the source once, between the scan's hash and
// the extraction, then extracts.
type changingExtractor struct {
	inner TextExtractor
	then  string
	done  *bool
}

func (c changingExtractor) Extract(ctx context.Context, p string) (string, error) {
	if !*c.done {
		*c.done = true
		if err := os.WriteFile(p, []byte(c.then), 0o644); err != nil {
			return "", err
		}
	}
	return c.inner.Extract(ctx, p)
}

// TestRunTextInputDefersASourceThatChangedAfterTheScan: verbatim text whose
// bytes no longer match the scan's hash is deferred, never digested or
// recorded under the old hash; the next run digests the new bytes.
func TestRunTextInputDefersASourceThatChangedAfterTheScan(t *testing.T) {
	m := okLLM()
	m.inputMode = llm.TextInput
	h := newHarness(t, []string{"md"}, m)
	old := "---\ntitle: Old\n---\nold body\n"
	p := h.write(t, "note.md", old)
	changed := "---\ntitle: New\n---\nnew body\n"
	done := false
	h.runner.extractor = changingExtractor{inner: extract.NewExtractor(1000, extract.Commands{}), then: changed, done: &done}
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Digested != 0 || rep.Deferred != 1 || len(m.requests) != 0 {
		t.Fatalf("changed source: report=%+v requests=%d err=%v", rep, len(m.requests), err)
	}
	noOldRow(t, h, p, old)
	rep, err = h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Digested != 1 || len(m.requests) != 1 || m.requests[0].SourceText != changed {
		t.Fatalf("next run: report=%+v requests=%+v err=%v", rep, m.requests, err)
	}
}

// noOldRow fails if the ledger holds a row for the source's old bytes.
func noOldRow(t *testing.T, h *harness, path, old string) {
	t.Helper()
	if _, found, err := h.runner.ledger.lookup(path, contentHash([]byte(old))); err != nil || found {
		t.Fatalf("ledger row under the old hash: found=%v err=%v", found, err)
	}
}

// TestRunDefersInsteadOfFailingWhenTheSourceChanged: an extraction error
// (the file became invalid UTF-8) or a model error while the file changed
// defers the file; no attempt is spent under the scan's hash.
func TestRunDefersInsteadOfFailingWhenTheSourceChanged(t *testing.T) {
	old := "---\ntitle: Old\n---\nold body\n"
	t.Run("extract error", func(t *testing.T) {
		m := okLLM()
		m.inputMode = llm.TextInput
		h := newHarness(t, []string{"md"}, m)
		p := h.write(t, "note.md", old)
		done := false
		h.runner.extractor = changingExtractor{inner: extract.NewExtractor(1000, extract.Commands{}), then: "caf\xe9", done: &done}
		rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
		if err != nil || rep.Deferred != 1 || rep.Failed != 0 {
			t.Fatalf("report=%+v err=%v", rep, err)
		}
		noOldRow(t, h, p, old)
	})
	t.Run("digest error", func(t *testing.T) {
		m := okLLM()
		h := newHarness(t, []string{"md"}, m)
		p := h.write(t, "note.md", old)
		m.fn = func(llm.DigestRequest) (*llm.DigestResult, error) {
			os.WriteFile(p, []byte("---\ntitle: New\n---\nnew body\n"), 0o644)
			return nil, llm.ErrRefused
		}
		rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
		if err != nil || rep.Deferred != 1 || rep.Failed != 0 || rep.Refused != 0 {
			t.Fatalf("report=%+v err=%v", rep, err)
		}
		noOldRow(t, h, p, old)
	})
}

// TestHashFileRefusesSpecialFilesAndRehashReadErrorsAreSkips: a FIFO is
// refused without blocking, and a source that cannot be read after the
// model call is reported as a read skip, not as changed.
func TestHashFileRefusesSpecialFilesAndRehashReadErrorsAreSkips(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe.md")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := hashFile(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("hashed a FIFO")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hashing a FIFO blocked")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads mode 000 files")
	}
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	p := h.write(t, "note.md", "---\ntitle: Old\n---\nold body\n")
	m.ctxFn = func(context.Context) { os.Chmod(p, 0) }
	t.Cleanup(func() { os.Chmod(p, 0o644) })
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Skipped != 1 || rep.Deferred != 0 || rep.Digested != 0 {
		t.Fatalf("unreadable after digest: report=%+v err=%v", rep, err)
	}
	if !strings.HasPrefix(rep.PerFile[len(rep.PerFile)-1].Error, "read: ") {
		t.Fatalf("result = %+v", rep.PerFile)
	}
}

// TestRunSkipsASourceDeletedDuringTheDigest checks the re-hash read
// failure without relying on permission bits (so it also runs as root).
func TestRunSkipsASourceDeletedDuringTheDigest(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	p := h.write(t, "note.md", "---\ntitle: Old\n---\nold body\n")
	m.ctxFn = func(context.Context) {
		if err := os.Remove(p); err != nil {
			t.Error(err)
		}
	}
	var events []FileResult
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test", OnEvent: func(f FileResult) { events = append(events, f) }})
	if err != nil || rep.Skipped != 1 || rep.Deferred != 0 || rep.Digested != 0 {
		t.Fatalf("deleted during digest: report=%+v err=%v", rep, err)
	}
	// A read skip is not a state change, so OnEvent never sees it.
	if len(events) != 0 {
		t.Fatalf("OnEvent got %+v for a skipped file", events)
	}
	if !strings.HasPrefix(rep.PerFile[len(rep.PerFile)-1].Error, "read: ") {
		t.Fatalf("result = %+v", rep.PerFile)
	}
}

// TestRunPathInputDefersASourceThatChangedDuringTheDigest: when the model
// reads the file itself, a file that changed during the call (and stays
// changed) is deferred and no page or ledger row is written for it.
func TestRunPathInputDefersASourceThatChangedDuringTheDigest(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	p := h.write(t, "note.md", "---\ntitle: Old\n---\nold body\n")
	changed := false
	m.ctxFn = func(context.Context) {
		if !changed {
			changed = true
			if err := os.WriteFile(p, []byte("---\ntitle: New\n---\nnew body\n"), 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	var events []FileResult
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "test", OnEvent: func(f FileResult) { events = append(events, f) }})
	if err != nil || rep.Digested != 0 || rep.Deferred != 1 {
		t.Fatalf("changed during digest: report=%+v err=%v", rep, err)
	}
	// Deferred is not a state change, so OnEvent never sees it.
	if len(events) != 0 {
		t.Fatalf("OnEvent got %+v for a deferred file", events)
	}
	if pages, _ := filepath.Glob(filepath.Join(h.wikiDir, "*", "*.md")); len(pages) != 0 {
		t.Fatalf("pages written for a changed source: %v", pages)
	}
	noOldRow(t, h, p, "---\ntitle: Old\n---\nold body\n")
	rep, err = h.runner.Run(context.Background(), RunOptions{Origin: "test"})
	if err != nil || rep.Digested != 1 {
		t.Fatalf("next run: report=%+v err=%v", rep, err)
	}
}

type movingDeadlineContext struct {
	context.Context
	remaining *time.Duration
}

func (c movingDeadlineContext) Deadline() (time.Time, bool) {
	return time.Unix(0, 0).Add(*c.remaining), true
}

func TestDigestExtractionConsumesSharedDeadlineDeterministically(t *testing.T) {
	m := okLLM()
	m.inputMode = llm.TextInput
	remaining := 5 * time.Second
	var observed time.Duration
	m.ctxFn = func(ctx context.Context) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("digest context has no deadline")
		}
		observed = deadline.Sub(time.Unix(0, 0))
	}
	h := newHarness(t, []string{"pdf"}, m)
	h.write(t, "scan.pdf", "pdf bytes")
	h.runner.withTimeout = func(context.Context, time.Duration) (context.Context, context.CancelFunc) {
		return movingDeadlineContext{Context: context.Background(), remaining: &remaining}, func() {}
	}
	// The extractor's work advances the deterministic remaining budget without sleeping.
	h.runner.extractor = &mockExtractor{text: "complete extracted text", advance: func() { remaining -= 2 * time.Second }}
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"}); err != nil {
		t.Fatal(err)
	}
	if observed != 3*time.Second {
		t.Fatalf("remaining digest budget = %s, want 3s", observed)
	}
}

func TestRunPathInputDoesNotInvokeExtractor(t *testing.T) {
	m := okLLM()
	h := newHarness(t, []string{"md"}, m)
	h.write(t, "note.md", "# note")
	ex := &mockExtractor{text: "must not be used"}
	h.runner.extractor = ex
	if _, err := h.runner.Run(context.Background(), RunOptions{Origin: "test"}); err != nil {
		t.Fatal(err)
	}
	if ex.called != 0 {
		t.Fatalf("extractor called %d times", ex.called)
	}
}

func TestRunLegacyExhaustedRowRetriedOnceAndThenSkipped(t *testing.T) {
	m := &mockLLM{fn: func(_ llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, errPermanent
	}}
	h := newHarness(t, []string{"md"}, m)
	h.runner.cfg.LLM.Model = "current-model"
	h.runner.cfg.LLM.Backend = "openai"
	h.runner.cfg.LLM.BaseURL = "http://127.0.0.1:1"
	src := h.write(t, "legacy.md", "content")
	hash := contentHash([]byte("content"))

	// Seed a legacy exhausted row: digestProfile="" (pre-migration), same model.
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath:  src,
		contentHash: hash,
		sourceDir:   h.srcDir,
		status:      "failed",
		attempts:    maxAttempts,
		lastError:   "digest: old failure",
		runOrigin:   "scheduled",
		llmModel:    "current-model",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}

	// First Run: legacy row should be re-attempted (not skipped).
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Skipped != 0 {
		t.Fatalf("first run: skipped=%d, want 0 (legacy row should retry)", rep.Skipped)
	}
	if rep.Failed != 1 {
		t.Fatalf("first run: failed=%d, want 1", rep.Failed)
	}
	if len(m.requests) != 1 {
		t.Fatalf("first run: llm calls=%d, want 1", len(m.requests))
	}

	// Verify the row now carries the current profile.
	row, found, err := h.runner.ledger.lookup(src, hash)
	if err != nil || !found {
		t.Fatalf("lookup: found=%v err=%v", found, err)
	}
	wantProfile := DigestProfile(h.runner.cfg)
	if row.digestProfile != wantProfile {
		t.Fatalf("digest_profile=%q, want %q", row.digestProfile, wantProfile)
	}

	// Second Run: now exhausted with the current profile, should be skipped.
	m.mu.Lock()
	m.requests = nil
	m.mu.Unlock()
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Skipped != 1 {
		t.Fatalf("second run: skipped=%d, want 1 (now has current profile)", rep2.Skipped)
	}
	if len(m.requests) != 0 {
		t.Fatalf("second run: llm calls=%d, want 0", len(m.requests))
	}
}

func TestRunLegacyRefusedRowRetriedOnce(t *testing.T) {
	m := &mockLLM{fn: func(_ llm.DigestRequest) (*llm.DigestResult, error) {
		return nil, llm.ErrRefused
	}}
	h := newHarness(t, []string{"md"}, m)
	h.runner.cfg.LLM.Model = "current-model"
	h.runner.cfg.LLM.Backend = "openai"
	h.runner.cfg.LLM.BaseURL = "http://127.0.0.1:1"
	src := h.write(t, "legacy-refused.md", "content")
	hash := contentHash([]byte("content"))

	// Seed a legacy refused row: digestProfile="" (pre-migration), same model.
	if err := h.runner.ledger.upsert(ledgerRow{
		sourcePath:  src,
		contentHash: hash,
		sourceDir:   h.srcDir,
		status:      "refused",
		lastError:   "digest: old refusal",
		runOrigin:   "scheduled",
		llmModel:    "current-model",
	}); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}

	// Run: legacy refused row should be re-attempted (not skipped).
	rep, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Skipped != 0 {
		t.Fatalf("skipped=%d, want 0 (legacy refused should retry)", rep.Skipped)
	}
	if rep.Refused != 1 {
		t.Fatalf("refused=%d, want 1", rep.Refused)
	}

	// After retry the row carries the current profile; second run skips.
	m.mu.Lock()
	m.requests = nil
	m.mu.Unlock()
	rep2, err := h.runner.Run(context.Background(), RunOptions{Origin: "scheduled"})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Skipped != 1 {
		t.Fatalf("second run: skipped=%d, want 1", rep2.Skipped)
	}
}
