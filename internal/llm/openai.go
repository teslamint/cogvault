package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	openAIReadyTimeout = 10 * time.Second
	openAIResponseCap  = 1 << 20
	// openAIMaxTokens bounds one page. Observed pages used 600-1,300 tokens,
	// but long sources reached a 4,096 cap (2026-12-04); an unbounded
	// reasoning model generated 40,000 tokens without a page.
	openAIMaxTokens = 16384
	// openAISummaryMinChars is the shortest summary the response schema
	// accepts. Without it the local model wrote 124-character summaries for
	// multi-page sources (2026-12-04 eval).
	openAISummaryMinChars = 400
	// The key-point range the response schema asks for.
	openAIMinKeyPoints, openAIMaxKeyPoints = 3, 10
	// Upper string lengths, in characters, in the response schema. A
	// strict-schema server closes a string at its maxLength, so a model that
	// repeats itself inside one field stops growing that field. The limits
	// bound characters, not tokens: they cap the page near 12,300 characters,
	// which usually fits max_tokens but is not a guaranteed token bound. One
	// 98-page source hit the 16,384 cap once (2026-12-06) and the same request
	// later finished in 679 tokens; one json-page-v1 summary repeated a
	// sentence to 14,570 characters. In 648 json-page-v1 pages the 99th
	// percentiles were title 138, summary 1,220, key point 252, and related 94
	// characters (2026-12-14). Every limit stays below
	// openAIGrammarRepeatLimit.
	openAITitleMaxChars    = 300
	openAISummaryMaxChars  = openAIGrammarRepeatLimit - 1
	openAIKeyPointMaxChars = 500
	openAITagMaxChars      = 100
	openAIRelatedMaxChars  = 200
	openAIQuoteMaxChars    = openAIGrammarRepeatLimit - 1
	// openAIGrammarRepeatLimit is llama.cpp's MAX_REPETITION_THRESHOLD. A
	// schema string becomes char{min,max}; llama.cpp b8635075 rejects the
	// whole grammar at max >= 2000, and current master treats max > 2000 as
	// unbounded, so a larger maxLength fails every request or is ignored.
	openAIGrammarRepeatLimit = 2000
	// Lengths the instruction asks for. The server cuts a string at its
	// maxLength without ending the sentence, so the model is asked to stop
	// well before it: with no stated length, a key point that copied source
	// sentences was cut mid-word at 500 characters (2026-12-14 replay).
	openAITitleTargetChars    = 150
	openAISummaryTargetChars  = 1500
	openAIKeyPointTargetChars = 300
	// OpenAIOutputContract identifies the structured reply format. It is part
	// of the digest profile, so a change retries items that failed under the
	// previous format.
	OpenAIOutputContract = "json-page-v1"
)

type OpenAI struct {
	baseURL string
	model   string
	apiKey  string
	client  *http.Client
}

// NewOpenAI builds the adapter. A non-empty apiKey is sent as a bearer token.
func NewOpenAI(baseURL, model, apiKey string, opts ...Option) *OpenAI {
	ao := adapterOptions{timeout: defaultTimeout}
	for _, opt := range opts {
		opt(&ao)
	}
	if ao.timeout <= 0 {
		ao.timeout = defaultTimeout
	}
	return &OpenAI{
		baseURL: canonicalBaseURL(baseURL),
		model:   model,
		apiKey:  apiKey,
		client: &http.Client{
			Timeout:       ao.timeout,
			CheckRedirect: disableRedirects,
		},
	}
}

func (o *OpenAI) Name() string { return "openai" }

func (o *OpenAI) InputMode() InputMode { return TextInput }

func (o *OpenAI) Digest(ctx context.Context, req DigestRequest) (*DigestResult, error) {
	if err := validateLoopbackURL(o.baseURL); err != nil {
		return nil, fmt.Errorf("llm.Digest %s: %w", req.SourcePath, err)
	}
	if strings.TrimSpace(req.SourceText) == "" {
		return nil, fmt.Errorf("llm.Digest %s: source text is required", req.SourcePath)
	}
	body := map[string]any{
		"model": o.model,
		"messages": []map[string]string{
			{"role": "system", "content": req.SchemaText + openAIReplyInstruction},
			{"role": "user", "content": "Source path: " + req.SourcePath + "\nPage slug: " + req.PageSlug + "\nSource text:\n" + req.SourceText + openAIKoreanReminder},
		},
		"stream":           false,
		"reasoning_effort": "none",
		"max_tokens":       openAIMaxTokens,
		"response_format": map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "source_page", "strict": true, "schema": openAIPageSchema},
		},
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("llm.Digest %s: %w", req.SourcePath, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/chat/completions", bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("llm.Digest %s: %w", req.SourcePath, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setBearer(httpReq, o.apiKey)
	resp, err := o.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("llm.Digest %s: %w: %w", req.SourcePath, err, ErrTransient)
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, openAIResponseCap+1))
	if readErr != nil {
		// The deadline can expire after the headers, while the body is still
		// being generated; like a transport error, that is worth retrying.
		return nil, fmt.Errorf("llm.Digest %s: read response: %w: %w", req.SourcePath, readErr, ErrTransient)
	}
	if len(respBody) > openAIResponseCap {
		return nil, fmt.Errorf("llm.Digest %s: response exceeds %d bytes", req.SourcePath, openAIResponseCap)
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("llm.Digest %s: HTTP %d: %w", req.SourcePath, resp.StatusCode, ErrTransient)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(respBody, &e)
		message := strings.ToLower(e.Error.Message)
		if strings.Contains(message, "no model loaded") || strings.Contains(message, "model is not loaded") {
			return nil, fmt.Errorf("llm.Digest %s: %s: %w", req.SourcePath, e.Error.Message, ErrTransient)
		}
		return nil, fmt.Errorf("llm.Digest %s: HTTP %d", req.SourcePath, resp.StatusCode)
	}
	var result struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("llm.Digest %s: parse response: %w", req.SourcePath, err)
	}
	for _, choice := range result.Choices {
		if choice.FinishReason == "length" {
			// Permanent, so a source whose page never fits does not retry on
			// every run. The same request can also fit on a later try.
			return nil, fmt.Errorf("llm.Digest %s: output reached max_tokens %d", req.SourcePath, openAIMaxTokens)
		}
		content := stripFence(choice.Message.Content)
		if content == "" {
			continue
		}
		var reply openAIPage
		if err := json.Unmarshal([]byte(content), &reply); err != nil {
			if notice, ok := cancellationReply(content); ok {
				// Retrying the same request produced a page, so it costs no attempt.
				return nil, fmt.Errorf("llm.Digest %s: model replied with a cancellation notice %q: %w", req.SourcePath, notice, ErrTransient)
			}
			return &DigestResult{Raw: respBody}, fmt.Errorf("llm.Digest %s: reply is not the page JSON: %v", req.SourcePath, err)
		}
		page, err := reply.render(req)
		if err != nil {
			return &DigestResult{Raw: respBody}, fmt.Errorf("llm.Digest %s: %w", req.SourcePath, err)
		}
		return &DigestResult{PageContent: page, Raw: respBody}, nil
	}
	// Permanent, but the body goes back with the error so ingest can save it.
	return &DigestResult{Raw: respBody}, fmt.Errorf("llm.Digest %s: no usable response choice", req.SourcePath)
}

var openAIReplyInstruction = "\n\nOutput ONLY a JSON object matching the response schema; cogvault writes the frontmatter and the section headings from it. " +
	"title: the source document's own title. summary: the text of the 요약 section, 3 to 6 sentences. key_points: the items of the 핵심 포인트 section. " +
	"related: topics of related wiki pages. usage_terms: null unless the source text explicitly states a license, copyright notice, or usage condition for itself; " +
	"then copy that exact sentence from the source text into quote. Never infer usage terms. " +
	fmt.Sprintf("Lengths: title at most %d characters, summary at most %d characters, each key point at most %d characters; ", openAITitleTargetChars, openAISummaryTargetChars, openAIKeyPointTargetChars) +
	"write key points in your own words instead of copying source sentences. " +
	"Write title, summary, key_points, and related in Korean, even when the source is in another language; keep names, code, and quoted terms as written."

// openAIKoreanReminder repeats the Korean rule after the source text. With the
// rule only in the system message, 93 of 651 wiki summaries were not Korean,
// mostly from English sources (20% under 20,000 characters, 50% over 200,000).
// In a replay of 15 sources x 3 runs (2026-12-14), 12 sources chosen for
// non-Korean summaries went from 1 to 12 with mostly Korean summaries, and
// the 3 Korean controls stayed Korean. Translating the title instead reached
// 5 of 12.
const openAIKoreanReminder = "\n\n---\n위 원문을 바탕으로 JSON을 작성하세요. 원문이 영어나 다른 언어여도 title, summary, key_points, related는 반드시 한국어로 쓰세요. 고유명사, 코드, 인용한 용어는 원문 그대로 둡니다."

var openAIPageSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"title":      map[string]any{"type": "string", "minLength": 1, "maxLength": openAITitleMaxChars},
		"category":   map[string]any{"type": "string", "enum": []string{"article", "legal", "reference"}},
		"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string", "maxLength": openAITagMaxChars}, "maxItems": 10},
		"summary":    map[string]any{"type": "string", "minLength": openAISummaryMinChars, "maxLength": openAISummaryMaxChars},
		"key_points": map[string]any{"type": "array", "items": map[string]any{"type": "string", "maxLength": openAIKeyPointMaxChars}, "minItems": openAIMinKeyPoints, "maxItems": openAIMaxKeyPoints},
		"related":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "maxLength": openAIRelatedMaxChars}, "maxItems": 10},
		"usage_terms": map[string]any{"anyOf": []any{
			map[string]any{"type": "null"},
			map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"quote": map[string]any{"type": "string", "maxLength": openAIQuoteMaxChars}},
				"required":             []string{"quote"},
				"additionalProperties": false,
			},
		}},
	},
	"required":             []string{"title", "category", "tags", "summary", "key_points", "related", "usage_terms"},
	"additionalProperties": false,
}

type openAIPage struct {
	Title      string   `json:"title"`
	Category   string   `json:"category"`
	Tags       []string `json:"tags"`
	Summary    string   `json:"summary"`
	KeyPoints  []string `json:"key_points"`
	Related    []string `json:"related"`
	UsageTerms *struct {
		Quote string `json:"quote"`
	} `json:"usage_terms"`
}

// render builds the source page. The server enforces the schema, but the
// reply is checked again because a server may ignore response_format.
func (p openAIPage) render(req DigestRequest) (string, error) {
	title := strings.TrimSpace(p.Title)
	summary := strings.TrimSpace(p.Summary)
	switch {
	case title == "":
		return "", fmt.Errorf("reply has no title")
	case utf8.RuneCountInString(summary) < openAISummaryMinChars:
		return "", fmt.Errorf("reply summary has %d characters, want at least %d", utf8.RuneCountInString(summary), openAISummaryMinChars)
	case len(nonEmpty(p.KeyPoints)) < openAIMinKeyPoints || len(nonEmpty(p.KeyPoints)) > openAIMaxKeyPoints:
		return "", fmt.Errorf("reply has %d key points, want %d to %d", len(nonEmpty(p.KeyPoints)), openAIMinKeyPoints, openAIMaxKeyPoints)
	}
	fm := map[string]any{"title": title, "type": "source", "source_path": req.SourcePath}
	switch p.Category {
	case "article", "legal", "reference":
		fm["category"] = p.Category
	}
	if tags := nonEmpty(p.Tags); len(tags) > 0 {
		fm["tags"] = tags
	}
	// Only a whole sentence or notice found in the source is kept, and it is
	// also the stored condition: a model-written paraphrase can claim more
	// than the quote (a real "All rights reserved" with an invented reuse
	// permission), and the model filled terms the source never states
	// (2026-12-04 eval).
	if t := p.UsageTerms; t != nil {
		if quote := collapseSpace(t.Quote); standaloneIn(collapseSpace(req.SourceText), quote) {
			fm["usage_terms"] = map[string]any{"conditions": quote, "evidence": map[string]any{"quote": quote}}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n## 요약\n\n%s\n\n## 핵심 포인트\n\n", title, summary)
	for _, k := range nonEmpty(p.KeyPoints) {
		fmt.Fprintf(&b, "- %s\n", k)
	}
	b.WriteString("\n## 관련 페이지\n\n")
	for _, r := range nonEmpty(p.Related) {
		fmt.Fprintf(&b, "- [[%s]]\n", strings.Trim(r, "[] "))
	}
	meta, err := yaml.Marshal(fm)
	if err != nil {
		return "", fmt.Errorf("encode frontmatter: %w", err)
	}
	return "---\n" + string(meta) + "---\n\n" + b.String(), nil
}

// nonEmpty returns the trimmed, non-blank items on one line each.
func nonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s = strings.Join(strings.Fields(s), " "); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func collapseSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// standaloneIn reports whether quote occurs in text as a whole unit: it
// starts at the text start or after a boundary mark, and ends at a boundary
// mark or the text end. A fragment cut from inside a sentence can reverse it
// ("redistribute." from "You may not redistribute."), so it is not accepted.
// A comma is not a boundary, because a list cut after one drops its verb.
func standaloneIn(text, quote string) bool {
	if strings.TrimFunc(quote, isQuoteBoundary) == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(text[from:], quote)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(quote)
		before, _ := utf8.DecodeLastRuneInString(strings.TrimRight(text[:start], " "))
		after, _ := utf8.DecodeRuneInString(strings.TrimLeft(text[end:], " "))
		last, _ := utf8.DecodeLastRuneInString(quote)
		startOK := strings.TrimSpace(text[:start]) == "" || isQuoteBoundary(before)
		endOK := strings.TrimSpace(text[end:]) == "" || isQuoteBoundary(after) || isSentenceEnd(last)
		if startOK && endOK {
			return true
		}
		from = start + 1
	}
}

// isQuoteBoundary is punctuation that ends a sentence or frames a notice.
// Commas, hyphens, and apostrophes are not boundaries: a cut there drops a
// verb or a negation ("non-commercial" → "commercial", "don't" → "t").
func isQuoteBoundary(r rune) bool {
	return strings.ContainsRune(".!?。:;()[]{}<>〈〉《》「」『』\"“”|•·", r)
}

func isSentenceEnd(r rune) bool { return strings.ContainsRune(".!?。", r) }

// cancellationNotice matches a line that only claims the generation was
// cancelled, as observed from a local model: "(canceled by you mid-generation.
// Sorry!)", "(cancelled by you mid-task.)", "(cancelled by you
// mid-conversation.)", and "(cancelled)".
var cancellationNotice = regexp.MustCompile(`(?i)^\(cancel{1,2}ed(?: by you mid-[a-z]+)?\.?(?: sorry!?)?\)$`)

// cancellationNoticeLong matches the one observed notice with a second
// sentence: "(canceled by you mid-turn. You may have said stop or taken an
// action that interfered with the generation of tokens.)". The "by you
// mid-<word>." part is required here, and no other second sentence is
// accepted: other text stays a permanent failure, so it consumes attempts
// instead of retrying forever.
var cancellationNoticeLong = regexp.MustCompile(`(?i)^\(cancel{1,2}ed by you mid-[a-z]+\. you may have said stop or taken an action that interfered with the generation of tokens\.\)$`)

// cancellationReply returns the notice line of a non-JSON reply that ends in a
// cancellation notice and has no frontmatter: the whole reply is the notice, or
// the model echoed its instructions first. A server that ignores
// response_format can still send it. Only the line is returned, so the stored
// error stays short. A page with frontmatter that ends in the notice, or text
// that mentions it inside a line, is not a cancellation.
func cancellationReply(reply string) (string, bool) {
	if strings.HasPrefix(reply, "---") {
		return "", false
	}
	last := strings.TrimSpace(reply[strings.LastIndex(reply, "\n")+1:])
	return last, cancellationNotice.MatchString(last) || cancellationNoticeLong.MatchString(last)
}

func CheckOpenAIReady(ctx context.Context, baseURL, model, apiKey string) error {
	if err := validateLoopbackURL(baseURL); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, openAIReadyTimeout)
	defer cancel()
	client := &http.Client{CheckRedirect: disableRedirects}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, canonicalBaseURL(baseURL)+"/models", nil)
	if err != nil {
		return fmt.Errorf("openai readiness: %w", err)
	}
	setBearer(req, apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("openai readiness: %w: %w", err, ErrTransient)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, openAIResponseCap+1))
	if err != nil {
		return fmt.Errorf("openai readiness: read response: %w", err)
	}
	if len(body) > openAIResponseCap {
		return fmt.Errorf("openai readiness: response exceeds %d bytes", openAIResponseCap)
	}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return fmt.Errorf("openai readiness: HTTP %d: %w", resp.StatusCode, ErrTransient)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("openai readiness: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Data []struct {
			ID     string `json:"id"`
			Loaded *bool  `json:"loaded"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("openai readiness: parse response: %w", err)
	}
	for _, m := range result.Data {
		if m.ID != model {
			continue
		}
		if m.Loaded != nil && !*m.Loaded {
			return fmt.Errorf("openai model %q is not loaded: %w", model, ErrTransient)
		}
		return nil
	}
	return fmt.Errorf("openai model %q is not listed", model)
}

func disableRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func canonicalBaseURL(raw string) string { return strings.TrimRight(raw, "/") }

func setBearer(req *http.Request, apiKey string) {
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func validateLoopbackURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("openai base_url: must be an http loopback API root")
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("openai base_url: must be an http loopback API root")
	}
	return nil
}

var _ Adapter = (*OpenAI)(nil)
