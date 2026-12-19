package main

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/teslamint/cogvault/internal/config"
	"github.com/teslamint/cogvault/internal/extract"
	"github.com/teslamint/cogvault/internal/gitutil"
	"github.com/teslamint/cogvault/internal/index"
	"github.com/teslamint/cogvault/internal/ingest"
	"github.com/teslamint/cogvault/internal/llm"
	"github.com/teslamint/cogvault/internal/storage"
)

type reportNotifier interface {
	Notify(*ingest.Report)
}

// ingestRunTimeLayout is the timestamp format for the run bracket lines. It is
// RFC3339 with an explicit numeric offset: time.RFC3339 prints "Z" on a UTC
// host, but the run timestamps contract requires a numeric offset (+00:00).
const ingestRunTimeLayout = "2006-01-02T15:04:05-07:00"

var ingestLookPath = lookupPDFPrerequisite
var ingestCheckOpenAIReady = llm.CheckOpenAIReady
var ingestNow = time.Now

func lookupPDFPrerequisite(name string) (string, error) {
	if name != "eng" && name != "kor" {
		return exec.LookPath(name)
	}
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return "", err
	}
	out, err := exec.Command(bin, "--list-langs").Output()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == name {
			return name, nil
		}
	}
	return "", fmt.Errorf("language data %q is not installed", name)
}

var runIngestNotify = notifyAfterRun

func newIngestCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ingest",
		Short: "Digest configured source files into wiki pages",
		RunE:  runIngest,
	}
	cmd.Flags().Bool("dry-run", false, "list files that would be digested without writing")
	cmd.Flags().Int("limit", 0, "max files to digest this run (0 = no limit)")
	cmd.Flags().Bool("scheduled", false, "mark this run as scheduled (used by the launchd plist)")
	cmd.Flags().String("run-log-dir", "", "absolute directory for one log file per ingest run (empty = off)")
	return cmd
}

// bracketIngestRun writes a timestamped start line, runs body, and writes a
// timestamped end line from a defer. The defer also covers panics: it writes
// result=panic and re-panics with the same value. One emitter covers every
// return path inside body, including paths added later. When runLogDir is
// set, the same lines plus each state-change event also go to the run's own
// log file (see runLog).
func bracketIngestRun(w io.Writer, origin, runLogDir string, body func(onEvent func(ingest.FileResult)) (*ingest.Report, error)) (err error) {
	started := ingestNow()
	startLine := fmt.Sprintf("%s ingest start origin=%s", started.Format(ingestRunTimeLayout), origin)
	fmt.Fprintln(w, startLine)

	perRun := newRunLog(runLogDir, started, startLine)
	var onEvent func(ingest.FileResult)
	if perRun != nil {
		onEvent = func(f ingest.FileResult) { perRun.event(ingestNow(), f) }
	}

	var report *ingest.Report
	defer func() {
		rec := recover()
		result := "error"
		switch {
		case rec != nil:
			result = "panic"
		case err == nil:
			result = "ok"
		}
		ended := ingestNow().Format(ingestRunTimeLayout)
		endLine := fmt.Sprintf("%s ingest end origin=%s result=%s", ended, origin, result)
		if report != nil {
			endLine += " " + report.Summary()
		}
		fmt.Fprintln(w, endLine)
		detail := ""
		switch {
		case rec != nil:
			detail = fmt.Sprintf("%s ingest panic: %v", ended, rec)
		case err != nil:
			detail = fmt.Sprintf("%s ingest error: %v", ended, err)
		}
		perRun.finish(endLine, result == "ok", detail)
		if rec != nil {
			panic(rec)
		}
	}()

	report, err = body(onEvent)
	return err
}

func runIngest(cmd *cobra.Command, args []string) error {
	scheduled, _ := cmd.Flags().GetBool("scheduled")
	origin := "interactive"
	if scheduled {
		origin = "scheduled"
	}
	runLogDir, _ := cmd.Flags().GetString("run-log-dir")
	if runLogDir != "" && !filepath.IsAbs(runLogDir) {
		return fmt.Errorf("--run-log-dir must be an absolute path: %q", runLogDir)
	}

	return bracketIngestRun(cmd.ErrOrStderr(), origin, runLogDir, func(onEvent func(ingest.FileResult)) (*ingest.Report, error) {
		return executeIngest(cmd, origin, scheduled, onEvent)
	})
}

// executeIngest is the ingest command body. runIngest brackets it with the
// timestamped start and end lines; every return here reaches that bracket.
func executeIngest(cmd *cobra.Command, origin string, scheduled bool, onEvent func(ingest.FileResult)) (*ingest.Report, error) {
	configPath, err := resolveConfigPath(cmd)
	if err != nil {
		return nil, err
	}

	cfg, store, idx, _, err := bootstrap(configPath)
	if err != nil {
		return nil, err
	}
	defer idx.Close()
	store.EnableNFDFallback()

	dryRun, _ := cmd.Flags().GetBool("dry-run")

	var adpt llm.Adapter
	if !dryRun {
		if adpt, err = newIngestAdapter(cmd, cfg); err != nil {
			return nil, err
		}
	}

	runner, err := ingest.New(cfg, store, idx, adpt, cfg.DBPath)
	if err != nil {
		return nil, err
	}
	defer runner.Close()

	limit, _ := cmd.Flags().GetInt("limit")

	report, err := runner.Run(cmd.Context(), ingest.RunOptions{
		DryRun:  dryRun,
		Limit:   limit,
		Origin:  origin,
		OnEvent: onEvent,
	})
	if report != nil {
		cmd.Print(report.String())
	}
	runIngestNotify(runner, report, scheduled, err)
	if err != nil {
		if errors.Is(err, ingest.ErrAlreadyRunning) {
			return report, fmt.Errorf("ingest already running (lock held)")
		}
		return report, err
	}

	if !dryRun && cfg.LLM.EmbeddingModel != "" && report != nil && report.Digested > 0 {
		postIngestEmbed(cmd, idx, store, cfg.LLM.EmbeddingModel, cfg.LLM.EmbeddingBaseURL)
	}
	if !dryRun && cfg.Git.CommitsOnIngest() && report != nil && report.Digested > 0 {
		postIngestGitCommit(cmd, cfg.WikiDir)
	}
	return report, nil
}

// newIngestAdapter selects the digest backend and checks its prerequisites.
func newIngestAdapter(cmd *cobra.Command, cfg *config.Config) (llm.Adapter, error) {
	timeout := time.Duration(cfg.LLM.TimeoutSeconds) * time.Second
	opts := []llm.Option{llm.WithTimeout(timeout)}
	switch cfg.LLM.Backend {
	case "ollama":
		return llm.NewOllama(cfg.LLM.BaseURL, cfg.LLM.Model, opts...), nil
	case "openai":
		if err := extract.ValidatePrerequisites(ingestLookPath); err != nil {
			return nil, err
		}
		if err := ingestCheckOpenAIReady(cmd.Context(), cfg.LLM.BaseURL, cfg.LLM.Model, cfg.LLM.APIKey); err != nil {
			return nil, fmt.Errorf("openai readiness failed: %w", err)
		}
		return llm.NewOpenAI(cfg.LLM.BaseURL, cfg.LLM.Model, cfg.LLM.APIKey, opts...), nil
	default:
		binPath, err := ingestLookPath("claude")
		if err != nil {
			return nil, fmt.Errorf("claude CLI not found in PATH; install Claude Code or add it to PATH")
		}
		return llm.NewClaudeCode(binPath, cfg.LLM.Model, opts...), nil
	}
}

func notifyAfterRun(notifier reportNotifier, report *ingest.Report, scheduled bool, runErr error) {
	if scheduled && report != nil && runErr == nil {
		notifier.Notify(report)
	}
}

func postIngestEmbed(cmd *cobra.Command, idx *index.SQLiteIndex, store *storage.FSStorage, model, baseURL string) {
	if err := idx.InitEmbeddingsTable(); err != nil {
		slog.Error("post-ingest embed: init table", "error", err)
		return
	}

	stale, err := idx.StalePaths(model)
	if err != nil {
		slog.Error("post-ingest embed: find stale", "error", err)
		return
	}
	if len(stale) == 0 {
		return
	}

	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	embedder := llm.NewOllamaEmbedder(baseURL, model)

	res := batchEmbed(cmd.Context(), idx, store, embedder, model, stale, 32)
	cmd.Printf("post-ingest embed: %d embedded, %d skipped, %d failed\n", res.embedded, res.skipped, res.failed)
	if res.failed > 0 {
		cmd.PrintErrln("warning: some post-ingest embeddings failed")
	}
}

// postIngestGitCommit commits the whole wiki tree once after a successful
// ingest run that digested at least one file (git.auto_commit: write+ingest,
// 0024). Best-effort: failures log, never fail the ingest command — same
// contract as wiki_write/wiki_delete's per-file auto-commit.
//
// Serialization, per-command timeouts, and SIGTERM-with-grace termination
// live in internal/gitutil, shared with internal/mcp's per-file commits: a
// scheduled ingest can run while a `cogvault serve` process is handling
// wiki_write calls against the same repository, and git refuses concurrent
// index operations, so without a shared lock one side's commit would be
// silently dropped.
func postIngestGitCommit(cmd *cobra.Command, wikiDir string) {
	// -- . scopes the add to wikiDir's own working directory: without it, a
	// wikiDir nested inside a larger git repository (wikiDir is a plain
	// subdirectory, not its own git root, in that layout) would stage
	// changes anywhere in the enclosing repo's working tree, since `git -C
	// wikiDir add -A` still resolves against the repo root, not wikiDir.
	stage, err := gitutil.Commit(cmd.Context(), wikiDir, []string{"-A", "--", "."}, "wiki: ingest snapshot")
	if err == nil {
		return
	}
	switch stage {
	case gitutil.StageLock:
		slog.Warn("post-ingest git commit lock unavailable", "error", err)
	case gitutil.StageAdd:
		slog.Warn("post-ingest git add failed", "error", err)
	default:
		// A no-op ingest tree (all digests wrote identical content, or the
		// working tree already matched) makes "nothing to commit" exit
		// nonzero; that is expected, not a real failure, so it only logs.
		slog.Warn("post-ingest git commit failed", "error", err)
	}
}
