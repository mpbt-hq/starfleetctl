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

