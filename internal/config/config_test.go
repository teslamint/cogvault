package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadAllFields(t *testing.T) {
	p := writeConfigFile(t, `
wiki_dir: /data/wiki
db_path: /state/cogvault.db
sources:
  - path: /downloads/articles
    types: [pdf, epub]
exclude: ["vendor", "node_modules"]
exclude_read: ["private"]
adapter: "markdown"
consistency_interval: 10
max_file_size_mb: 64
llm:
  backend: claudecode
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WikiDir != "/data/wiki" {
		t.Errorf("WikiDir = %q, want %q", cfg.WikiDir, "/data/wiki")
	}
	if cfg.DBPath != "/state/cogvault.db" {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, "/state/cogvault.db")
	}
	if len(cfg.Sources) != 1 {
		t.Fatalf("Sources = %v, want one entry", cfg.Sources)
	}
	if cfg.Sources[0].Path != "/downloads/articles" {
		t.Errorf("Sources[0].Path = %q, want %q", cfg.Sources[0].Path, "/downloads/articles")
	}
	if len(cfg.Sources[0].Types) != 2 || cfg.Sources[0].Types[0] != "pdf" || cfg.Sources[0].Types[1] != "epub" {
		t.Errorf("Sources[0].Types = %v, want [pdf epub]", cfg.Sources[0].Types)
	}
	if len(cfg.Exclude) != 2 || cfg.Exclude[0] != "vendor" || cfg.Exclude[1] != "node_modules" {
		t.Errorf("Exclude = %v, want [vendor node_modules]", cfg.Exclude)
	}
	if len(cfg.ExcludeRead) != 1 || cfg.ExcludeRead[0] != "private" {
		t.Errorf("ExcludeRead = %v, want [private]", cfg.ExcludeRead)
	}
	if cfg.Adapter != "markdown" {
		t.Errorf("Adapter = %q, want %q", cfg.Adapter, "markdown")
	}
	if cfg.ConsistencyInterval != 10 {
		t.Errorf("ConsistencyInterval = %d, want 10", cfg.ConsistencyInterval)
	}
	if cfg.MaxFileSizeMB != 64 {
		t.Errorf("MaxFileSizeMB = %d, want 64", cfg.MaxFileSizeMB)
	}
	if cfg.LLM.Backend != "claudecode" {
		t.Errorf("LLM.Backend = %q, want %q", cfg.LLM.Backend, "claudecode")
	}
}

func TestLoadLLMModel(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\nllm:\n  model: opus\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Model != "opus" {
		t.Errorf("LLM.Model = %q, want %q", cfg.LLM.Model, "opus")
	}
}

func TestLoadLLMModelDefaultEmpty(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.Model != "" {
		t.Errorf("LLM.Model = %q, want empty default", cfg.LLM.Model)
	}
}

func TestLoadDefaults(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Exclude) != 3 || cfg.Exclude[0] != ".obsidian" || cfg.Exclude[1] != ".trash" || cfg.Exclude[2] != "sources/_archived" {
		t.Errorf("Exclude = %v, want [.obsidian .trash sources/_archived]", cfg.Exclude)
	}
	if cfg.ExcludeRead == nil || len(cfg.ExcludeRead) != 0 {
		t.Errorf("ExcludeRead = %v, want []", cfg.ExcludeRead)
	}
	if cfg.Adapter != "obsidian" {
		t.Errorf("Adapter = %q, want %q", cfg.Adapter, "obsidian")
	}
	if cfg.ConsistencyInterval != 5 {
		t.Errorf("ConsistencyInterval = %d, want 5", cfg.ConsistencyInterval)
	}
	if cfg.MaxFileSizeMB != 32 {
		t.Errorf("MaxFileSizeMB = %d, want 32 (default)", cfg.MaxFileSizeMB)
	}
	if cfg.LLM.Backend != "claudecode" {
		t.Errorf("LLM.Backend = %q, want %q (default)", cfg.LLM.Backend, "claudecode")
	}
	if len(cfg.Sources) != 0 {
		t.Errorf("Sources = %v, want empty", cfg.Sources)
	}
}

func TestLoadEmptySourcesValid(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources: []\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Sources) != 0 {
		t.Errorf("Sources = %v, want empty", cfg.Sources)
	}
}

func TestLoadTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := writeConfigFile(t, `
wiki_dir: ~/wiki
db_path: ~/state/db.db
sources:
  - path: ~/articles
    types: [pdf]
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "wiki"); cfg.WikiDir != want {
		t.Errorf("WikiDir = %q, want %q", cfg.WikiDir, want)
	}
	if want := filepath.Join(home, "state/db.db"); cfg.DBPath != want {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, want)
	}
	if want := filepath.Join(home, "articles"); cfg.Sources[0].Path != want {
		t.Errorf("Sources[0].Path = %q, want %q", cfg.Sources[0].Path, want)
	}
}

func TestLoadTildeBareExpands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := writeConfigFile(t, "wiki_dir: \"~\"\ndb_path: /state/db.db\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WikiDir != home {
		t.Errorf("WikiDir = %q, want %q", cfg.WikiDir, home)
	}
}

func TestLoadTildeMidPathLiteral(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	p := writeConfigFile(t, `
wiki_dir: /data/wiki
db_path: /state/db.db
sources:
  - path: ~/Mobile/com~apple~CloudDocs/articles
    types: [pdf]
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "Mobile/com~apple~CloudDocs/articles")
	if cfg.Sources[0].Path != want {
		t.Errorf("Sources[0].Path = %q, want %q (mid-path ~ literal)", cfg.Sources[0].Path, want)
	}
}

func TestLoadTypesNormalized(t *testing.T) {
	p := writeConfigFile(t, `
wiki_dir: /data/wiki
db_path: /state/db.db
sources:
  - path: /downloads/articles
    types: [".PDF", "Md", ".epub"]
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Sources[0].Types
	want := []string{"pdf", "md", "epub"}
	if len(got) != len(want) {
		t.Fatalf("Types = %v, want %v", got, want)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("Types[%d] = %q, want %q", i, got[i], w)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		wantField    string
		wantKeywords []string
	}{
		{"wiki_dir relative", "wiki_dir: wiki\ndb_path: /state/db.db\n", "wiki_dir", []string{"absolute"}},
		{"wiki_dir empty", "db_path: /state/db.db\n", "wiki_dir", []string{"empty"}},
		{"db_path relative", "wiki_dir: /data/wiki\ndb_path: db.db\n", "db_path", []string{"absolute"}},
		{"db_path empty", "wiki_dir: /data/wiki\n", "db_path", []string{"empty"}},
		{"db_path directory", "wiki_dir: /data/wiki\ndb_path: /state/db/\n", "db_path", []string{"file path"}},
		{"source relative", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: rel/articles\n    types: [pdf]\n", "sources", []string{"absolute"}},
		{"source equals wiki_dir", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/wiki\n    types: [pdf]\n", "sources", []string{"wiki_dir"}},
		{"source contains wiki_dir", "wiki_dir: /data/wiki/sub\ndb_path: /state/db.db\nsources:\n  - path: /data/wiki\n    types: [pdf]\n", "sources", []string{"wiki_dir"}},
		{"source under wiki_dir", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/wiki/src\n    types: [pdf]\n", "sources", []string{"wiki_dir"}},
		{"db_path inside wiki_dir", "wiki_dir: /data/wiki\ndb_path: /data/wiki/x.db\n", "db_path", []string{"wiki_dir"}},
		{"exclude traversal", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nexclude: [\"../secret\"]\n", "exclude[0]", []string{".."}},
		{"exclude absolute", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nexclude: [\"/tmp\"]\n", "exclude[0]", []string{"absolute"}},
		{"exclude_read empty", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nexclude_read: [\"\"]\n", "exclude_read[0]", []string{"empty"}},
		{"adapter invalid", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nadapter: notion\n", "adapter", []string{"not supported"}},
		{"llm backend invalid", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nllm:\n  backend: local\n", "llm.backend", []string{"not supported"}},
		{"llm timeout negative", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nllm:\n  timeout_seconds: -5\n", "llm.timeout_seconds", []string{"positive"}},
		{"max_file_size_mb negative", "wiki_dir: /data/wiki\ndb_path: /state/db.db\nmax_file_size_mb: -1\n", "max_file_size_mb", []string{"positive"}},
		{"db_path equals wiki_dir", "wiki_dir: /data/wiki\ndb_path: /data/wiki\n", "db_path", []string{"wiki_dir"}},
		{"tilde-user not expanded", "wiki_dir: ~x/wiki\ndb_path: /state/db.db\n", "wiki_dir", []string{"absolute"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := writeConfigFile(t, tt.yaml)
			_, err := Load(p)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.wantField) {
				t.Errorf("error %q should contain field %q", msg, tt.wantField)
			}
			for _, kw := range tt.wantKeywords {
				if !strings.Contains(msg, kw) {
					t.Errorf("error %q should contain keyword %q", msg, kw)
				}
			}
		})
	}
}

func TestSiblingPathsAllowed(t *testing.T) {
	p := writeConfigFile(t, `
wiki_dir: /data/wiki
db_path: /state/db.db
sources:
  - path: /data/wiki-other
    types: [pdf]
`)
	if _, err := Load(p); err != nil {
		t.Errorf("sibling paths should be allowed, got %v", err)
	}
}

func TestLoadFileNotFound(t *testing.T) {
	p := filepath.Join(t.TempDir(), "missing.yaml")
	_, err := Load(p)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error should wrap fs.ErrNotExist, got: %v", err)
	}
	if !strings.Contains(err.Error(), "missing.yaml") {
		t.Errorf("error %q should contain config file path", err.Error())
	}
}

func TestLoadInvalidYAML(t *testing.T) {
	p := writeConfigFile(t, ": bad yaml [\n")
	if _, err := Load(p); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestLoadUnknownField(t *testing.T) {
	p := writeConfigFile(t, "wiki_dr: /data/wiki\n")
	if _, err := Load(p); err == nil {
		t.Fatal("expected error for unknown field, got nil")
	}
}

func TestLoadMultipleYAMLDocuments(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\n---\nadapter: markdown\n")
	_, err := Load(p)
	if err == nil {
		t.Fatal("expected error for multiple YAML documents, got nil")
	}
	if !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Errorf("error %q should mention multiple YAML documents", err.Error())
	}
}

func TestConsistencyIntervalEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want int
	}{
		{"zero", "consistency_interval: 0\n", 5},
		{"negative", "consistency_interval: -1\n", 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\n"+tt.yaml)
			cfg, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ConsistencyInterval != tt.want {
				t.Errorf("ConsistencyInterval = %d, want %d", cfg.ConsistencyInterval, tt.want)
			}
		})
	}
}

func TestDefaultConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	got, err := DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".config", "cogvault", "config.yaml")
	if got != want {
		t.Errorf("DefaultConfigPath() = %q, want %q", got, want)
	}
}

func TestSaveWritesTemplateThenNoOp(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := Save(p); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// Save writes DefaultConfig() with empty wiki_dir/db_path, which is not a
	// usable config: Load must reject it until the user fills in absolute paths.
	if _, err := Load(p); err == nil {
		t.Error("Load of freshly-saved template should fail validation (empty wiki_dir)")
	}
	if err := Save(p); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Error("Save should be a no-op when the file already exists")
	}
}

func TestSchemaPath(t *testing.T) {
	cfg := &Config{WikiDir: "/data/wiki"}
	if got := cfg.SchemaPath(); got != "_schema.md" {
		t.Errorf("SchemaPath() = %q, want %q", got, "_schema.md")
	}
}

func TestAllExcluded(t *testing.T) {
	cfg := &Config{
		Exclude:     []string{"a", "b"},
		ExcludeRead: []string{"c"},
	}
	got := cfg.AllExcluded()
	want := []string{"a", "b", "sources/_archived", "c"}
	if len(got) != len(want) {
		t.Fatalf("AllExcluded() = %v, want %v", got, want)
	}
	for i, v := range want {
		if got[i] != v {
			t.Errorf("AllExcluded()[%d] = %q, want %q", i, got[i], v)
		}
	}
}

func TestAllExcludedBothEmpty(t *testing.T) {
	cfg := &Config{
		Exclude:     []string{},
		ExcludeRead: []string{},
	}
	got := cfg.AllExcluded()
	want := []string{"sources/_archived"}
	if len(got) != len(want) {
		t.Fatalf("AllExcluded() = %v, want %v", got, want)
	}
	for i, v := range want {
		if got[i] != v {
			t.Errorf("AllExcluded()[%d] = %q, want %q", i, got[i], v)
		}
	}
}

func TestAllExcludedArchivePathNotDuplicated(t *testing.T) {
	cfg := &Config{
		Exclude:     []string{"a", "sources/_archived"},
		ExcludeRead: []string{"c"},
	}
	got := cfg.AllExcluded()
	want := []string{"a", "sources/_archived", "c"}
	if len(got) != len(want) {
		t.Fatalf("AllExcluded() = %v, want %v", got, want)
	}
	for i, v := range want {
		if got[i] != v {
			t.Errorf("AllExcluded()[%d] = %q, want %q", i, got[i], v)
		}
	}
}

func TestAllExcludedArchivePathNotDuplicatedFromExcludeRead(t *testing.T) {
	cfg := &Config{
		Exclude:     []string{"a"},
		ExcludeRead: []string{"sources/_archived", "c"},
	}
	got := cfg.AllExcluded()
	want := []string{"a", "sources/_archived", "c"}
	if len(got) != len(want) {
		t.Fatalf("AllExcluded() = %v, want %v", got, want)
	}
	for i, v := range want {
		if got[i] != v {
			t.Errorf("AllExcluded()[%d] = %q, want %q", i, got[i], v)
		}
	}
}

func TestAuthConfigValidation(t *testing.T) {
	base := "wiki_dir: /data/wiki\ndb_path: /state/db.db\n"

	t.Run("happy oauth mode with https issuer and public URL", func(t *testing.T) {
		p := writeConfigFile(t, base+"auth:\n  mode: oauth\n  oauth:\n    issuer: https://auth.example.com\n    audience: https://mcp.example.com/mcp\n")
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Auth.Mode != "oauth" {
			t.Errorf("Auth.Mode = %q, want %q", cfg.Auth.Mode, "oauth")
		}
		if cfg.Auth.OAuth.Issuer != "https://auth.example.com" {
			t.Errorf("Auth.OAuth.Issuer = %q, want %q", cfg.Auth.OAuth.Issuer, "https://auth.example.com")
		}
		if cfg.Auth.OAuth.Audience != "https://mcp.example.com/mcp" {
			t.Errorf("Auth.OAuth.Audience = %q, want %q", cfg.Auth.OAuth.Audience, "https://mcp.example.com/mcp")
		}
	})

	t.Run("omitted auth block yields defaults", func(t *testing.T) {
		p := writeConfigFile(t, base)
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Auth.Mode != "none" {
			t.Errorf("Auth.Mode = %q, want %q", cfg.Auth.Mode, "none")
		}
		if cfg.Auth.MaxBodyMB != 4 {
			t.Errorf("Auth.MaxBodyMB = %d, want 4", cfg.Auth.MaxBodyMB)
		}
		if cfg.Auth.MaxStreamSeconds != 3600 {
			t.Errorf("Auth.MaxStreamSeconds = %d, want 3600", cfg.Auth.MaxStreamSeconds)
		}
		if cfg.Auth.OAuth.JWKSTTLSeconds != 900 {
			t.Errorf("Auth.OAuth.JWKSTTLSeconds = %d, want 900", cfg.Auth.OAuth.JWKSTTLSeconds)
		}
	})

	errorTests := []struct {
		name         string
		yaml         string
		wantField    string
		wantKeywords []string
	}{
		{"mode invalid", base + "auth:\n  mode: sometimes\n", "auth.mode", []string{"not supported"}},
		{"oauth mode empty issuer", base + "auth:\n  mode: oauth\n", "auth.oauth.issuer", []string{"empty"}},
		{"oauth issuer http not https", base + "auth:\n  mode: oauth\n  oauth:\n    issuer: http://auth.example.com\n", "auth.oauth.issuer", []string{"https"}},
		{"oauth issuer fails to parse", base + "auth:\n  mode: oauth\n  oauth:\n    issuer: \"https://%zz\"\n", "auth.oauth.issuer", []string{"https"}},
		{"max_body_mb negative", base + "auth:\n  max_body_mb: -1\n", "auth.max_body_mb", []string{"positive"}},
		{"max_stream_seconds negative", base + "auth:\n  max_stream_seconds: -1\n", "auth.max_stream_seconds", []string{"positive"}},
		{"jwks_ttl_seconds negative", base + "auth:\n  oauth:\n    jwks_ttl_seconds: -1\n", "auth.oauth.jwks_ttl_seconds", []string{"positive"}},
	}
	for _, tt := range errorTests {
		t.Run(tt.name, func(t *testing.T) {
			p := writeConfigFile(t, tt.yaml)
			_, err := Load(p)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.wantField) {
				t.Errorf("error %q should contain field %q", msg, tt.wantField)
			}
			for _, kw := range tt.wantKeywords {
				if !strings.Contains(msg, kw) {
					t.Errorf("error %q should contain keyword %q", msg, kw)
				}
			}
		})
	}
}

func TestContainsDotDot(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"a/../b", true},
		{"..", true},
		{"a/b", false},
		{"...", false},
		{"a..b", false},
		{"a/..hidden", false},
	}
	for _, tt := range tests {
		if got := containsDotDot(tt.path); got != tt.want {
			t.Errorf("containsDotDot(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestGitAutoCommitDefaultsOff(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Git.AutoCommit != "off" {
		t.Errorf("Git.AutoCommit = %q, want %q (default)", cfg.Git.AutoCommit, "off")
	}
	if cfg.Git.CommitsOnWrite() {
		t.Error("CommitsOnWrite() = true for default off mode, want false")
	}
	if cfg.Git.CommitsOnIngest() {
		t.Error("CommitsOnIngest() = true for default off mode, want false")
	}
}

func TestGitAutoCommitModes(t *testing.T) {
	tests := []struct {
		mode            string
		commitsOnWrite  bool
		commitsOnIngest bool
	}{
		{"off", false, false},
		{"write", true, false},
		{"write+ingest", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\ngit:\n  auto_commit: "+tt.mode+"\n")
			cfg, err := Load(p)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Git.AutoCommit != tt.mode {
				t.Errorf("Git.AutoCommit = %q, want %q", cfg.Git.AutoCommit, tt.mode)
			}
			if got := cfg.Git.CommitsOnWrite(); got != tt.commitsOnWrite {
				t.Errorf("CommitsOnWrite() = %v, want %v", got, tt.commitsOnWrite)
			}
			if got := cfg.Git.CommitsOnIngest(); got != tt.commitsOnIngest {
				t.Errorf("CommitsOnIngest() = %v, want %v", got, tt.commitsOnIngest)
			}
		})
	}
}

func TestGitAutoCommitInvalidRejected(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\ngit:\n  auto_commit: sometimes\n")
	_, err := Load(p)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "git.auto_commit") {
		t.Errorf("error %q should mention git.auto_commit", msg)
	}
	if !strings.Contains(msg, "not supported") {
		t.Errorf("error %q should say not supported", msg)
	}
}

func TestOpenAIConfigValidation(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  string
	}{
		{"missing model", "backend: openai\n    base_url: http://127.0.0.1:8888/v1\n    max_input_chars: 100", "model"},
		{"missing base url", "backend: openai\n    model: m\n    max_input_chars: 100", "base_url"},
		{"zero limit", "backend: openai\n    model: m\n    base_url: http://127.0.0.1:1/v1\n    max_input_chars: 0", "max_input_chars"},
		{"too large", "backend: openai\n    model: m\n    base_url: http://127.0.0.1:1/v1\n    max_input_chars: 1000001", "max_input_chars"},
		{"non-loopback", "backend: openai\n    model: m\n    base_url: https://example.com/v1\n    max_input_chars: 100", "base_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/src\n    types: [pdf]\nllm:\n  "+strings.ReplaceAll(tt.extra, "\n    ", "\n  ")+"\n")
			_, err := Load(p)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err=%v, want %q", err, tt.want)
			}
		})
	}
}

func TestOpenAIConfigAcceptsMaximumAndPDFOnly(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/src\n    types: [.PDF]\nllm:\n  backend: openai\n  model: m\n  base_url: http://localhost:8888/v1/\n  max_input_chars: 1000000\n")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.MaxInputChars != 1000000 || cfg.Sources[0].Types[0] != "pdf" {
		t.Fatalf("cfg=%+v", cfg)
	}
}

func TestOpenAIConfigAcceptsTextSources(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/src\n    types: [pdf, md, markdown, txt]\nllm:\n  backend: openai\n  model: m\n  base_url: http://localhost:8888/v1\n  max_input_chars: 100\n")
	if _, err := Load(p); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAIConfigRejectsUnsupportedSource(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/src\n    types: [pdf, html]\nllm:\n  backend: openai\n  model: m\n  base_url: http://localhost:8888/v1\n  max_input_chars: 100\n")
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "sources[0].types") || !strings.Contains(err.Error(), "html") {
		t.Fatalf("err=%v", err)
	}
}

// Ingest saves rejected replies in <dir(db_path)>/rejected-replies; a wiki
// rooted there would let them reach the wiki and overwrite wiki files.
func TestConfigRejectsWikiAtRejectedRepliesDir(t *testing.T) {
	p := writeConfigFile(t, "wiki_dir: /state/rejected-replies\ndb_path: /state/db.db\nsources:\n  - path: /data/src\n    types: [pdf]\n")
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "wiki_dir") || !strings.Contains(err.Error(), "rejected replies") {
		t.Fatalf("err=%v", err)
	}
}

func TestOpenAIConfigAPIKeyOnlyForOpenAI(t *testing.T) {
	base := "wiki_dir: /data/wiki\ndb_path: /state/db.db\nsources:\n  - path: /data/src\n    types: [pdf]\nllm:\n"
	cfg, err := Load(writeConfigFile(t, base+"  backend: openai\n  model: m\n  base_url: http://localhost:8888/v1\n  max_input_chars: 100\n  api_key: sk-local\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.APIKey != "sk-local" {
		t.Fatalf("api_key=%q", cfg.LLM.APIKey)
	}
	for _, backend := range []string{"claudecode", "ollama"} {
		_, err := Load(writeConfigFile(t, base+"  backend: "+backend+"\n  api_key: sk-local\n"))
		if err == nil || !strings.Contains(err.Error(), "llm.api_key") {
			t.Fatalf("backend %s: err=%v, want llm.api_key rejection", backend, err)
		}
	}
}
