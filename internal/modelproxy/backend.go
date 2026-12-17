// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"time"
)

// Backend is a transport-independent provider execution boundary. Implementors
// own provider protocol translation and may use HTTP, an SDK, a local process,
// or another transport internally. Callers must not depend on that transport.
type Backend interface {
	Models(context.Context) (ModelCatalog, error)
	Invoke(context.Context, Invocation) (BackendResponse, error)
	Stream(context.Context, Invocation) (EventStream, error)
}

// BackendMiddleware decorates a Backend with transport-independent policy.
// Middleware is applied in declaration order: the first item is outermost.
type BackendMiddleware func(Backend) Backend

// WrapBackend composes middleware around a backend without prescribing a
// transport. Nil middleware entries are ignored.
func WrapBackend(backend Backend, middleware ...BackendMiddleware) Backend {
	for i := len(middleware) - 1; i >= 0; i-- {
		if middleware[i] != nil {
			backend = middleware[i](backend)
		}
	}
	return backend
}

// ModelCatalog is the provider's normalized model discovery result.
type ModelCatalog struct {
	Models []BackendModel
}

// BackendModel describes a model without provider wire-format fields.
type BackendModel struct {
	ID           string
	DisplayName  string
	ContextLimit int
	OutputLimit  int
	Capabilities []string
	Metadata     map[string]string
}

// Invocation metadata keys used by adapters for client identity propagation.
// They describe semantic client context, not HTTP header names.
const (
	InvocationMetadataOpenCodeUserAgent  = "opencode.user_agent"
	InvocationMetadataOpenCodeSession    = "opencode.session"
	InvocationMetadataOpenCodeSessionID  = "opencode.session_id"
	InvocationMetadataOpenCodeClient     = "opencode.client"
	InvocationMetadataOpenCodeProject    = "opencode.project"
	InvocationMetadataOpenCodeRequest    = "opencode.request"
	InvocationMetadataClientSessionID    = "client.session_id"
)

// ExtensionBag preserves protocol-specific fields without adding them to the
// transport-independent core contract. Values must be JSON-serializable when
// consumed by the OpenAI-compatible adapter; namespaces identify the protocol
// or provider that owns each field.
type ExtensionBag map[string]map[string]any

const ExtensionNamespaceOpenAICompatible = "openai_compatible"

// Invocation is the normalized input to a model backend. ReplaySafe must be
// explicitly set before middleware may transparently replay the invocation.
type Invocation struct {
	Model      string
	Messages   []BackendMessage
	Tools      []ToolDefinition
	Options    GenerationOptions
	ReplaySafe bool
	Metadata   map[string]string
	Extensions ExtensionBag
}

// BackendMessage is one role-bearing conversation item. ToolCallID associates
// a tool-role response with the assistant call that requested it; ToolCalls
// preserves assistant tool calls in conversation history.
type BackendMessage struct {
	Role       string
	Name       string
	ToolCallID string
	ToolCalls  []ToolCall
	Parts      []InputPart
	Extensions ExtensionBag
}

// InputPart is a transport-neutral input modality.
type InputPart struct {
	Kind     PartKind
	Text     string
	URI      string
	MIMEType string
	Data       []byte
	Extensions ExtensionBag
}

// ResponsePart is a transport-neutral output modality.
type ResponsePart struct {
	Kind     PartKind
	Text     string
	ToolCall   *ToolCall
	URI        string
	MIMEType   string
	Data       []byte
	Extensions ExtensionBag
}

// PartKind identifies the semantic content of an input or output part.
type PartKind string

const (
	PartText  PartKind = "text"
	PartImage PartKind = "image"
	PartAudio PartKind = "audio"
	PartVideo PartKind = "video"
	PartFile     PartKind = "file"
	PartToolCall PartKind = "tool_call"
)

// ToolDefinition describes a callable tool independently of a provider's
// request schema.
type ToolDefinition struct {
	Type           string
	Name           string
	Description    string
	Parameters     map[string]any
	Extensions     ExtensionBag
	ToolExtensions ExtensionBag
}

// ToolCall is a normalized tool invocation returned by a backend.
type ToolCall struct {
	ID                 string
	Name               string
	Arguments          string
	Extensions         ExtensionBag
	FunctionExtensions ExtensionBag
}

// GenerationOptions contains provider-neutral generation controls.
type GenerationOptions struct {
	MaxOutputTokens     int
	MaxCompletionTokens int
	Temperature         *float64
	TopP                *float64
	Stop                []string
	Seed                *int64
	N                   *int
	FrequencyPenalty    *float64
	PresencePenalty     *float64
	LogitBias           map[string]int
	User                string
	ResponseFormat      map[string]any
	Logprobs            *bool
	TopLogprobs         *int
	StreamOptions       map[string]any
	ReasoningEffort     string
	ToolChoice          *ToolChoice
	ParallelToolCalls   *bool
	ServiceTier         string
	Store               *bool
	Metadata            map[string]any
}

// ToolChoice is the normalized Chat Completions tool-selection policy. Mode
// must be auto, none, required, or function; Name is required only for function.
type ToolChoice struct {
	Mode string
	Name string
}

// BackendChoice is one independently indexed completion choice.
type BackendChoice struct {
	Index             int
	Parts             []ResponsePart
	FinishReason      string
	Refusal           string
	Logprobs          any
	Extensions        ExtensionBag
	MessageExtensions ExtensionBag
}

// BackendResponse is a complete normalized model response. Parts and
// FinishReason remain aliases for the first choice for simple single-choice
// callers; Choices preserves every provider-returned choice.
type BackendResponse struct {
	ID                string
	Model             string
	Created           int64
	Object            string
	SystemFingerprint string
	ServiceTier       string
	Choices           []BackendChoice
	Parts             []ResponsePart
	Usage             TokenUsage
	FinishReason      string
	Metadata          map[string]string
	Extensions        ExtensionBag
}

// TokenUsage records normalized token accounting.
type TokenUsage struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Extensions   ExtensionBag
}

// ProviderErrorKind classifies a normalized provider failure.
type ProviderErrorKind string

const (
	ProviderErrorInvalidRequest ProviderErrorKind = "invalid_request"
	ProviderErrorNotFound       ProviderErrorKind = "not_found"
	ProviderErrorBackendFault   ProviderErrorKind = "backend_fault"
	ProviderErrorAuthentication ProviderErrorKind = "authentication"
	ProviderErrorRateLimited    ProviderErrorKind = "rate_limited"
	ProviderErrorServerError    ProviderErrorKind = "server_error"
	ProviderErrorUnavailable    ProviderErrorKind = "unavailable"
	ProviderErrorTimeout        ProviderErrorKind = "timeout"
	ProviderErrorProtocol       ProviderErrorKind = "protocol"
	ProviderErrorInternal       ProviderErrorKind = "internal"
)

// ProviderError is the normalized error returned by Backend.Invoke and
// delivered by StreamFailed. Retryable is a classification hint; middleware
// must also enforce replay-safety, cancellation, and its own retry budget.
type ProviderError struct {
	Kind       ProviderErrorKind
	Message    string
	Retryable  bool
	RetryAfter time.Duration
	Cause      error
	Metadata   map[string]string
	Extensions ExtensionBag
}

func (e ProviderError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Kind != "" {
		return string(e.Kind)
	}
	return "provider error"
}

func (e ProviderError) Unwrap() error {
	return e.Cause
}

// EventStream exposes normalized events after stream setup succeeds. Provider
// failures are StreamFailed events, not Recv errors. Exactly one terminal
// StreamCompleted or StreamFailed event is followed by io.EOF. Non-EOF Recv
// errors are reserved for local stream-consumption failures and cancellation.
// Close must be safe to call concurrently with Recv and must unblock any
// in-flight Recv promptly. Callers use Close to stop a blocked receive when
// abandoning a stream or when the request context is canceled.
// CommitAwareEventStream lets a caller tell retry middleware that it is
// committing downstream output. Call Commit before writing/flushing the bytes
// that commit the response (for example, an SSE keepalive). After Commit, a
// later provider failure is terminal even if no content delta arrived.
type CommitAwareEventStream interface {
	Commit()
}

type EventStream interface {
	Recv() (StreamEvent, error)
	Close() error
}

// StreamEvent is a normalized provider event. Backend implementations in
// other packages can implement the marker, but should emit the event shapes
// defined here rather than leaking provider wire-format types.
type StreamEvent interface {
	IsStreamEvent()
}

// StreamFrameMetadata preserves the SSE framing fields associated with an
// event. Retry is the provider's raw retry field in milliseconds.
type StreamFrameMetadata struct {
	Event string
	ID    string
	Retry string
}

// StreamStarted carries response identity and response-level metadata before
// output deltas, when known.
type StreamStarted struct {
	ID                string
	Model             string
	Created           int64
	Object            string
	SystemFingerprint string
	ServiceTier       string
	Metadata          map[string]string
	Extensions        ExtensionBag
	Frame             StreamFrameMetadata
}

func (StreamStarted) IsStreamEvent() {}

// StreamContentDelta carries incremental content. Index is the completion
// choice index, not the content-part index.
type StreamContentDelta struct {
	Index           int
	Part            ResponsePart
	Logprobs        any
	Extensions      ExtensionBag
	DeltaExtensions ExtensionBag
	Frame           StreamFrameMetadata
}

func (StreamContentDelta) IsStreamEvent() {}

// StreamToolCallDelta carries an incremental tool-call update. Index is the
// tool-call index within ChoiceIndex.
type StreamToolCallDelta struct {
	Index              int
	ChoiceIndex        int
	ID                 string
	Name               string
	ArgumentsDelta     string
	FunctionExtensions ExtensionBag
	ToolCallExtensions ExtensionBag
	DeltaExtensions    ExtensionBag
	Logprobs           any
	Extensions         ExtensionBag
	Frame              StreamFrameMetadata
}

func (StreamToolCallDelta) IsStreamEvent() {}

// StreamUsageUpdate carries updated cumulative usage information.
type StreamUsageUpdate struct {
	Usage      TokenUsage
	Extensions ExtensionBag
	Frame      StreamFrameMetadata
}

func (StreamUsageUpdate) IsStreamEvent() {}

// StreamNotice reports a nonterminal provider condition. It does not complete
// the stream and must not be interpreted as permission to retry automatically.
type StreamNotice struct {
	Error ProviderError
	Frame StreamFrameMetadata
}

func (StreamNotice) IsStreamEvent() {}

// StreamFailed is the terminal provider-declared failure event.
type StreamFailed struct {
	Error ProviderError
	Frame StreamFrameMetadata
}

func (StreamFailed) IsStreamEvent() {}

// StreamChoiceCompletion records the terminal finish reason for one choice.
type StreamChoiceCompletion struct {
	Index        int
	FinishReason string
	Logprobs     any
	Extensions   ExtensionBag
}

// StreamCompleted is the terminal successful completion event.
type StreamCompleted struct {
	FinishReason string
	Usage        TokenUsage
	Choices      []StreamChoiceCompletion
	Extensions   ExtensionBag
	Frame        StreamFrameMetadata
}

func (StreamCompleted) IsStreamEvent() {}

// IsProviderError reports whether err is or wraps a normalized ProviderError.
func IsProviderError(err error) (ProviderError, bool) {
	var providerErr ProviderError
	if errors.As(err, &providerErr) {
		return providerErr, true
	}
	var providerErrPointer *ProviderError
	if errors.As(err, &providerErrPointer) && providerErrPointer != nil {
		return *providerErrPointer, true
	}
	return ProviderError{}, false
}
