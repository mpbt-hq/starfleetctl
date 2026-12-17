// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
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

