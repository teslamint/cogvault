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
)

const (
	openAIReadyTimeout = 10 * time.Second
	openAIResponseCap  = 1 << 20
	// openAIMaxTokens bounds one page. Observed pages used 600-1,300 tokens,
	// but long sources reached a 4,096 cap (2026-12-04); an unbounded
	// reasoning model generated 40,000 tokens without a page.
	openAIMaxTokens = 16384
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
			{"role": "system", "content": req.SchemaText + "\n\nOutput ONLY a markdown wiki page (no preamble)."},
			{"role": "user", "content": "Source path: " + req.SourcePath + "\nPage slug: " + req.PageSlug + "\nSource text:\n" + req.SourceText},
		},
		"stream":           false,
		"reasoning_effort": "none",
		"max_tokens":       openAIMaxTokens,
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
			// Deterministic for the same input and cap, so it must consume an attempt.
			return nil, fmt.Errorf("llm.Digest %s: output reached max_tokens %d", req.SourcePath, openAIMaxTokens)
		}
		if page := stripFence(choice.Message.Content); page != "" {
			if notice, ok := cancellationReply(page); ok {
				// Retrying the same request produced a page, so it costs no attempt.
				return nil, fmt.Errorf("llm.Digest %s: model replied with a cancellation notice %q: %w", req.SourcePath, notice, ErrTransient)
			}
			return &DigestResult{PageContent: page, Raw: respBody}, nil
		}
	}
	// Permanent, but the body goes back with the error so ingest can save it.
	return &DigestResult{Raw: respBody}, fmt.Errorf("llm.Digest %s: no usable response choice", req.SourcePath)
}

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

// cancellationReply returns the notice line of a reply that ends in a
// cancellation notice and has no frontmatter: the whole reply is the notice, or
// the model echoed its instructions first. Only the line is returned, so the
// stored error stays short. A page with frontmatter that ends in the notice, or
// text that mentions it inside a line, is not a cancellation.
func cancellationReply(page string) (string, bool) {
	if strings.HasPrefix(page, "---") {
		return "", false
	}
	last := strings.TrimSpace(page[strings.LastIndex(page, "\n")+1:])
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
