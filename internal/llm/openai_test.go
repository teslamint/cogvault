package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInputModesAndSourceText(t *testing.T) {
	if NewClaudeCode("claude", "").InputMode() != PathInput {
		t.Fatal("ClaudeCode must use path input")
	}
	if NewOllama("http://localhost:11434", "m").InputMode() != PathInput {
		t.Fatal("Ollama must use path input")
	}
	if NewOpenAI("http://127.0.0.1:1/v1", "m", "").InputMode() != TextInput {
		t.Fatal("OpenAI must use text input")
	}
}

type countingRoundTripper struct {
	calls int
}

func (rt *countingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	rt.calls++
	return nil, errors.New("unexpected outbound request")
}

func TestOpenAIDigestRejectsRemoteEndpointBeforeRequest(t *testing.T) {
	rt := &countingRoundTripper{}
	a := NewOpenAI("http://203.0.113.10/v1", "m", "")
	a.client.Transport = rt

	_, err := a.Digest(context.Background(), DigestRequest{SourceText: "source"})
	if err == nil {
		t.Fatal("expected remote endpoint rejection")
	}
	if rt.calls != 0 {
		t.Fatalf("outbound requests=%d, want 0", rt.calls)
	}
}

func TestOpenAIDigestAcceptsLoopbackEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"# Page"}}]}`))
	}))
	defer srv.Close()

	res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "source"})
	if err != nil {
		t.Fatal(err)
	}
	if res.PageContent != "# Page" {
		t.Fatalf("content=%q", res.PageContent)
	}
}

func TestOpenAIDigestPostsCompleteTextAndMetadata(t *testing.T) {
	var gotPath string
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"```markdown\\n# Page\\n```\"}}]}"))
	}))
	defer srv.Close()
	a := NewOpenAI(srv.URL+"/v1/", "model", "")
	res, err := a.Digest(context.Background(), DigestRequest{SourcePath: "/private/a.pdf", SourceExt: ".pdf", SchemaText: "SCHEMA", PageSlug: "slug", SourceText: "complete source text"})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path=%q", gotPath)
	}
	if res.PageContent != "# Page" {
		t.Fatalf("content=%q", res.PageContent)
	}
	b, _ := json.Marshal(got)
	s := string(b)
	if !strings.Contains(s, "complete source text") || !strings.Contains(s, "/private/a.pdf") || !strings.Contains(s, "SCHEMA") || !strings.Contains(s, "slug") {
		t.Fatalf("request missing fields: %s", s)
	}
	if strings.Contains(s, "Read the PDF file at path") {
		t.Fatalf("request contains path-read instruction: %s", s)
	}
	// Unbounded reasoning ran past Strata's 300 s gateway wall and produced no page.
	if got["reasoning_effort"] != "none" {
		t.Fatalf("reasoning_effort=%v", got["reasoning_effort"])
	}
	if n, ok := got["max_tokens"].(float64); !ok || n != 16384 {
		t.Fatalf("max_tokens=%v, want 16384", got["max_tokens"])
	}
}

func TestOpenAIDigestTruncatedOutputPermanent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"---\ntitle: Cut\n---\n\n## 요약\n\nhalf"}}]}`))
	}))
	defer srv.Close()
	res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
	if err == nil || errors.Is(err, ErrTransient) {
		t.Fatalf("res=%v err=%v; want permanent error", res, err)
	}
}

// A small local model sometimes answers with a fake cancellation notice instead
// of a page; the same request succeeds on a later try, so it must not consume
// one of the bounded permanent attempts.
func TestOpenAIDigestCancellationNoticeTransient(t *testing.T) {
	for _, tc := range []struct {
		content   string
		transient bool
	}{
		{"(canceled by you mid-generation. Sorry!)\n", true},
		{"(cancelled by you mid-task.)", true},
		{"(cancelled by you mid-conversation.)", true},
		{"(cancelled)", true},
		{"```\n(Cancelled by you mid-task.)\n```", true},
		// Observed 2026-12-02: an echoed instruction paragraph, then the notice.
		{"(You are acting as the `wiki_write` tool. You must output ONLY the complete markdown file content for a valid wiki page,\n\n(cancelled by you mid-task)", true},
		// Observed 2026-12-03: the notice continues with a fixed second sentence.
		{"(canceled by you mid-turn. You may have said stop or taken an action that interfered with the generation of tokens.)", true},
		// Any other text after the notice is not the observed notice; it must
		// stay permanent so it consumes attempts instead of retrying forever.
		{"(canceled by you mid-turn. The page body follows below.)", false},
		{"## Summary\nbody\n\n(canceled by you mid-turn. Here is more.)", false},
		// The second sentence requires the "by you mid-<word>." part before it.
		{"(canceled You may have said stop or taken an action that interfered with the generation of tokens.)", false},
		{"(canceled by you mid-turn You may have said stop or taken an action that interfered with the generation of tokens.)", false},
		{"---\ntitle: Notes\n---\n\n(cancelled by you mid-task.)", false},
		{"The talk was (cancelled by you mid-task.) and resumed.", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": tc.content}}}})
			_, _ = w.Write(body)
		}))
		res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
		srv.Close()
		if tc.transient && (err == nil || !errors.Is(err, ErrTransient)) {
			t.Fatalf("content %q: res=%v err=%v; want transient error", tc.content, res, err)
		}
		if !tc.transient && err != nil {
			t.Fatalf("content %q: err=%v; want page returned unchanged", tc.content, err)
		}
	}
}

// The echoed paragraph can be long; the error (stored as the ledger's
// last_error) must quote only the notice line.
func TestOpenAIDigestCancellationErrorQuotesOnlyNotice(t *testing.T) {
	echo := strings.Repeat("You are acting as the wiki_write tool. ", 200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": echo + "\n\n(cancelled by you mid-task)"}}}})
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	_, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourcePath: "/x.pdf", SourceText: "x"})
	if err == nil || !errors.Is(err, ErrTransient) {
		t.Fatalf("err=%v; want transient", err)
	}
	if strings.Contains(err.Error(), "wiki_write") || !strings.Contains(err.Error(), `"(cancelled by you mid-task)"`) {
		t.Fatalf("err=%q; want only the notice line quoted", err)
	}
}

func TestOpenAIHTTPClassification(t *testing.T) {
	for _, tc := range []struct {
		code      int
		transient bool
	}{{408, true}, {429, true}, {500, true}, {503, true}, {400, false}, {404, false}} {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(`{"error":{"message":"bad"}}`))
			}))
			defer srv.Close()
			_, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
			if err == nil || errors.Is(err, ErrTransient) != tc.transient {
				t.Fatalf("err=%v transient=%v", err, tc.transient)
			}
		})
	}
}

func TestOpenAIUnloadedModelMessageTransient(t *testing.T) {
	for _, msg := range []string{"No model loaded. Call POST /inference/load first.", "model is not loaded"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"` + msg + `"}}`))
		}))
		_, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
		srv.Close()
		if err == nil || !errors.Is(err, ErrTransient) {
			t.Fatalf("message %q err=%v", msg, err)
		}
	}
}

func TestOpenAIRejectsMissingSourceText(t *testing.T) {
	a := NewOpenAI("http://127.0.0.1:1/v1", "m", "")
	_, err := a.Digest(context.Background(), DigestRequest{SourcePath: "/x.pdf"})
	if err == nil {
		t.Fatal("expected missing source text error")
	}
}

func TestOpenAIReady(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path=%s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m","loaded":true}]}`))
	}))
	defer srv.Close()
	if err := CheckOpenAIReady(context.Background(), srv.URL+"/v1/", "m", ""); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAIRequestsSendBearerOnlyWhenKeySet(t *testing.T) {
	for _, key := range []string{"", "sk-local"} {
		var auths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auths = append(auths, r.Header.Get("Authorization"))
			if r.URL.Path == "/v1/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"# Page"}}]}`))
		}))
		if err := CheckOpenAIReady(context.Background(), srv.URL+"/v1", "m", key); err != nil {
			t.Fatal(err)
		}
		if _, err := NewOpenAI(srv.URL+"/v1", "m", key).Digest(context.Background(), DigestRequest{SourceText: "x"}); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		want := ""
		if key != "" {
			want = "Bearer " + key
		}
		if len(auths) != 2 || auths[0] != want || auths[1] != want {
			t.Fatalf("key=%q Authorization=%q, want %q on both requests", key, auths, want)
		}
	}
}

func TestOpenAIReadyMissingOrUnloaded(t *testing.T) {
	for _, body := range []string{`{"data":[{"id":"other"}]}`, `{"data":[{"id":"m","loaded":false}]}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		err := CheckOpenAIReady(context.Background(), srv.URL+"/v1", "m", "")
		srv.Close()
		if err == nil {
			t.Fatal("expected readiness error")
		}
	}
}

func TestOpenAICanonicalURLAndRedirectDisabled(t *testing.T) {
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected = true
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"bad"}}]}`))
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	_, err := NewOpenAI(redir.URL+"/v1/", "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
	if err == nil || redirected {
		t.Fatalf("redirect should fail without follow-on request: err=%v redirected=%v", err, redirected)
	}
}

func TestOpenAIReadyDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := CheckOpenAIReady(ctx, srv.URL, "m", ""); err == nil || !errors.Is(err, ErrTransient) {
		t.Fatalf("err=%v", err)
	}
}

// The deadline can expire after the headers arrive, while the model is still
// generating the body (observed 2026-12-02 on a slowed local server). Any
// failure while reading the body is retried, so it must not consume an
// attempt. A short body is used because a test deadline can also expire
// before the headers, which is the transport path.
func TestOpenAIDigestBodyReadFailureTransient(t *testing.T) {
	srv := truncatedBodyServer(t)
	_, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
	if err == nil || !errors.Is(err, ErrTransient) || !strings.Contains(err.Error(), "read response") {
		t.Fatalf("err=%v; want transient read-response error", err)
	}
}

// truncatedBodyServer sends 200 headers and part of a declared body, then
// closes the connection, so the client fails while reading the body.
func truncatedBodyServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A reply with no usable choice is permanent, but its body is returned with
// the error so ingest can save it for diagnosis.
func TestOpenAIDigestNoUsableChoiceKeepsRaw(t *testing.T) {
	raw := []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"` + "```\\n```" + `"}}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(raw) }))
	defer srv.Close()
	res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
	if err == nil || errors.Is(err, ErrTransient) || !strings.Contains(err.Error(), "no usable response choice") {
		t.Fatalf("err=%v; want permanent no-usable-choice error", err)
	}
	if res == nil || !bytes.Equal(res.Raw, raw) || res.PageContent != "" {
		t.Fatalf("res=%+v; want only Raw set to the response body", res)
	}
}

// The opening fence is the first line, so the adapter strips the envelope and
// ingest never sees it: the closing fence and text after it must go too, and
// a code block inside the page must stay.
func TestOpenAIDigestStripsFenceWithTrailingText(t *testing.T) {
	for _, tc := range []struct{ content, want string }{
		{"```markdown\n---\ntitle: T\n---\n\n## S\nbody\n```\nDone.", "---\ntitle: T\n---\n\n## S\nbody"},
		{"```markdown\n---\ntitle: T\n---\n\n```go\nx\n```\ntail\n```\nDone.", "---\ntitle: T\n---\n\n```go\nx\n```\ntail"},
		{"```markdown\n---\ntitle: T\n---\n\n```go\nx\n```\ntail", "---\ntitle: T\n---\n\n```go\nx\n```\ntail"},
		{"```\n---\ntitle: T\n---\nbody\n```", "---\ntitle: T\n---\nbody"},
		// A longer inner fence holds a shorter one as content; the outer block
		// is never closed, so nothing after the inner block is cut.
		{"`````markdown\n---\ntitle: T\n---\n````text\n```\nexample\n````\n## Important\nqualification", "---\ntitle: T\n---\n````text\n```\nexample\n````\n## Important\nqualification"},
		// A bare inner block (no info string) is paired; the odd bare fence closes.
		{"```\n---\ntitle: T\n---\n```\nplain\n```\ntail\n```\nDone.", "---\ntitle: T\n---\n```\nplain\n```\ntail"},
		// Unclosed outer around a bare inner block: two bare fences, so nothing is cut.
		{"```\n---\ntitle: T\n---\n```\nplain\n```\ntail", "---\ntitle: T\n---\n```\nplain\n```\ntail"},
		// A bare fence shorter than the opener is content, not the close.
		{"````\n---\ntitle: T\n---\nbody\n```\nkept", "---\ntitle: T\n---\nbody\n```\nkept"},
		// Inside a ````-block, a bare ``` is content and does not end it; the
		// ```` that does end it is followed by the real close.
		{"```\n---\ntitle: T\n---\n````text\n```\nx\n````\nafter\n```\nDone.", "---\ntitle: T\n---\n````text\n```\nx\n````\nafter"},
		// An info-string fence opens an inner block, so the bare fence after it
		// closes that block, not the page; the following bare fence is the close.
		{"```\n---\ntitle: T\n---\n```go\nx\n```\nafter\n```\nDone.", "---\ntitle: T\n---\n```go\nx\n```\nafter"},
		// A fence indented four spaces is indented code, not a fence, so it
		// cannot close the unclosed outer block.
		{"```\n---\ntitle: T\n---\nbody\n    ```\n## Important\nqualification", "---\ntitle: T\n---\nbody\n    ```\n## Important\nqualification"},
		// A leading tab is indentation to column 4 too.
		{"```\n---\ntitle: T\n---\nbody\n\t```\n## Important\nqualification", "---\ntitle: T\n---\nbody\n\t```\n## Important\nqualification"},
		// Up to three spaces still make a fence.
		{"```\n---\ntitle: T\n---\nbody\n   ```\nDone.", "---\ntitle: T\n---\nbody"},
	} {
		body, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": tc.content}}}})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
		res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
		srv.Close()
		if err != nil || res.PageContent != tc.want {
			t.Fatalf("content %q: page = %q err=%v, want %q", tc.content, res.PageContent, err, tc.want)
		}
	}
}
