package llm

import (
	"context"
	"errors"
	"fmt"
)

type InputMode uint8

const (
	PathInput InputMode = iota
	TextInput
)

// String names the mode for logs: "path" or "text".
func (m InputMode) String() string {
	switch m {
	case PathInput:
		return "path"
	case TextInput:
		return "text"
	}
	return fmt.Sprintf("InputMode(%d)", uint8(m))
}

type DigestRequest struct {
	SourcePath string
	SourceText string
	SchemaText string
	PageSlug   string
	SourceExt  string
}

type DigestResult struct {
	PageContent string
	// Raw is the backend's unmodified reply (HTTP response body or CLI stdout),
	// kept only so a rejected page can be diagnosed. A permanent Digest error
	// may come with a result that carries only Raw.
	Raw []byte
}

type Adapter interface {
	Digest(ctx context.Context, req DigestRequest) (*DigestResult, error)
	Name() string
	InputMode() InputMode
}

// ErrTransient marks failures worth retrying (quota/rate limit, timeout, CLI
// transport, or execution errors). Everything else is a permanent failure.
var ErrTransient = errors.New("transient llm failure")

// ErrRefused signals a provider policy/AUP refusal — terminal under the same
// model, re-attempted only when the configured model changes, and never
// consuming a retry attempt (unlike a permanent failure, which does).
var ErrRefused = errors.New("claude policy refusal")
