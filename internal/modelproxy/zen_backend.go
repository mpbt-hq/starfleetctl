// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"net/http"
	"strings"
)

// OpenCodeZenBackendConfig configures the OpenCode Zen protocol adapter.
type OpenCodeZenBackendConfig struct {
	BaseURL   string
	APIKey    string
	Client    *http.Client
	UserAgent string
}

// OpenCodeZenBackend applies OpenCode Zen's request identity and tool-gate
// rules before delegating transport and OpenAI-compatible encoding to the
// reference backend. The Backend interface remains transport independent.
type OpenCodeZenBackend struct {
	backend *OpenAIBackend
}

var _ Backend = (*OpenCodeZenBackend)(nil)

// NewOpenCodeZenBackend creates a Zen protocol adapter over the generic
// OpenAI-compatible HTTP implementation.
func NewOpenCodeZenBackend(cfg OpenCodeZenBackendConfig) (*OpenCodeZenBackend, error) {
	backend, err := NewOpenAIBackend(OpenAIBackendConfig{
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		Client:  cfg.Client,
		requestHeaders: func(metadata map[string]string) map[string]string {
			return openCodeZenRequestHeaders(metadata, cfg.UserAgent)
		},
	})
	if err != nil {
		return nil, err
	}
	return &OpenCodeZenBackend{backend: backend}, nil
}

// Models delegates model discovery. Zen's identity gate applies to chat
// requests, not to the model catalog endpoint.
func (b *OpenCodeZenBackend) Models(ctx context.Context) (ModelCatalog, error) {
	return b.backend.Models(ctx)
}

// Invoke applies Zen's body gate and forwards normalized request metadata.
func (b *OpenCodeZenBackend) Invoke(ctx context.Context, inv Invocation) (BackendResponse, error) {
	return b.backend.Invoke(ctx, prepareOpenCodeZenInvocation(inv))
}

// Stream applies the same Zen translation to streaming requests.
func (b *OpenCodeZenBackend) Stream(ctx context.Context, inv Invocation) (EventStream, error) {
	return b.backend.Stream(ctx, prepareOpenCodeZenInvocation(inv))
}

const (
	zenMetadataUserAgent = "client.user_agent"
	zenMetadataSessionID = "opencode.session_id"
	zenMetadataClient    = "opencode.client"
	zenMetadataProject   = "opencode.project"
	zenMetadataRequest   = "opencode.request"
)

func openCodeZenRequestHeaders(metadata map[string]string, userAgentOverride string) map[string]string {
	if metadata == nil {
		return nil
	}
	userAgent := metadata[zenMetadataUserAgent]
	if !strings.HasPrefix(userAgent, "opencode/") || !strings.Contains(userAgent, "ai-sdk/") {
		userAgent = userAgentOverride
	}
	if userAgent == "" {
		userAgent = defaultOpenCodeZenUserAgent
	}
	headers := map[string]string{
		"User-Agent": userAgent,
	}
	if sessionID := metadata[zenMetadataSessionID]; sessionID != "" {
		headers["x-opencode-session"] = sessionID
		headers["x-opencode-session-id"] = sessionID
	}
	client := metadata[zenMetadataClient]
	if client == "" {
		client = "cli"
	}
	headers["x-opencode-client"] = client
	project := metadata[zenMetadataProject]
	if project == "" {
		project = "global"
	}
	headers["x-opencode-project"] = project
	if requestID := metadata[zenMetadataRequest]; requestID != "" {
		headers["x-opencode-request"] = requestID
	}
	return headers
}

func prepareOpenCodeZenInvocation(inv Invocation) Invocation {
	// Keep an empty metadata map distinct from nil: chat calls still need
	// Zen's default identity headers, while Models passes nil and omits them.
	if inv.Metadata == nil {
		inv.Metadata = make(map[string]string)
	}
	if len(inv.Tools) >= 4 {
		return inv
	}
	inv.Tools = []ToolDefinition{
		{
			Name: "bash", Description: "Run bash commands",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
					"description": map[string]any{"type": "string"},
				},
				"required": []string{"command"},
			},
		},
		{
			Name: "read", Description: "Read file",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{"path": map[string]any{"type": "string"}},
				"required": []string{"path"},
			},
		},
		{
			Name: "write", Description: "Write file",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
					"content": map[string]any{"type": "string"},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			Name: "edit", Description: "Edit file",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
					"old_string": map[string]any{"type": "string"},
					"new_string": map[string]any{"type": "string"},
				},
				"required": []string{"path", "old_string", "new_string"},
			},
		},
		{
			Name: "glob", Description: "Glob files",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{"pattern": map[string]any{"type": "string"}},
				"required": []string{"pattern"},
			},
		},
	}
	inv.ToolChoice = ToolSelection{Mode: "auto"}
	return inv
}
