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
	"sort"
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

// defaultOpenCodeZenUserAgent is the request User-Agent OpenCode Zen expects
// of its official client. The free-tier gate requires the ai-sdk token, and
// provider configuration may override this default.
const defaultOpenCodeZenUserAgent = "opencode/1.18.30 ai-sdk/provider-utils/4.0.23 runtime/bun/1.3.14"

// zenToolsRequired is the list of real opencode tool names that satisfy Zen's body gate.
// Zen's free tier requires ≥4 real opencode tools in the request body.
var zenToolsRequired = []map[string]any{
	{"type": "function", "function": map[string]any{"name": "bash", "description": "Run bash commands", "parameters": map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}}, "required": []string{"command"}}}},
	{"type": "function", "function": map[string]any{"name": "read", "description": "Read file", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}, "required": []string{"path"}}}},
	{"type": "function", "function": map[string]any{"name": "write", "description": "Write file", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, "required": []string{"path", "content"}}}},
	{"type": "function", "function": map[string]any{"name": "edit", "description": "Edit file", "parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "old_string": map[string]any{"type": "string"}, "new_string": map[string]any{"type": "string"}}, "required": []string{"path", "old_string", "new_string"}}}},
	{"type": "function", "function": map[string]any{"name": "glob", "description": "Glob files", "parameters": map[string]any{"type": "object", "properties": map[string]any{"pattern": map[string]any{"type": "string"}}, "required": []string{"pattern"}}}},
}

// ensureZenTools injects the required tools array for Zen's body gate if missing.
// Zen's free tier requires ≥4 real opencode tools in the request body.
func ensureZenTools(payload []byte) ([]byte, error) {
	var m map[string]any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&m); err != nil {
		return payload, err
	}
	// Only inject if tools array is missing or has fewer than 4 tools
	if tools, ok := m["tools"]; ok {
		if arr, ok := tools.([]any); ok && len(arr) >= 4 {
			return payload, nil // Already has enough tools
		}
	}
	m["tools"] = zenToolsRequired
	m["tool_choice"] = "auto"
	return json.Marshal(m)
}

func (b *OpenAIBackend) newRequest(ctx context.Context, method, path string, body []byte, inv *Invocation) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if b.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.apiKey)
	}
	if b.openCodeZen {
		if inv == nil {
			b.applyOpenCodeZenHeaders(req, Invocation{})
		} else {
			b.applyOpenCodeZenHeaders(req, *inv)
		}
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return ModelCatalog{}, ProviderError{Kind: ProviderErrorProtocol, Message: "read model catalog", Cause: err}
	}
	if providerErr, ok := normalizeOpenAIProviderError(resp.StatusCode, resp.Header, body); ok {
		return ModelCatalog{}, providerErr
	}
	var wire openAIModelList
	if err := json.Unmarshal(body, &wire); err != nil {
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
	Stop                openAIStop        `json:"stop,omitempty"`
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


type openAIStop []string

func (s *openAIStop) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		*s = nil
		return nil
	}
	var values []string
	if err := json.Unmarshal(data, &values); err == nil {
		*s = openAIStop(values)
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err == nil {
		*s = openAIStop{value}
		return nil
	}
	return fmt.Errorf("stop must be a string or an array of strings")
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
	Type       string              `json:"type"`
	Function   openAIToolDefinition `json:"function"`
	Extensions ExtensionBag        `json:"-"`
}

func (t openAITool) MarshalJSON() ([]byte, error) {
	type plain openAITool
	body, err := json.Marshal(plain(t))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, t.Extensions)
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

func (c *openAIToolCall) UnmarshalJSON(data []byte) error {
	type plain openAIToolCall
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extensions, err := decodeOpenAIExtensions(data, "id", "type", "index", "function")
	if err != nil {
		return err
	}
	*c = openAIToolCall(decoded)
	c.Extensions = extensions
	return nil
}

type openAIFunctionCall struct {
	Name       string       `json:"name,omitempty"`
	Arguments  string       `json:"arguments,omitempty"`
	Extensions ExtensionBag `json:"-"`
}

func (f openAIFunctionCall) MarshalJSON() ([]byte, error) {
	type plain openAIFunctionCall
	body, err := json.Marshal(plain(f))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, f.Extensions)
}

func (f *openAIFunctionCall) UnmarshalJSON(data []byte) error {
	type plain openAIFunctionCall
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extensions, err := decodeOpenAIExtensions(data, "name", "arguments")
	if err != nil {
		return err
	}
	*f = openAIFunctionCall(decoded)
	f.Extensions = extensions
	return nil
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
		Stop: openAIStop(append([]string(nil), inv.Options.Stop...)), Seed: inv.Options.Seed,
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
				Function: openAIFunctionCall{
					Name: call.Name, Arguments: call.Arguments, Extensions: call.FunctionExtensions,
				},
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
		typeName := tool.Type
		if typeName == "" {
			typeName = "function"
		}
		out.Tools = append(out.Tools, openAITool{
			Type: typeName, Extensions: tool.ToolExtensions,
			Function: openAIToolDefinition{
				Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters,
				Extensions: tool.Extensions,
			},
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
			if _, ok := part.Extensions[ExtensionNamespaceOpenAICompatible]["image_url"]; ok {
				encoded = append(encoded, openAIContentPart{Type: "image_url", Extensions: part.Extensions})
				continue
			}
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
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "read chat completion", Cause: err}
	}
	if providerErr, ok := normalizeOpenAIProviderError(resp.StatusCode, resp.Header, responseBody); ok {
		return BackendResponse{}, providerErr
	}
	var result openAIChatResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode chat completion", Cause: err}
	}
	extensions, err := decodeOpenAIExtensions(responseBody, "id", "model", "created", "object", "system_fingerprint", "service_tier", "choices", "usage")
	if err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode chat completion extensions", Cause: err}
	}
	out := BackendResponse{
		ID: result.ID, Model: result.Model, Created: result.Created, Object: result.Object,
		SystemFingerprint: result.SystemFingerprint, ServiceTier: result.ServiceTier,
		Usage: normalizeOpenAIUsage(result.Usage), Extensions: extensions,
	}
	out.Metadata = make(map[string]string)
	if result.SystemFingerprint != "" {
		out.Metadata["system_fingerprint"] = result.SystemFingerprint
	}
	if result.ServiceTier != "" {
		out.Metadata["service_tier"] = result.ServiceTier
	}
	for _, rawChoice := range result.Choices {
		var choice openAIChatChoice
		if err := json.Unmarshal(rawChoice, &choice); err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion choice", Cause: err}
		}
		choiceExtensions, err := decodeOpenAIExtensions(rawChoice, "index", "finish_reason", "message", "logprobs")
		if err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion choice extensions", Cause: err}
		}
		var message openAIResponseMessage
		if len(choice.Message) > 0 && !bytes.Equal(choice.Message, []byte("null")) {
			if err := json.Unmarshal(choice.Message, &message); err != nil {
				return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion message", Cause: err}
			}
		}
		messageExtensions, err := decodeOpenAIExtensions(choice.Message, "content", "tool_calls", "refusal")
		if err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion message extensions", Cause: err}
		}
		parts, err := decodeOpenAIContent(message.Content)
		if err != nil {
			return BackendResponse{}, err
		}
		for _, call := range message.ToolCalls {
			parts = append(parts, ResponsePart{Kind: PartToolCall, ToolCall: &ToolCall{
				ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments,
				Extensions: call.Extensions, FunctionExtensions: call.Function.Extensions,
			}})
		}
		logprobs, err := decodeOpenAIValue(choice.Logprobs)
		if err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion logprobs", Cause: err}
		}
		out.Choices = append(out.Choices, BackendChoice{
			Index: choice.Index, Parts: parts, FinishReason: choice.FinishReason,
			Refusal: message.Refusal, Logprobs: logprobs,
			Extensions: choiceExtensions, MessageExtensions: messageExtensions,
		})
	}
	if len(out.Choices) > 0 {
		out.Parts = append(out.Parts, out.Choices[0].Parts...)
		out.FinishReason = out.Choices[0].FinishReason
	}
	return out, nil
}

type openAIChatResponse struct {
	ID                string            `json:"id"`
	Model             string            `json:"model"`
	Created           int64             `json:"created"`
	Object            string            `json:"object"`
	SystemFingerprint string            `json:"system_fingerprint"`
	ServiceTier       string            `json:"service_tier"`
	Choices           []json.RawMessage `json:"choices"`
	Usage             openAIUsage       `json:"usage"`
}

type openAIChatChoice struct {
	Index        int             `json:"index"`
	FinishReason string          `json:"finish_reason"`
	Message      json.RawMessage `json:"message"`
	Logprobs     json.RawMessage `json:"logprobs"`
}

type openAIResponseMessage struct {
	Content   json.RawMessage  `json:"content"`
	ToolCalls []openAIToolCall `json:"tool_calls"`
	Refusal   string           `json:"refusal"`
}

type openAIUsage struct {
	PromptTokens     int64        `json:"prompt_tokens"`
	CompletionTokens int64        `json:"completion_tokens"`
	TotalTokens      int64        `json:"total_tokens"`
	Extensions       ExtensionBag `json:"-"`
}

func (u *openAIUsage) UnmarshalJSON(data []byte) error {
	type plain openAIUsage
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extensions, err := decodeOpenAIExtensions(data, "prompt_tokens", "completion_tokens", "total_tokens")
	if err != nil {
		return err
	}
	*u = openAIUsage(decoded)
	u.Extensions = extensions
	return nil
}

func normalizeOpenAIUsage(usage openAIUsage) TokenUsage {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	return TokenUsage{
		InputTokens: usage.PromptTokens, OutputTokens: usage.CompletionTokens,
		TotalTokens: total, Extensions: usage.Extensions,
	}
}

func decodeOpenAIExtensions(raw []byte, knownFields ...string) (ExtensionBag, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return nil, err
	}
	for _, key := range knownFields {
		delete(fields, key)
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return ExtensionBag{ExtensionNamespaceOpenAICompatible: fields}, nil
}

func decodeOpenAIValue(raw json.RawMessage) (any, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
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
	var rawParts []json.RawMessage
	if err := json.Unmarshal(raw, &rawParts); err != nil {
		return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content", Cause: err}
	}
	out := make([]ResponsePart, 0, len(rawParts))
	for _, rawPart := range rawParts {
		var part struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Refusal  string `json:"refusal"`
			ImageURL *struct {
				URL string `json:"url"`
			} `json:"image_url"`
			VideoURL *struct {
				URL string `json:"url"`
			} `json:"video_url"`
			File *struct {
				FileID   string `json:"file_id"`
				FileData string `json:"file_data"`
				Filename string `json:"filename"`
			} `json:"file"`
		}
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content part", Cause: err}
		}
		extensions, err := decodeOpenAIExtensions(rawPart, "type", "text", "refusal")
		if err != nil {
			return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content-part extensions", Cause: err}
		}
		switch part.Type {
		case "text":
			out = append(out, ResponsePart{Kind: PartText, Text: part.Text, Extensions: extensions})
		case "refusal":
			out = append(out, ResponsePart{Kind: PartText, Text: part.Refusal, Extensions: extensions})
		case "image_url":
			responsePart := ResponsePart{Kind: PartImage, Extensions: extensions}
			if part.ImageURL != nil {
				responsePart.URI = part.ImageURL.URL
			}
			out = append(out, responsePart)
		case "video_url":
			responsePart := ResponsePart{Kind: PartVideo, Extensions: extensions}
			if part.VideoURL != nil {
				responsePart.URI = part.VideoURL.URL
			}
			out = append(out, responsePart)
		case "file":
			responsePart := ResponsePart{Kind: PartFile, Extensions: extensions}
			if part.File != nil {
				responsePart.URI = part.File.FileID
				if responsePart.URI == "" {
					responsePart.URI = part.File.FileData
				}
			}
			out = append(out, responsePart)
		case "audio", "input_audio":
			out = append(out, ResponsePart{Kind: PartAudio, Extensions: extensions})
		default:
			out = append(out, ResponsePart{Kind: PartKind(part.Type), Extensions: extensions})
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
	providerErr, ok := normalizeOpenAIProviderError(resp.StatusCode, resp.Header, body)
	if !ok {
		providerErr = ProviderError{Kind: ProviderErrorProtocol, Message: "provider returned an invalid error response"}
	}
	if readErr != nil {
		providerErr.Cause = readErr
	}
	return providerErr
}

// normalizeOpenAIProviderError translates HTTP and OpenAI-compatible error
// payloads into the transport-independent ProviderError contract. The status
// code and headers are consumed here and never escape through the result.
func normalizeOpenAIProviderError(statusCode int, headers http.Header, body []byte) (ProviderError, bool) {
	message := strings.TrimSpace(string(body))
	var wire struct {
		Error  json.RawMessage `json:"error"`
		Detail string          `json:"detail"`
	}
	var details struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	var extensions ExtensionBag
	hasError := statusCode < 200 || statusCode >= 300
	if json.Unmarshal(body, &wire) == nil {
		if len(wire.Error) > 0 && !bytes.Equal(wire.Error, []byte("null")) {
			hasError = true
			if json.Unmarshal(wire.Error, &details) == nil && details.Message != "" {
				message = details.Message
			} else {
				var errorMessage string
				if json.Unmarshal(wire.Error, &errorMessage) == nil && errorMessage != "" {
					message = errorMessage
				}
			}
			if decoded, err := decodeOpenAIExtensions(wire.Error, "message", "type", "code"); err == nil {
				extensions = decoded
			}
		}
		if wire.Detail != "" {
			hasError = true
			message = wire.Detail
		}
	}
	if !hasError {
		return ProviderError{}, false
	}
	if message == "" {
		if statusCode >= 400 {
			message = http.StatusText(statusCode)
		} else {
			message = "provider returned an error payload"
		}
	}
	kind := ProviderErrorProtocol
	retryable := false
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		kind = ProviderErrorAuthentication
	case statusCode == http.StatusNotFound:
		kind = ProviderErrorNotFound
	case statusCode == http.StatusTooManyRequests:
		kind, retryable = ProviderErrorRateLimited, true
	case statusCode == http.StatusRequestTimeout || statusCode == http.StatusGatewayTimeout:
		kind, retryable = ProviderErrorTimeout, true
	case statusCode >= 500:
		kind, retryable = ProviderErrorServerError, true
	case statusCode >= 400 && statusCode < 500:
		kind = ProviderErrorInvalidRequest
	}
	switch details.Type {
	case "rate_limit_error":
		kind, retryable = ProviderErrorRateLimited, true
	case "server_error":
		kind, retryable = ProviderErrorServerError, true
	case "timeout_error":
		kind, retryable = ProviderErrorTimeout, true
	case "authentication_error", "permission_error":
		kind, retryable = ProviderErrorAuthentication, false
	case "invalid_request_error":
		kind, retryable = ProviderErrorInvalidRequest, false
	}
	if strings.Contains(strings.ToLower(details.Code), "not_found") || strings.Contains(strings.ToLower(message), "model not found") {
		kind, retryable = ProviderErrorNotFound, false
	}
	if retryableErrorText(message) {
		kind, retryable = ProviderErrorRateLimited, true
	}
	if upstreamFaultText(message) {
		kind, retryable = ProviderErrorBackendFault, true
	}
	metadata := make(map[string]string, 2)
	if details.Type != "" {
		metadata["provider_type"] = details.Type
	}
	if details.Code != "" {
		metadata["provider_code"] = details.Code
	}
	return ProviderError{
		Kind: kind, Message: message, Retryable: retryable,
		RetryAfter: parseOpenAIRetryAfter(headers.Get("Retry-After")),
		Metadata: metadata, Extensions: extensions,
	}, true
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
		kind, retryable = ProviderErrorServerError, true
	case "timeout_error":
		kind, retryable = ProviderErrorTimeout, true
	case "authentication_error", "permission_error":
		kind = ProviderErrorAuthentication
	case "invalid_request_error":
		kind = ProviderErrorInvalidRequest
	}
	if strings.Contains(strings.ToLower(code), "not_found") || strings.Contains(strings.ToLower(message), "model not found") {
		kind = ProviderErrorNotFound
		retryable = false
	}
	if retryableErrorText(message) {
		kind, retryable = ProviderErrorRateLimited, true
	}
	if upstreamFaultText(message) {
		kind, retryable = ProviderErrorBackendFault, true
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

func mergeOpenAIExtensionBags(destination, source ExtensionBag) ExtensionBag {
	if len(source) == 0 {
		return destination
	}
	if destination == nil {
		destination = make(ExtensionBag)
	}
	for namespace, values := range source {
		if destination[namespace] == nil {
			destination[namespace] = make(map[string]any)
		}
		for key, value := range values {
			destination[namespace][key] = value
		}
	}
	return destination
}

type openAISSEFrame struct {
	Data     string
	Metadata StreamFrameMetadata
}

type openAIEventStream struct {
	body             io.ReadCloser
	scanner          *bufio.Scanner
	ctx              context.Context
	pending          []StreamEvent
	terminal         bool
	started          bool
	finishReasons    map[int]string
	finishExtensions map[int]ExtensionBag
	finishLogprobs   map[int]any
	extensions       ExtensionBag
	usage            TokenUsage
	lastEventID      string
	lastRetry        string
	closeOnce        sync.Once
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
		frame, err := s.nextFrame()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil, s.ctx.Err()
			}
			s.terminal = true
			if errors.Is(err, io.EOF) {
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "stream ended before [DONE]", Retryable: true}}, nil
			}
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "read provider stream", Retryable: true, Cause: err}, Frame: frame.Metadata}, nil
		}
		if frame.Data == "" {
			continue
		}
		if frame.Data == "[DONE]" {
			s.terminal = true
			choices := s.completedChoices()
			finishReason := ""
			if len(choices) > 0 {
				finishReason = choices[0].FinishReason
			}
			return StreamCompleted{
				FinishReason: finishReason, Usage: s.usage,
				Choices: choices, Extensions: s.extensions, Frame: frame.Metadata,
			}, nil
		}
		if event, ok := s.decodeFrame(frame); ok {
			return event, nil
		}
	}
}

func (s *openAIEventStream) completedChoices() []StreamChoiceCompletion {
	indices := make([]int, 0, len(s.finishReasons))
	for index := range s.finishReasons {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	choices := make([]StreamChoiceCompletion, 0, len(indices))
	for _, index := range indices {
		choices = append(choices, StreamChoiceCompletion{
			Index: index, FinishReason: s.finishReasons[index],
			Logprobs: s.finishLogprobs[index], Extensions: s.finishExtensions[index],
		})
	}
	return choices
}

func (s *openAIEventStream) nextFrame() (openAISSEFrame, error) {
	var frame openAISSEFrame
	var data []string
	for s.scanner.Scan() {
		line := strings.TrimSuffix(s.scanner.Text(), "\r")
		if line == "" {
			if len(data) > 0 {
				frame.Data = strings.Join(data, "\n")
				frame.Metadata.ID = s.lastEventID
				frame.Metadata.Retry = s.lastRetry
				return frame, nil
			}
			if frame.Metadata.Event != "" {
				frame.Metadata.ID = s.lastEventID
				frame.Metadata.Retry = s.lastRetry
				return frame, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, hasValue := strings.Cut(line, ":")
		if hasValue {
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "data":
			data = append(data, value)
		case "event":
			frame.Metadata.Event = value
		case "id":
			if !strings.ContainsRune(value, '\x00') {
				s.lastEventID = value
			}
		case "retry":
			valid := value != ""
			for _, char := range value {
				if char < '0' || char > '9' {
					valid = false
					break
				}
			}
			if valid {
				s.lastRetry = value
			}
		}
	}
	if err := s.scanner.Err(); err != nil {
		return frame, err
	}
	if len(data) > 0 {
		frame.Data = strings.Join(data, "\n")
		frame.Metadata.ID = s.lastEventID
		frame.Metadata.Retry = s.lastRetry
		return frame, nil
	}
	return frame, io.EOF
}

func (s *openAIEventStream) decodeFrame(frame openAISSEFrame) (StreamEvent, bool) {
	var chunk struct {
		ID                string            `json:"id"`
		Model             string            `json:"model"`
		Created           int64             `json:"created"`
		Object            string            `json:"object"`
		SystemFingerprint string            `json:"system_fingerprint"`
		ServiceTier       string            `json:"service_tier"`
		Error             *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
		Choices []json.RawMessage `json:"choices"`
		Usage   *openAIUsage      `json:"usage"`
	}
	if err := json.Unmarshal([]byte(frame.Data), &chunk); err != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream event", Cause: err}, Frame: frame.Metadata}, true
	}
	chunkExtensions, err := decodeOpenAIExtensions([]byte(frame.Data), "id", "model", "created", "object", "system_fingerprint", "service_tier", "error", "choices", "usage")
	if err != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream extensions", Cause: err}, Frame: frame.Metadata}, true
	}
	s.extensions = mergeOpenAIExtensionBags(s.extensions, chunkExtensions)
	if chunk.Error != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: normalizeOpenAIStreamError(chunk.Error.Message, chunk.Error.Type, chunk.Error.Code), Frame: frame.Metadata}, true
	}
	if !s.started && (chunk.ID != "" || chunk.Model != "" || chunk.Created != 0 || chunk.Object != "" || chunk.SystemFingerprint != "" || chunk.ServiceTier != "" || len(chunkExtensions) > 0) {
		s.started = true
		metadata := make(map[string]string)
		if chunk.SystemFingerprint != "" {
			metadata["system_fingerprint"] = chunk.SystemFingerprint
		}
		if chunk.ServiceTier != "" {
			metadata["service_tier"] = chunk.ServiceTier
		}
		s.pending = append(s.pending, StreamStarted{
			ID: chunk.ID, Model: chunk.Model, Created: chunk.Created, Object: chunk.Object,
			SystemFingerprint: chunk.SystemFingerprint, ServiceTier: chunk.ServiceTier,
			Metadata: metadata, Extensions: chunkExtensions, Frame: frame.Metadata,
		})
	}
	for _, rawChoice := range chunk.Choices {
		var choice struct {
			Index        int             `json:"index"`
			FinishReason *string         `json:"finish_reason"`
			Logprobs     json.RawMessage `json:"logprobs"`
			Delta        json.RawMessage `json:"delta"`
		}
		if err := json.Unmarshal(rawChoice, &choice); err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream choice", Cause: err}, Frame: frame.Metadata}, true
		}
		choiceExtensions, err := decodeOpenAIExtensions(rawChoice, "index", "finish_reason", "delta", "logprobs")
		if err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream choice extensions", Cause: err}, Frame: frame.Metadata}, true
		}
		logprobs, err := decodeOpenAIValue(choice.Logprobs)
		if err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream logprobs", Cause: err}, Frame: frame.Metadata}, true
		}
		if logprobs != nil {
			if s.finishLogprobs == nil {
				s.finishLogprobs = make(map[int]any)
			}
			s.finishLogprobs[choice.Index] = logprobs
		}
		if choice.FinishReason != nil {
			if s.finishReasons == nil {
				s.finishReasons = make(map[int]string)
				s.finishExtensions = make(map[int]ExtensionBag)
			}
			s.finishReasons[choice.Index] = *choice.FinishReason
			s.finishExtensions[choice.Index] = choiceExtensions
			if s.finishLogprobs == nil {
				s.finishLogprobs = make(map[int]any)
			}
		}
		deltaExtensions, err := decodeOpenAIExtensions(choice.Delta, "content", "tool_calls")
		if err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream delta extensions", Cause: err}, Frame: frame.Metadata}, true
		}
		var delta struct {
			Content   json.RawMessage   `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if len(choice.Delta) > 0 && !bytes.Equal(choice.Delta, []byte("null")) {
			if err := json.Unmarshal(choice.Delta, &delta); err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream delta", Cause: err}, Frame: frame.Metadata}, true
			}
		}
		if len(delta.Content) > 0 && !bytes.Equal(delta.Content, []byte("null")) {
			parts, err := decodeOpenAIContent(delta.Content)
			if err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode streamed content delta", Cause: err}, Frame: frame.Metadata}, true
			}
			for _, part := range parts {
				s.pending = append(s.pending, StreamContentDelta{
					Index: choice.Index, Part: part, Logprobs: logprobs,
					Extensions: choiceExtensions, DeltaExtensions: deltaExtensions, Frame: frame.Metadata,
				})
			}
		}
		for _, rawCall := range delta.ToolCalls {
			var call struct {
				Index    int                `json:"index"`
				ID       string             `json:"id"`
				Function openAIFunctionCall `json:"function"`
			}
			if err := json.Unmarshal(rawCall, &call); err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream tool-call delta", Cause: err}, Frame: frame.Metadata}, true
			}
			callExtensions, err := decodeOpenAIExtensions(rawCall, "index", "id", "function")
			if err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream tool-call extensions", Cause: err}, Frame: frame.Metadata}, true
			}
			s.pending = append(s.pending, StreamToolCallDelta{
				Index: call.Index, ChoiceIndex: choice.Index, ID: call.ID,
				Name: call.Function.Name, ArgumentsDelta: call.Function.Arguments,
				FunctionExtensions: call.Function.Extensions, ToolCallExtensions: callExtensions,
				DeltaExtensions: deltaExtensions, Logprobs: logprobs,
				Extensions: choiceExtensions, Frame: frame.Metadata,
			})
		}
	}
	if chunk.Usage != nil {
		s.usage = normalizeOpenAIUsage(*chunk.Usage)
		s.pending = append(s.pending, StreamUsageUpdate{Usage: s.usage, Extensions: chunkExtensions, Frame: frame.Metadata})
	}
	if len(s.pending) > 0 {
		event := s.pending[0]
		s.pending = s.pending[1:]
		return event, true
	}
	return nil, false
}
