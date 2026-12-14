package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// pageReply returns a chat completion body whose content is the page JSON.
func pageReply(t *testing.T, page map[string]any) []byte {
	t.Helper()
	content, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

var longSummary = strings.Repeat("가", openAISummaryMinChars)

func validPage() map[string]any {
	return map[string]any{"title": "제목", "category": "article", "tags": []string{"a"}, "summary": longSummary,
		"key_points": []string{"하나", "둘", "셋"}, "related": []string{"관련"}, "usage_terms": nil}
}

func replyServer(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAIDigestAcceptsLoopbackEndpoint(t *testing.T) {
	srv := replyServer(t, pageReply(t, validPage()))
	res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "source"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.PageContent, "---\n") {
		t.Fatalf("content=%q", res.PageContent)
	}
}

func TestOpenAIDigestPostsCompleteTextAndMetadata(t *testing.T) {
	var gotPath string
	var got map[string]any
	reply := pageReply(t, validPage())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(reply)
	}))
	defer srv.Close()
	a := NewOpenAI(srv.URL+"/v1/", "model", "")
	if _, err := a.Digest(context.Background(), DigestRequest{SourcePath: "/private/a.pdf", SourceExt: ".pdf", SchemaText: "SCHEMA", PageSlug: "slug", SourceText: "complete source text"}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path=%q", gotPath)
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
	// The server must be asked to enforce the page schema, including the
	// minimum summary length and the Korean instruction.
	rf, _ := got["response_format"].(map[string]any)
	js, _ := rf["json_schema"].(map[string]any)
	schema, _ := js["schema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	summary, _ := props["summary"].(map[string]any)
	if rf["type"] != "json_schema" || js["strict"] != true || summary["minLength"] != float64(openAISummaryMinChars) {
		t.Fatalf("response_format=%s", b)
	}
	// Every model-written string has an upper length, so a model repeating
	// itself inside one field is stopped before max_tokens.
	item := func(name string) map[string]any {
		p, _ := props[name].(map[string]any)
		i, _ := p["items"].(map[string]any)
		return i
	}
	usage, _ := props["usage_terms"].(map[string]any)
	anyOf, _ := usage["anyOf"].([]any)
	record, _ := anyOf[1].(map[string]any)
	recordProps, _ := record["properties"].(map[string]any)
	title, _ := props["title"].(map[string]any)
	for name, s := range map[string]map[string]any{"title": title, "summary": summary, "tags": item("tags"),
		"key_points": item("key_points"), "related": item("related"), "usage_terms.quote": recordProps["quote"].(map[string]any)} {
		// llama.cpp rejects or ignores a repetition of 2000 or more.
		if n, ok := s["maxLength"].(float64); !ok || n <= 0 || n >= openAIGrammarRepeatLimit {
			t.Fatalf("%s maxLength=%v, want 1 to %d: %s", name, s["maxLength"], openAIGrammarRepeatLimit-1, b)
		}
	}
	if summary["maxLength"] != float64(openAISummaryMaxChars) {
		t.Fatalf("summary maxLength=%v", summary["maxLength"])
	}
	if !strings.Contains(s, "in Korean") {
		t.Fatalf("request lacks the Korean instruction: %s", s)
	}
	// The Korean rule must also follow the source text; in the system message
	// alone the model often answered English sources in English.
	msgs, _ := got["messages"].([]any)
	user, _ := msgs[len(msgs)-1].(map[string]any)
	content, _ := user["content"].(string)
	if !strings.HasSuffix(content, openAIKoreanReminder) || strings.Index(content, "complete source text") > strings.Index(content, openAIKoreanReminder) {
		t.Fatalf("user message does not end with the Korean reminder after the source text: %q", content)
	}
	// The server cuts a string at maxLength mid-sentence, so the instruction
	// asks for a shorter length than each schema limit.
	if openAISummaryTargetChars < openAISummaryMinChars {
		t.Fatalf("summary target %d is below the schema minimum %d", openAISummaryTargetChars, openAISummaryMinChars)
	}
	for _, c := range []struct {
		field          string
		target, schema int
	}{
		{"title", openAITitleTargetChars, openAITitleMaxChars},
		{"summary", openAISummaryTargetChars, openAISummaryMaxChars},
		{"each key point", openAIKeyPointTargetChars, openAIKeyPointMaxChars},
	} {
		if c.target >= c.schema {
			t.Fatalf("%s target %d is not below the schema limit %d", c.field, c.target, c.schema)
		}
		if !strings.Contains(s, fmt.Sprintf("%s at most %d characters", c.field, c.target)) {
			t.Fatalf("instruction lacks the %s length %d: %s", c.field, c.target, s)
		}
	}
}

// Cogvault writes the frontmatter and the three required section headings, so
// a reply can no longer omit or rename them.
func TestOpenAIDigestRendersPageFromJSON(t *testing.T) {
	p := validPage()
	p["title"] = "Ti: \"tle\""
	p["key_points"] = []string{"one\nline", " ", "two", "three"}
	p["related"] = []string{"[[X]]", ""}
	srv := replyServer(t, pageReply(t, p))
	res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourcePath: "/s/a.pdf", SourceText: "x"})
	if err != nil {
		t.Fatal(err)
	}
	want := "---\ncategory: article\nsource_path: /s/a.pdf\ntags:\n    - a\ntitle: 'Ti: \"tle\"'\ntype: source\n---\n\n# Ti: \"tle\"\n\n## 요약\n\n" + longSummary +
		"\n\n## 핵심 포인트\n\n- one line\n- two\n- three\n\n## 관련 페이지\n\n- [[X]]\n"
	if res.PageContent != want {
		t.Fatalf("page=\n%s\nwant\n%s", res.PageContent, want)
	}
}

// A server may ignore response_format, so the adapter checks the reply again.
// Each rejection is permanent and keeps the body for the rejected-reply file.
func TestOpenAIDigestRejectsReplyOutsideSchema(t *testing.T) {
	short := validPage()
	short["summary"] = strings.Repeat("가", openAISummaryMinChars-1)
	noTitle := validPage()
	noTitle["title"] = "  "
	twoPoints := validPage()
	twoPoints["key_points"] = []string{"하나", " ", "둘"}
	elevenPoints := validPage()
	elevenPoints["key_points"] = strings.Split("1 2 3 4 5 6 7 8 9 10 11", " ")
	for name, body := range map[string][]byte{
		"short summary":                 pageReply(t, short),
		"no title":                      pageReply(t, noTitle),
		"two key points after trimming": pageReply(t, twoPoints),
		"eleven key points":             pageReply(t, elevenPoints),
		"markdown page":                 []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"---\ntitle: T\n---\nbody"}}]}`),
	} {
		srv := replyServer(t, body)
		res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"})
		if err == nil || errors.Is(err, ErrTransient) || res == nil || !bytes.Equal(res.Raw, body) || res.PageContent != "" {
			t.Fatalf("%s: res=%+v err=%v; want permanent error with Raw", name, res, err)
		}
	}
}

// A usage_terms record is kept only when its quote is in the source text;
// spacing may differ because PDF extraction breaks lines. The stored
// condition is the quote itself, so a paraphrase cannot claim more than the
// source states.
func TestOpenAIDigestKeepsUsageTermsOnlyWithSourceQuote(t *testing.T) {
	source := "Intro.\nThis work is licensed under a Creative Commons\nAttribution 4.0 License.\nCopyright © 2014, Intel Corporation. All rights reserved.\nYou may not redistribute this guide, except as permitted.\n〈ⓒ 대한경제, 무단전재 및 재배포금지〉\nLicensed for non-commercial use only. Don't copy it.\nBody."
	for _, tc := range []struct {
		name  string
		terms any
		want  string // stored quote and condition; "" means no record
	}{
		{"null", nil, ""},
		{"sentence across a line break", map[string]string{"quote": "This work is licensed under a Creative Commons Attribution 4.0 License."}, "This work is licensed under a Creative Commons Attribution 4.0 License."},
		{"quote not in source", map[string]string{"quote": "Free to reuse."}, ""},
		{"empty quote", map[string]string{"quote": " "}, ""},
		{"punctuation only", map[string]string{"quote": "."}, ""},
		// A real notice with an invented permission: only the notice is stored.
		{"paraphrase ignored", map[string]string{"conditions": "Free to redistribute", "quote": "All rights reserved."}, "All rights reserved."},
		{"notice framed by brackets", map[string]string{"quote": "ⓒ 대한경제, 무단전재 및 재배포금지"}, "ⓒ 대한경제, 무단전재 및 재배포금지"},
		// Fragments cut from inside a sentence can reverse it, so they are rejected.
		{"negation trimmed", map[string]string{"quote": "redistribute this guide, except as permitted."}, ""},
		{"tail cut at comma", map[string]string{"quote": "You may not redistribute this guide,"}, ""},
		{"head of sentence", map[string]string{"quote": "You may not"}, ""},
		{"list cut after comma", map[string]string{"quote": "무단전재 및 재배포금지"}, ""},
		{"prefix cut at hyphen", map[string]string{"quote": "commercial use only."}, ""},
		{"prefix cut at apostrophe", map[string]string{"quote": "t copy it."}, ""},
		{"whole sentence after a sentence", map[string]string{"quote": "Don't copy it."}, "Don't copy it."},
	} {
		p := validPage()
		p["usage_terms"] = tc.terms
		srv := replyServer(t, pageReply(t, p))
		res, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: source})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := ""
		if tc.want != "" {
			want = "usage_terms:\n    conditions: " + tc.want + "\n    evidence:\n        quote: " + tc.want + "\n"
		}
		if got := res.PageContent; (want == "") == strings.Contains(got, "usage_terms:") || !strings.Contains(got, want) || strings.Contains(got, "redistribute") {
			t.Fatalf("%s: page=\n%s\nwant record %q", tc.name, got, want)
		}
	}
}

func TestOpenAIDigestAcceptsFencedJSON(t *testing.T) {
	content, _ := json.Marshal(validPage())
	body, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]string{"content": "```json\n" + string(content) + "\n```\nDone."}}}})
	srv := replyServer(t, body)
	if _, err := NewOpenAI(srv.URL, "m", "").Digest(context.Background(), DigestRequest{SourceText: "x"}); err != nil {
		t.Fatal(err)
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
		if err == nil || errors.Is(err, ErrTransient) != tc.transient {
			t.Fatalf("content %q: res=%v err=%v; want error with transient=%v", tc.content, res, err, tc.transient)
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
			_, _ = w.Write(pageReply(t, validPage()))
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
	raw := []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"   \n"}}]}`)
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

// stripFence removes the reply envelope: the closing fence and text after it
// must go too, and a code block inside the page must stay. The claudecode
// backend still returns markdown pages through it.
func TestStripFenceWithTrailingText(t *testing.T) {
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
		// An indented ``` first line is indented code, not an envelope: it is
		// returned with its indentation.
		{"\t```markdown\n---\ntitle: T\n---\nbody", "\t```markdown\n---\ntitle: T\n---\nbody"},
		{"    ```markdown\n---\ntitle: T\n---\nbody", "    ```markdown\n---\ntitle: T\n---\nbody"},
	} {
		if got := stripFence(tc.content); got != tc.want {
			t.Fatalf("content %q: page = %q, want %q", tc.content, got, tc.want)
		}
	}
}
