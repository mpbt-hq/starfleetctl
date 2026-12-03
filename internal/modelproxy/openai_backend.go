// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenAIBackendConfig configures the generic OpenAI-compatible HTTP adapter.
// The supplied client is used as-is; request contexts bound unary calls while
// streams may run for the full model turn.
type OpenAIBackendConfig struct {
	BaseURL     string
	APIKey      string
	Client      *http.Client
	OpenCodeZen bool
	UserAgent   string
}

// OpenAIBackend implements Backend using /models and /chat/completions.
type OpenAIBackend struct {
	baseURL     string
	apiKey      string
	client      *http.Client
	openCodeZen bool
	userAgent   string
}

// NewOpenAIBackend creates an HTTP adapter. BaseURL may include a version
// prefix such as /v1, but must be an absolute HTTP(S) URL.
func NewOpenAIBackend(cfg OpenAIBackendConfig) (*OpenAIBackend, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("modelproxy: parse backend URL: %w", err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("modelproxy: backend URL must be an absolute HTTP(S) URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("modelproxy: backend URL must not contain a query or fragment")
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	return &OpenAIBackend{
		baseURL: baseURL, apiKey: cfg.APIKey, client: client,
		openCodeZen: cfg.OpenCodeZen, userAgent: cfg.UserAgent,
	}, nil
}

// OpenCodeZenBackend applies the OpenCode Zen request identity and tool-gate
// translation while retaining the transport-independent Backend contract.
type OpenCodeZenBackend struct {
	*OpenAIBackend
}

// NewOpenCodeZenBackend creates an OpenAI-compatible backend with the Zen
// identity headers and required tool-gate transformation enabled.
func NewOpenCodeZenBackend(cfg OpenAIBackendConfig) (*OpenCodeZenBackend, error) {
	cfg.OpenCodeZen = true
	backend, err := NewOpenAIBackend(cfg)
	if err != nil {
		return nil, err
	}
	return &OpenCodeZenBackend{OpenAIBackend: backend}, nil
}

func (b *OpenAIBackend) newRequest(ctx context.Context, method, path string, body []byte, inv *Invocation) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if b.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	if b.openCodeZen && inv != nil {
		b.applyOpenCodeZenHeaders(req, *inv)
	}
	return req, nil
}

func (b *OpenAIBackend) applyOpenCodeZenHeaders(req *http.Request, inv Invocation) {
	metadata := inv.Metadata
	get := func(key string) string {
		if metadata == nil {
			return ""
		}
		return metadata[key]
	}
	userAgent := get(InvocationMetadataOpenCodeUserAgent)
	if userAgent == "" || !strings.HasPrefix(userAgent, "opencode/") || !strings.Contains(userAgent, "ai-sdk/provider-utils/") {
		userAgent = b.userAgent
		if userAgent == "" {
			userAgent = defaultOpenCodeZenUserAgent
		}
	}
	req.Header.Set("User-Agent", userAgent)

	session := get(InvocationMetadataOpenCodeSessionID)
	if session == "" {
		session = get(InvocationMetadataOpenCodeSession)
	}
	if session == "" {
		session = get(InvocationMetadataClientSessionID)
	}
	if session != "" {
		req.Header.Set("x-opencode-session", session)
		req.Header.Set("x-opencode-session-id", session)
	}
	client := get(InvocationMetadataOpenCodeClient)
	if client == "" {
		client = "cli"
	}
	req.Header.Set("x-opencode-client", client)
	project := get(InvocationMetadataOpenCodeProject)
	if project == "" {
		project = "global"
	}
	req.Header.Set("x-opencode-project", project)
	if requestID := get(InvocationMetadataOpenCodeRequest); requestID != "" {
		req.Header.Set("x-opencode-request", requestID)
	}
}

func (b *OpenAIBackend) marshalChatRequest(inv Invocation, streaming bool) ([]byte, error) {
	wire, err := openAIRequest(inv, streaming)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	body, err = mergeOpenAIExtensionObject(body, inv.Extensions, "model", "messages", "tools", "stream")
	if err != nil {
		return nil, err
	}
	if b.openCodeZen {
		body, err = ensureZenTools(body)
		if err != nil {
			return nil, fmt.Errorf("modelproxy: prepare OpenCode Zen request: %w", err)
		}
	}
	return body, nil
}

type openAIModelList struct {
	Data []struct {
		ID            string            `json:"id"`
		Object        string            `json:"object"`
		Created       int64             `json:"created"`
		OwnedBy       string            `json:"owned_by"`
		DisplayName   string            `json:"display_name"`
		Label         string            `json:"label"`
		Name          string            `json:"name"`
		ContextLimit  int               `json:"context_length"`
		Context       int               `json:"context"`
		ContextWindow int               `json:"context_window"`
		OutputLimit   int               `json:"max_output_tokens"`
		Output        int               `json:"output"`
		Capabilities  []string          `json:"capabilities"`
		Caps          []string          `json:"caps"`
		Metadata      map[string]string `json:"metadata"`
	} `json:"data"`
}

// Models discovers and normalizes the provider's model catalog.
func (b *OpenAIBackend) Models(ctx context.Context) (ModelCatalog, error) {
	req, err := b.newRequest(ctx, http.MethodGet, "/models", nil, nil)
	if err != nil {
		return ModelCatalog{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return ModelCatalog{}, normalizeTransportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ModelCatalog{}, readProviderHTTPError(resp)
	}
	var wire openAIModelList
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&wire); err != nil {
		return ModelCatalog{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode model catalog", Cause: err}
	}
	catalog := ModelCatalog{Models: make([]BackendModel, 0, len(wire.Data))}
	for _, model := range wire.Data {
		if model.ID == "" {
			continue
		}
		displayName := model.DisplayName
		if displayName == "" {
			displayName = model.Label
		}
		if displayName == "" {
			displayName = model.Name
		}
		contextLimit := model.ContextLimit
		if contextLimit == 0 {
			contextLimit = model.ContextWindow
		}
		if contextLimit == 0 {
			contextLimit = model.Context
		}
		outputLimit := model.OutputLimit
		if outputLimit == 0 {
			outputLimit = model.Output
		}
		capabilities := model.Capabilities
		if len(capabilities) == 0 {
			capabilities = model.Caps
		}
		metadata := cloneStringMap(model.Metadata)
		if model.Object != "" {
			metadata["object"] = model.Object
		}
		if model.OwnedBy != "" {
			metadata["owned_by"] = model.OwnedBy
		}
		if model.Created != 0 {
			metadata["created"] = strconv.FormatInt(model.Created, 10)
		}
		catalog.Models = append(catalog.Models, BackendModel{
			ID: model.ID, DisplayName: displayName,
			ContextLimit: contextLimit, OutputLimit: outputLimit,
			Capabilities: append([]string(nil), capabilities...), Metadata: metadata,
		})
	}
	return catalog, nil
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

type openAIChatRequest struct {
	Model               string          `json:"model"`
	Messages            []openAIMessage `json:"messages"`
	Tools               []openAITool    `json:"tools,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                []string        `json:"stop,omitempty"`
	Seed                *int64          `json:"seed,omitempty"`
	N                   *int            `json:"n,omitempty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty     *float64        `json:"presence_penalty,omitempty"`
	LogitBias           map[string]int  `json:"logit_bias,omitempty"`
	User                string          `json:"user,omitempty"`
	ResponseFormat      map[string]any  `json:"response_format,omitempty"`
	Logprobs            *bool           `json:"logprobs,omitempty"`
	TopLogprobs         *int            `json:"top_logprobs,omitempty"`
	StreamOptions       map[string]any  `json:"stream_options,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	ToolChoice          any             `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
	ServiceTier         string          `json:"service_tier,omitempty"`
	Store               *bool           `json:"store,omitempty"`
	Metadata            map[string]any  `json:"metadata,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Name       string           `json:"name,omitempty"`
	Content    any              `json:"content,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	Extensions ExtensionBag     `json:"-"`
}

func (m openAIMessage) MarshalJSON() ([]byte, error) {
	type plain openAIMessage
	body, err := json.Marshal(plain(m))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, m.Extensions)
}

type openAIContentPart struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	ImageURL   *openAIImageURL `json:"image_url,omitempty"`
	Extensions ExtensionBag    `json:"-"`
}

func (p openAIContentPart) MarshalJSON() ([]byte, error) {
	type plain openAIContentPart
	body, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, p.Extensions)
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAITool struct {
	Type     string              `json:"type"`
	Function openAIToolDefinition `json:"function"`
}

type openAIToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Extensions  ExtensionBag   `json:"-"`
}

func (t openAIToolDefinition) MarshalJSON() ([]byte, error) {
	type plain openAIToolDefinition
	body, err := json.Marshal(plain(t))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, t.Extensions)
}

type openAIToolCall struct {
	ID         string             `json:"id,omitempty"`
	Type       string             `json:"type,omitempty"`
	Index      int                `json:"index,omitempty"`
	Function   openAIFunctionCall `json:"function"`
	Extensions ExtensionBag       `json:"-"`
}

func (c openAIToolCall) MarshalJSON() ([]byte, error) {
	type plain openAIToolCall
	body, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, c.Extensions)
}

type openAIFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

func mergeOpenAIExtensionObject(body []byte, extensions ExtensionBag, reservedKeys ...string) ([]byte, error) {
	values := extensions[ExtensionNamespaceOpenAICompatible]
	if len(values) == 0 {
		return body, nil
	}
	reserved := make(map[string]struct{}, len(reservedKeys))
	for _, key := range reservedKeys {
		reserved[key] = struct{}{}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	for key, value := range values {
		if _, blocked := reserved[key]; blocked {
			continue
		}
		if _, exists := fields[key]; exists {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("modelproxy: encode OpenAI extension %q: %w", key, err)
		}
		fields[key] = encoded
	}
	return json.Marshal(fields)
}

func encodeOpenAIToolChoice(choice *ToolChoice) (any, error) {
	if choice == nil {
		return nil, nil
	}
	switch choice.Mode {
	case "auto", "none", "required":
		if choice.Name != "" {
			return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "tool choice name is only valid for function mode"}
		}
		return choice.Mode, nil
	case "function":
		if strings.TrimSpace(choice.Name) == "" {
			return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "function tool choice requires a name"}
		}
		return map[string]any{
			"type": "function",
			"function": map[string]string{"name": choice.Name},
		}, nil
	default:
		return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: fmt.Sprintf("unsupported tool choice mode %q", choice.Mode)}
	}
}

func openAIRequest(inv Invocation, stream bool) (openAIChatRequest, error) {
	if strings.TrimSpace(inv.Model) == "" {
		return openAIChatRequest{}, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "model is required"}
	}
	toolChoice, err := encodeOpenAIToolChoice(inv.Options.ToolChoice)
	if err != nil {
		return openAIChatRequest{}, err
	}
	out := openAIChatRequest{
		Model: inv.Model, Stream: stream, MaxTokens: inv.Options.MaxOutputTokens,
		MaxCompletionTokens: inv.Options.MaxCompletionTokens,
		Temperature: inv.Options.Temperature, TopP: inv.Options.TopP,
		Stop: append([]string(nil), inv.Options.Stop...), Seed: inv.Options.Seed,
		N: inv.Options.N, FrequencyPenalty: inv.Options.FrequencyPenalty,
		PresencePenalty: inv.Options.PresencePenalty, LogitBias: inv.Options.LogitBias,
		User: inv.Options.User, ResponseFormat: inv.Options.ResponseFormat,
		Logprobs: inv.Options.Logprobs, TopLogprobs: inv.Options.TopLogprobs,
		StreamOptions: inv.Options.StreamOptions, ReasoningEffort: inv.Options.ReasoningEffort,
		ToolChoice: toolChoice, ParallelToolCalls: inv.Options.ParallelToolCalls,
		ServiceTier: inv.Options.ServiceTier, Store: inv.Options.Store, Metadata: inv.Options.Metadata,
	}
	for _, message := range inv.Messages {
		wire := openAIMessage{Role: message.Role, Name: message.Name, ToolCallID: message.ToolCallID, Extensions: message.Extensions}
		for _, call := range message.ToolCalls {
			wire.ToolCalls = append(wire.ToolCalls, openAIToolCall{
				ID: call.ID, Type: "function", Extensions: call.Extensions,
				Function: openAIFunctionCall{Name: call.Name, Arguments: call.Arguments},
			})
		}
		content, err := encodeOpenAIInputParts(message.Parts)
		if err != nil {
			return openAIChatRequest{}, err
		}
		wire.Content = content
		out.Messages = append(out.Messages, wire)
	}
	for _, tool := range inv.Tools {
		out.Tools = append(out.Tools, openAITool{
			Type: "function",
			Function: openAIToolDefinition{Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters, Extensions: tool.Extensions},
		})
	}
	return out, nil
}

func encodeOpenAIInputParts(parts []InputPart) (any, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	if len(parts) == 1 && parts[0].Kind == PartText && len(parts[0].Extensions[ExtensionNamespaceOpenAICompatible]) == 0 {
		return parts[0].Text, nil
	}
	encoded := make([]openAIContentPart, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case PartText:
			encoded = append(encoded, openAIContentPart{Type: "text", Text: part.Text, Extensions: part.Extensions})
		case PartImage:
			imageURL := part.URI
			if imageURL == "" && len(part.Data) > 0 && part.MIMEType != "" {
				imageURL = "data:" + part.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(part.Data)
			}
			if imageURL == "" {
				return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "image part requires a URI or data with MIME type"}
			}
			encoded = append(encoded, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: imageURL}, Extensions: part.Extensions})
		default:
			values := part.Extensions[ExtensionNamespaceOpenAICompatible]
			if len(values) == 0 {
				return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: fmt.Sprintf("OpenAI-compatible adapter does not support input part kind %q without an extension payload", part.Kind)}
			}
			typeName := string(part.Kind)
			if value, ok := values["type"].(string); ok && value != "" {
				typeName = value
			}
			encoded = append(encoded, openAIContentPart{Type: typeName, Extensions: part.Extensions})
		}
	}
	return encoded, nil
}

// Invoke performs one non-streaming chat completion.
func (b *OpenAIBackend) Invoke(ctx context.Context, inv Invocation) (BackendResponse, error) {
	body, err := b.marshalChatRequest(inv, false)
	if err != nil {
		return BackendResponse{}, err
	}
	req, err := b.newRequest(ctx, http.MethodPost, "/chat/completions", body, &inv)
	if err != nil {
		return BackendResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return BackendResponse{}, normalizeTransportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BackendResponse{}, readProviderHTTPError(resp)
	}
	var result openAIChatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&result); err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode chat completion", Cause: err}
	}
	out := BackendResponse{ID: result.ID, Model: result.Model, Usage: normalizeOpenAIUsage(result.Usage)}
	if len(result.Choices) > 0 {
		choice := result.Choices[0]
		out.FinishReason = choice.FinishReason
		parts, err := decodeOpenAIContent(choice.Message.Content)
		if err != nil {
			return BackendResponse{}, err
		}
		out.Parts = append(out.Parts, parts...)
		for _, call := range choice.Message.ToolCalls {
			out.Parts = append(out.Parts, ResponsePart{Kind: PartToolCall, ToolCall: &ToolCall{
				ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments,
			}})
		}
	}
	return out, nil
}

type openAIChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   json.RawMessage `json:"content"`
			ToolCalls []openAIToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage openAIUsage `json:"usage"`
}

type openAIUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

func normalizeOpenAIUsage(usage openAIUsage) TokenUsage {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	return TokenUsage{InputTokens: usage.PromptTokens, OutputTokens: usage.CompletionTokens, TotalTokens: total}
}

func decodeOpenAIContent(raw json.RawMessage) ([]ResponsePart, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if text == "" {
			return nil, nil
		}
		return []ResponsePart{{Kind: PartText, Text: text}}, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content", Cause: err}
	}
	out := make([]ResponsePart, 0, len(parts))
	for _, part := range parts {
		if part.Type == "text" {
			out = append(out, ResponsePart{Kind: PartText, Text: part.Text})
		}
	}
	return out, nil
}

func normalizeTransportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ProviderError{Kind: ProviderErrorTimeout, Message: err.Error(), Retryable: true, Cause: err}
	}
	return ProviderError{Kind: ProviderErrorUnavailable, Message: err.Error(), Retryable: true, Cause: err}
}

func readProviderHTTPError(resp *http.Response) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	message := strings.TrimSpace(string(body))
	var wire struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &wire) == nil && wire.Error.Message != "" {
		message = wire.Error.Message
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	kind := ProviderErrorProtocol
	retryable := false
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		kind = ProviderErrorAuthentication
	case resp.StatusCode == http.StatusTooManyRequests:
		kind, retryable = ProviderErrorRateLimited, true
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusGatewayTimeout:
		kind, retryable = ProviderErrorTimeout, true
	case resp.StatusCode >= 500:
		kind, retryable = ProviderErrorUnavailable, true
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		kind = ProviderErrorInvalidRequest
	}
	metadata := map[string]string{"http_status": strconv.Itoa(resp.StatusCode)}
	if wire.Error.Type != "" {
		metadata["provider_type"] = wire.Error.Type
	}
	if wire.Error.Code != "" {
		metadata["provider_code"] = wire.Error.Code
	}
	providerErr := ProviderError{
		Kind: kind, Message: message, Retryable: retryable,
		RetryAfter: parseOpenAIRetryAfter(resp.Header.Get("Retry-After")), Metadata: metadata,
	}
	if readErr != nil {
		providerErr.Cause = readErr
	}
	return providerErr
}

func parseOpenAIRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

func normalizeOpenAIStreamError(message, providerType, code string) ProviderError {
	kind := ProviderErrorProtocol
	retryable := false
	switch providerType {
	case "rate_limit_error":
		kind, retryable = ProviderErrorRateLimited, true
	case "server_error":
		kind, retryable = ProviderErrorUnavailable, true
	case "timeout_error":
		kind, retryable = ProviderErrorTimeout, true
	case "authentication_error", "permission_error":
		kind = ProviderErrorAuthentication
	case "invalid_request_error":
		kind = ProviderErrorInvalidRequest
	}
	metadata := make(map[string]string)
	if providerType != "" {
		metadata["provider_type"] = providerType
	}
	if code != "" {
		metadata["provider_code"] = code
	}
	return ProviderError{Kind: kind, Message: message, Retryable: retryable, Metadata: metadata}
}

// Stream opens an OpenAI-compatible SSE completion. HTTP/setup errors are
// returned synchronously; subsequent provider and transport failures are
// delivered as terminal StreamFailed events.
func (b *OpenAIBackend) Stream(ctx context.Context, inv Invocation) (EventStream, error) {
	body, err := b.marshalChatRequest(inv, true)
	if err != nil {
		return nil, err
	}
	req, err := b.newRequest(ctx, http.MethodPost, "/chat/completions", body, &inv)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, normalizeTransportError(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		providerErr := readProviderHTTPError(resp)
		_ = resp.Body.Close()
		return nil, providerErr
	}
	return &openAIEventStream{body: resp.Body, scanner: newSSEScanner(resp.Body), ctx: ctx}, nil
}

func newSSEScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	return scanner
}

type openAIEventStream struct {
	body         io.ReadCloser
	scanner      *bufio.Scanner
	ctx          context.Context
	pending      []StreamEvent
	terminal     bool
	started      bool
	finishReason string
	usage        TokenUsage
	closeOnce    sync.Once
}

func (s *openAIEventStream) Close() error {
	var err error
	s.closeOnce.Do(func() { err = s.body.Close() })
	return err
}

func (s *openAIEventStream) Recv() (StreamEvent, error) {
	for {
		if len(s.pending) > 0 {
			event := s.pending[0]
			s.pending = s.pending[1:]
			return event, nil
		}
		if s.terminal {
			return nil, io.EOF
		}
		data, err := s.nextFrame()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil, s.ctx.Err()
			}
			s.terminal = true
			if errors.Is(err, io.EOF) {
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "stream ended before [DONE]"}}, nil
			}
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "read provider stream", Retryable: true, Cause: err}}, nil
		}
		if data == "[DONE]" {
			s.terminal = true
			return StreamCompleted{FinishReason: s.finishReason, Usage: s.usage}, nil
		}
		if event, ok := s.decodeFrame(data); ok {
			return event, nil
		}
	}
}

func (s *openAIEventStream) nextFrame() (string, error) {
	var data []string
	for s.scanner.Scan() {
		line := strings.TrimSuffix(s.scanner.Text(), "\r")
		if line == "" {
			if len(data) > 0 {
				return strings.Join(data, "\n"), nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			value := strings.TrimPrefix(line, "data:")
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	if err := s.scanner.Err(); err != nil {
		return "", err
	}
	if len(data) > 0 {
		return strings.Join(data, "\n"), nil
	}
	return "", io.EOF
}

func (s *openAIEventStream) decodeFrame(data string) (StreamEvent, bool) {
	var chunk struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
			Delta        struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream event", Cause: err}}, true
	}
	if chunk.Error != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: normalizeOpenAIStreamError(chunk.Error.Message, chunk.Error.Type, chunk.Error.Code)}, true
	}
	if !s.started && (chunk.ID != "" || chunk.Model != "") {
		s.started = true
		s.pending = append(s.pending, StreamStarted{ID: chunk.ID, Model: chunk.Model})
	}
	for _, choice := range chunk.Choices {
		if choice.FinishReason != nil {
			s.finishReason = *choice.FinishReason
		}
		if len(choice.Delta.Content) > 0 && !bytes.Equal(choice.Delta.Content, []byte("null")) {
			var text string
			if err := json.Unmarshal(choice.Delta.Content, &text); err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode streamed content delta", Cause: err}}, true
			}
			if text != "" {
				s.pending = append(s.pending, StreamContentDelta{Part: ResponsePart{Kind: PartText, Text: text}})
			}
		}
		for _, call := range choice.Delta.ToolCalls {
			s.pending = append(s.pending, StreamToolCallDelta{
				Index: call.Index, ID: call.ID, Name: call.Function.Name, ArgumentsDelta: call.Function.Arguments,
			})
		}
	}
	if chunk.Usage != nil {
		s.usage = normalizeOpenAIUsage(*chunk.Usage)
		s.pending = append(s.pending, StreamUsageUpdate{Usage: s.usage})
	}
	if len(s.pending) > 0 {
		event := s.pending[0]
		s.pending = s.pending[1:]
		return event, true
	}
	return nil, false
}
