package ingest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teslamint/cogvault/internal/llm"
)

// An indented ``` first line is indented code, not an envelope, through the
// real adapter and checkPage: the reply is rejected, not unwrapped.
func TestIndentedFirstLineFenceIsNotAnEnvelope(t *testing.T) {
	for _, content := range []string{
		"\t```markdown\n---\ntitle: T\n---\nbody",
		"    ```markdown\n---\ntitle: T\n---\nbody",
	} {
		raw, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": content}}}})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(raw) }))
		res, err := llm.NewOpenAI(srv.URL, "m", "").Digest(context.Background(), llm.DigestRequest{SourceText: "x"})
		srv.Close()
		if err != nil {
			t.Fatalf("%q: digest: %v", content, err)
		}
		if _, _, _, err := checkPage(res.PageContent); err == nil {
			t.Fatalf("%q: page %q accepted, want rejection", content, res.PageContent)
		}
	}
}

const quotedHeadlineTitle = `"명태균, 과장은 좀 있지만... 오세훈, 운이 좋다" 김영선 전 의원`

func TestParsePageRepairsTitleThatIsNotValidYAML(t *testing.T) {
	// A headline that starts with a quote makes the model emit a quoted scalar
	// followed by more text, which YAML rejects. The title is recovered verbatim.
	content := "---\ntitle: " + quotedHeadlineTitle + "\ntype: source\nsource_path: \"/a.pdf\"\n---\n\n## 요약\n본문\n"
	fm, title, body, ok := parsePage(content)
	if !ok {
		t.Fatal("parsePage rejected a repairable title")
	}
	if title != quotedHeadlineTitle {
		t.Fatalf("title = %q, want %q", title, quotedHeadlineTitle)
	}
	if fm["type"] != "source" || fm["source_path"] != "/a.pdf" {
		t.Fatalf("other fields lost: %v", fm)
	}
	if !strings.Contains(string(body), "## 요약") {
		t.Fatalf("body lost: %q", body)
	}
}

func TestCheckPageReportsWhyAPageIsRejected(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"yaml error outside title", "---\ntitle: ok\ntags: [a\n---\nbody\n", "frontmatter YAML"},
		{"no frontmatter", "# heading\nbody\n", "missing frontmatter or title"},
		// Not a repair target: the fenced block does not start with ---.
		{"preamble before fenced non-page", "Here it is:\n```markdown\n# T\nbody\n```\n", "missing frontmatter or title"},
		// Not a repair target: an indented ``` line is indented code, not a fence
		// that could open the page.
		{"four-space indented opener", "Here it is:\n    ```markdown\n---\ntitle: T\n---\nbody\n", "missing frontmatter or title"},
		{"tab indented opener", "Here it is:\n\t```markdown\n---\ntitle: T\n---\nbody\n", "missing frontmatter or title"},
		// Not a repair target: no heading after the blank line, so the
		// frontmatter end is unknown.
		{"unclosed frontmatter without heading", "---\ntitle: T\n\nbody\n", "missing frontmatter or title"},
		// Not a repair target: `#tag` is not an ATX heading, so the line after
		// the blank line may still be frontmatter.
		{"hashtag after blank line", "---\ntitle: T\n\n#tag\nusage_terms: invalid\n", "missing frontmatter or title"},
		{"seven hashes after blank line", "---\ntitle: T\n\n####### x\n", "missing frontmatter or title"},
		// Not a repair target: "# note" is an ATX heading in Markdown but also a
		// YAML comment, so keys after it may still be frontmatter; closing before
		// it would move usage_terms out of the validated metadata.
		{"heading-like comment then a key", "---\ntitle: T\n\n# note\nusage_terms: invalid\n\n## Summary\nbody\n", "missing frontmatter or title"},
		{"two heading-like comments then a key", "---\ntitle: T\n\n# a\n\n## b\nusage_terms: invalid\n\n## Summary\nbody\n", "missing frontmatter or title"},
		{"indented code hash after blank line", "---\ntitle: T\n\n    # x\n", "missing frontmatter or title"},
		// Not a repair target: a later --- may be the real close, so the
		// heading-like line after the blank line may be a YAML comment.
		{"blank line then later delimiter", "---\ntitle: T\n\n# note\ntags: [a\n---\nbody\n", "frontmatter YAML"},
		// Not a repair target: a reply that starts with --- is never unwrapped,
		// so a fenced example in its body cannot replace the page.
		{"fenced example in a broken page", "---\ntitle: [bad\ntags: [a\n---\n```\n---\ntitle: Example\n---\n```\n", "frontmatter YAML"},
		// A reply that ends at an opening fence has nothing inside it; it is
		// rejected, never a panic that would stop the run.
		{"preamble then bare fence at end", "preamble\n```markdown", "missing frontmatter or title"},
		{"preamble then fence and blank lines", "preamble\n```\n\n\n", "missing frontmatter or title"},
		{"no title", "---\ntype: source\n---\nbody\n", "missing frontmatter or title"},
		{"blank title", "---\ntitle: \"  \"\n---\nbody\n", "missing frontmatter or title"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := checkPage(tt.content)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("checkPage error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

// Shapes seen in local-model replies on 2026-12-03 (synthetic content).
func TestCheckPageRepairsEnvelope(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"filename line then fence", "`slug.md`\n\n```markdown\n---\ntitle: \"Here's T\"\ntype: source\n---\n\n# T\n\n## Summary\nbody\n```"},
		{"preamble sentence then fence", "Here is the page:\n```\n---\ntitle: T\ntype: source\n---\n\n## Summary\nbody\n```\n"},
		{"unclosed frontmatter", "---\ntitle: \"T\"\ntype: source\ncategory: reference\n\n## Summary\nbody\n\n## Links\n<!-- none -->"},
		{"preamble, fence, and unclosed frontmatter", "`slug.md`\n```markdown\n---\ntitle: T\ntype: source\n\n## Summary\nbody\n```"},
		{"text after the closing fence", "Here:\n```markdown\n---\ntitle: T\ntype: source\n---\n\n## Summary\nbody\n```\nDone."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fm, title, body, err := checkPage(tt.content)
			if err != nil {
				t.Fatalf("checkPage: %v", err)
			}
			if title != "Here's T" && title != "T" {
				t.Fatalf("title = %q", title)
			}
			if fm["type"] != "source" {
				t.Fatalf("fm = %v", fm)
			}
			b := string(body)
			if !strings.Contains(b, "## Summary") || strings.Contains(b, "```") || strings.Contains(b, "slug.md") || strings.Contains(b, "type: source") || strings.Contains(b, "Done.") {
				t.Fatalf("body = %q", b)
			}
		})
	}
}

// A code block inside the page is kept whole: with an even number of fence
// lines after the opening fence the outer block is unclosed, so nothing is cut.
func TestCheckPageUnwrapKeepsInnerCodeBlock(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"closed outer, text after":    {"Here:\n```markdown\n---\ntitle: T\n---\n\n## Code\n```go\nx := 1\n```\n\n## End\ntail\n```\nDone.", "\n## Code\n```go\nx := 1\n```\n\n## End\ntail"},
		"unclosed outer, inner block": {"Here:\n```markdown\n---\ntitle: T\n---\n\n## A\n```go\nx\n```\n\n## B\ntail", "\n## A\n```go\nx\n```\n\n## B\ntail"},
	} {
		_, _, body, err := checkPage(tc.content)
		if err != nil || string(body) != tc.want {
			t.Fatalf("%s: body = %q err=%v, want %q", name, body, err, tc.want)
		}
	}
}
