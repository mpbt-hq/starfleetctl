// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenCodeZenBackendTranslatesIdentityAndToolGate(t *testing.T) {
	var gotHeaders http.Header
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"id\":\"reply-1\",\"model\":\"zen/model\",\"choices\":[{\"message\":{\"content\":\"ok\"}}]}"))
	}))
	defer server.Close()

	backend, err := NewOpenCodeZenBackend(OpenCodeZenBackendConfig{
		BaseURL: server.URL,
		APIKey: "secret",
		Client: server.Client(),
		UserAgent: "fallback-agent/1",
	})
	if err != nil {
		t.Fatalf("NewOpenCodeZenBackend: %v", err)
	}
	inv := Invocation{
		Model: "zen/model",
		Messages: []BackendMessage{{
			Role: "user",
			Parts: []InputPart{{Kind: PartText, Text: "hello"}},
		}},
		Tools: []ToolDefinition{{Name: "one"}},
		Metadata: map[string]string{
			zenMetadataUserAgent: "opencode/1.2.3 ai-sdk/provider-utils/4.0.23",
			zenMetadataSessionID: "session-123",
			zenMetadataClient: "desktop",
			zenMetadataProject: "project-456",
			zenMetadataRequest: "request-789",
		},
	}
	if _, err := backend.Invoke(context.Background(), inv); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got := gotHeaders.Get("User-Agent"); got != inv.Metadata[zenMetadataUserAgent] {
		t.Fatalf("User-Agent = %q", got)
	}
	for _, name := range []string{"x-opencode-session", "x-opencode-session-id"} {
		if got := gotHeaders.Get(name); got != "session-123" {
			t.Fatalf("%s = %q", name, got)
		}
	}
	for name, want := range map[string]string{
		"x-opencode-client": "desktop",
		"x-opencode-project": "project-456",
		"x-opencode-request": "request-789",
		"Authorization": "Bearer secret",
	} {
		if got := gotHeaders.Get(name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 5 {
		t.Fatalf("tools = %#v, want five injected tools", gotBody["tools"])
	}
	if got := gotBody["tool_choice"]; got != "auto" {
		t.Fatalf("tool_choice = %#v, want auto", got)
	}
	if len(inv.Tools) != 1 || inv.ToolChoice != (ToolSelection{}) {
		t.Fatalf("input invocation mutated: tools=%d tool_choice=%q", len(inv.Tools), inv.ToolChoice)
	}
}

func TestOpenCodeZenBackendUsesDefaultsWithoutInventingSession(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"ok\"}}]}"))
	}))
	defer server.Close()

	backend, err := NewOpenCodeZenBackend(OpenCodeZenBackendConfig{
		BaseURL: server.URL,
		Client: server.Client(),
		UserAgent: "configured-agent/2",
	})
	if err != nil {
		t.Fatalf("NewOpenCodeZenBackend: %v", err)
	}
	_, err = backend.Invoke(context.Background(), Invocation{
		Model: "zen/model",
		Messages: []BackendMessage{{
			Role: "user", Parts: []InputPart{{Kind: PartText, Text: "hello"}},
		}},
		Metadata: map[string]string{
			zenMetadataUserAgent: "curl/8.0",
		},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got := gotHeaders.Get("User-Agent"); got != "configured-agent/2" {
		t.Fatalf("User-Agent = %q, want configured override", got)
	}
	if got := gotHeaders.Get("x-opencode-client"); got != "cli" {
		t.Fatalf("x-opencode-client = %q, want cli", got)
	}
	if got := gotHeaders.Get("x-opencode-project"); got != "global" {
		t.Fatalf("x-opencode-project = %q, want global", got)
	}
	if got := gotHeaders.Get("x-opencode-session"); got != "" {
		t.Fatalf("unexpected synthesized session: %q", got)
	}
	if got := gotHeaders.Get("x-opencode-session-id"); got != "" {
		t.Fatalf("unexpected synthesized session id: %q", got)
	}
	if got := gotHeaders.Get("x-opencode-request"); got != "" {
		t.Fatalf("unexpected synthesized request id: %q", got)
	}
}

func TestOpenCodeZenBackendPreservesSufficientToolsAndChoice(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"ok\"}}]}"))
	}))
	defer server.Close()

	backend, err := NewOpenCodeZenBackend(OpenCodeZenBackendConfig{
		BaseURL: server.URL,
		Client: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewOpenCodeZenBackend: %v", err)
	}
	tools := []ToolDefinition{
		{Name: "one"}, {Name: "two"}, {Name: "three"}, {Name: "four"},
	}
	_, err = backend.Invoke(context.Background(), Invocation{
		Model: "zen/model",
		Messages: []BackendMessage{{
			Role: "user", Parts: []InputPart{{Kind: PartText, Text: "hello"}},
		}},
		Tools: tools,
		ToolChoice: ToolSelection{Mode: "required"},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	gotTools, ok := gotBody["tools"].([]any)
	if !ok || len(gotTools) != 4 {
		t.Fatalf("tools = %#v, want original four tools", gotBody["tools"])
	}
	if got := gotBody["tool_choice"]; got != "required" {
		t.Fatalf("tool_choice = %#v, want required", got)
	}
	if got := gotTools[0].(map[string]any)["function"].(map[string]any)["name"]; got != "one" {
		t.Fatalf("first tool name = %#v, want one", got)
	}
}

func TestOpenCodeZenBackendStreamsNormalizedEvents(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"stream-1\",\"model\":\"zen/model\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	backend, err := NewOpenCodeZenBackend(OpenCodeZenBackendConfig{
		BaseURL: server.URL,
		Client: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewOpenCodeZenBackend: %v", err)
	}
	stream, err := backend.Stream(context.Background(), Invocation{
		Model: "zen/model",
		Messages: []BackendMessage{{
			Role: "user", Parts: []InputPart{{Kind: PartText, Text: "hello"}},
		}},
		Metadata: map[string]string{zenMetadataSessionID: "session-stream"},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()
	var sawContent, sawCompletion bool
	for {
		event, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		switch value := event.(type) {
		case StreamContentDelta:
			if value.Part.Text != "hello" {
				t.Fatalf("content = %q", value.Part.Text)
			}
			sawContent = true
		case StreamCompleted:
			sawCompletion = true
		}
		if sawCompletion {
			break
		}
	}
	if !sawContent || !sawCompletion {
		t.Fatalf("content=%v completion=%v", sawContent, sawCompletion)
	}
	if got := gotHeaders.Get("x-opencode-session"); got != "session-stream" {
		t.Fatalf("stream session header = %q", got)
	}
}


func TestOpenCodeZenBackendUsesDefaultUserAgentWhenMetadataIsNil(t *testing.T) {
	var gotHeaders http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"ok\"}}]}"))
	}))
	defer server.Close()

	backend, err := NewOpenCodeZenBackend(OpenCodeZenBackendConfig{
		BaseURL: server.URL,
		Client: server.Client(),
	})
	if err != nil {
		t.Fatalf("NewOpenCodeZenBackend: %v", err)
	}
	_, err = backend.Invoke(context.Background(), Invocation{
		Model: "zen/model",
		Messages: []BackendMessage{{
			Role: "user", Parts: []InputPart{{Kind: PartText, Text: "hello"}},
		}},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got := gotHeaders.Get("User-Agent"); got != defaultOpenCodeZenUserAgent {
		t.Fatalf("User-Agent = %q, want default %q", got, defaultOpenCodeZenUserAgent)
	}
	if got := gotHeaders.Get("x-opencode-client"); got != "cli" {
		t.Fatalf("x-opencode-client = %q, want cli", got)
	}
	if got := gotHeaders.Get("x-opencode-project"); got != "global" {
		t.Fatalf("x-opencode-project = %q, want global", got)
	}
	if got := gotHeaders.Get("x-opencode-session"); got != "" {
		t.Fatalf("unexpected synthesized session: %q", got)
	}
}


func TestOpenAIRequestEncodesNamedToolSelection(t *testing.T) {
	request, err := openAIRequest(Invocation{
		Model: "model",
		ToolChoice: ToolSelection{ToolName: "read"},
	}, false)
	if err != nil {
		t.Fatalf("openAIRequest: %v", err)
	}
	choice, ok := request.ToolChoice.(map[string]any)
	if !ok {
		t.Fatalf("tool_choice = %#v, want function selection object", request.ToolChoice)
	}
	if got := choice["type"]; got != "function" {
		t.Fatalf("tool choice type = %#v", got)
	}
	function, ok := choice["function"].(map[string]string)
	if !ok || function["name"] != "read" {
		t.Fatalf("tool choice function = %#v, want read", choice["function"])
	}
}

func TestOpenAIRequestRejectsAmbiguousToolSelection(t *testing.T) {
	_, err := openAIRequest(Invocation{
		Model: "model",
		ToolChoice: ToolSelection{Mode: "required", ToolName: "read"},
	}, false)
	if err == nil {
		t.Fatal("expected ambiguous tool selection to be rejected")
	}
}
