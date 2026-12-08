// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestOpenAIBackend(t *testing.T, handler http.Handler) *OpenAIBackend {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	backend, err := NewOpenAIBackend(OpenAIBackendConfig{BaseURL: server.URL + "/v1", APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestNewOpenAIBackendValidatesBaseURL(t *testing.T) {
	for _, baseURL := range []string{"", "/v1", "ftp://example.test/v1", "https://example.test/v1?x=1"} {
		if _, err := NewOpenAIBackend(OpenAIBackendConfig{BaseURL: baseURL}); err == nil {
			t.Errorf("NewOpenAIBackend(%q) succeeded, want validation error", baseURL)
		}
	}
}

func TestOpenAIBackendModels(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"model-a","object":"model","created":123,"owned_by":"vendor","display_name":"Model A","context_length":8192,"max_output_tokens":2048,"capabilities":["toolcall"],"metadata":{"family":"test"}},{"id":""}]}`)
	}))
	catalog, err := backend.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 {
		t.Fatalf("model count = %d, want 1", len(catalog.Models))
	}
	model := catalog.Models[0]
	if model.ID != "model-a" || model.DisplayName != "Model A" || model.ContextLimit != 8192 || model.OutputLimit != 2048 {
		t.Fatalf("model = %+v", model)
	}
	if len(model.Capabilities) != 1 || model.Capabilities[0] != "toolcall" || model.Metadata["owned_by"] != "vendor" || model.Metadata["family"] != "test" {
		t.Fatalf("model metadata = %+v", model)
	}
}

func TestOpenAIBackendInvokeNormalizesResponseAndRequest(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		var request openAIChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request.Model != "model-a" || request.Stream || len(request.Messages) != 2 || request.Messages[1].ToolCallID != "call-1" {
			t.Errorf("request = %+v", request)
		}
		if len(request.Messages[0].ToolCalls) != 1 || request.Messages[0].ToolCalls[0].Function.Name != "lookup" {
			t.Errorf("assistant tool calls = %+v", request.Messages[0].ToolCalls)
		}
		if len(request.Tools) != 1 || request.Tools[0].Function.Name != "lookup" || request.MaxTokens != 128 {
			t.Errorf("tools/options = %+v", request)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-1","model":"model-a","choices":[{"finish_reason":"tool_calls","message":{"content":"hello","tool_calls":[{"id":"call-2","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"value\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`)
	}))
	inv := Invocation{
		Model: "model-a",
		Messages: []BackendMessage{
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "call-1", Name: "lookup", Arguments: "{}"}}},
			{Role: "tool", ToolCallID: "call-1", Parts: []InputPart{{Kind: PartText, Text: "result"}}},
		},
		Tools: []ToolDefinition{{Name: "lookup", Parameters: map[string]any{"type": "object"}}},
		Options: GenerationOptions{MaxOutputTokens: 128},
	}
	response, err := backend.Invoke(context.Background(), inv)
	if err != nil {
		t.Fatal(err)
	}
	if response.ID != "resp-1" || response.Model != "model-a" || response.FinishReason != "tool_calls" {
		t.Fatalf("response = %+v", response)
	}
	if response.Usage.InputTokens != 10 || response.Usage.OutputTokens != 4 || response.Usage.TotalTokens != 14 {
		t.Fatalf("usage = %+v", response.Usage)
	}
	if len(response.Parts) != 2 || response.Parts[0].Text != "hello" || response.Parts[1].Kind != PartToolCall || response.Parts[1].ToolCall.Name != "lookup" {
		t.Fatalf("parts = %+v", response.Parts)
	}
}

func TestOpenAIBackendEncodesImageAndRejectsUnsupportedParts(t *testing.T) {
	content, err := encodeOpenAIInputParts([]InputPart{
		{Kind: PartText, Text: "look"},
		{Kind: PartImage, MIMEType: "image/png", Data: []byte("image")},
	})
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := content.([]openAIContentPart)
	if !ok || len(parts) != 2 || !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("encoded content = %#v", content)
	}
	if _, err := encodeOpenAIInputParts([]InputPart{{Kind: PartAudio}}); err == nil {
		t.Fatal("audio input unexpectedly accepted by generic chat-completions adapter")
	}
}

func TestOpenAIBackendMapsHTTPProviderErrors(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)
	}))
	_, err := backend.Models(context.Background())
	var providerErr ProviderError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error %T = %v, want ProviderError", err, err)
	}
	if providerErr.Kind != ProviderErrorRateLimited || !providerErr.Retryable || providerErr.RetryAfter != 2*time.Second || providerErr.Metadata["provider_type"] != "rate_limit_error" || providerErr.Metadata["provider_code"] != "rate_limit_exceeded" {
		t.Fatalf("provider error = %+v", providerErr)
	}
	if _, ok := providerErr.Metadata["http_status"]; ok {
		t.Fatalf("normalized provider error leaked HTTP status metadata: %+v", providerErr.Metadata)
	}
}

func TestOpenAIBackendMapsHTTPStatusToNormalizedKinds(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		kind      ProviderErrorKind
		retryable bool
	}{
		{name: "not found", status: http.StatusNotFound, body: `{"error":{"message":"model not found"}}`, kind: ProviderErrorNotFound},
		{name: "server error", status: http.StatusServiceUnavailable, body: `{"error":{"message":"provider failure"}}`, kind: ProviderErrorServerError, retryable: true},
		{name: "authentication type overrides retryable status", status: http.StatusServiceUnavailable, body: `{"error":{"message":"invalid API key","type":"authentication_error"}}`, kind: ProviderErrorAuthentication},
		{name: "invalid request type overrides retryable status", status: http.StatusTooManyRequests, body: `{"error":{"message":"invalid prompt","type":"invalid_request_error"}}`, kind: ProviderErrorInvalidRequest},
		{name: "degraded provider", status: http.StatusBadRequest, body: `{"detail":"Function id 'x': DEGRADED function cannot be invoked"}`, kind: ProviderErrorBackendFault, retryable: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			_, err := backend.Models(context.Background())
			var providerErr ProviderError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error %T = %v, want ProviderError", err, err)
			}
			if providerErr.Kind != tc.kind || providerErr.Retryable != tc.retryable {
				t.Fatalf("provider error = %+v, want kind=%s retryable=%t", providerErr, tc.kind, tc.retryable)
			}
			if _, ok := providerErr.Metadata["http_status"]; ok {
				t.Fatalf("normalized provider error leaked HTTP status metadata: %+v", providerErr.Metadata)
			}
		})
	}
}

func TestOpenAIBackendNormalizesHTTP200ErrorPayloads(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		kind      ProviderErrorKind
		retryable bool
	}{
		{name: "saturation", body: `{"error":{"message":"ResourceExhausted: Worker local total request limit reached"}}`, kind: ProviderErrorRateLimited, retryable: true},
		{name: "degraded provider", body: `{"detail":"Function id 'x': DEGRADED function cannot be invoked"}`, kind: ProviderErrorBackendFault, retryable: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, tc.body)
			}))
			_, err := backend.Invoke(context.Background(), Invocation{Model: "model-a"})
			var providerErr ProviderError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error %T = %v, want ProviderError", err, err)
			}
			if providerErr.Kind != tc.kind || providerErr.Retryable != tc.retryable {
				t.Fatalf("provider error = %+v, want kind=%s retryable=%t", providerErr, tc.kind, tc.retryable)
			}
		})
	}
}

func TestOpenAIBackendStreamNormalizesSaturationErrorText(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"ResourceExhausted: Worker local total request limit reached\"}}\n\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := event.(StreamFailed)
	if !ok || failed.Error.Kind != ProviderErrorRateLimited || !failed.Error.Retryable {
		t.Fatalf("stream failure = %#v, want retryable rate-limit error", event)
	}
}

func TestOpenAIBackendStreamEventsAndCompletion(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		fmt.Fprint(w, "data: {\"id\":\"stream-1\",\"model\":\"model-a\",\"choices\":[{\"delta\":{\"content\":\"hi\",\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\r\n\r\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var events []StreamEvent
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if len(events) != 5 {
		t.Fatalf("event count = %d (%#v), want 5", len(events), events)
	}
	if _, ok := events[0].(StreamStarted); !ok {
		t.Fatalf("event[0] = %T, want StreamStarted", events[0])
	}
	if delta, ok := events[1].(StreamContentDelta); !ok || delta.Part.Text != "hi" {
		t.Fatalf("event[1] = %#v, want text delta", events[1])
	}
	if call, ok := events[2].(StreamToolCallDelta); !ok || call.Name != "lookup" || call.ArgumentsDelta != "{}" {
		t.Fatalf("event[2] = %#v, want tool delta", events[2])
	}
	if usage, ok := events[3].(StreamUsageUpdate); !ok || usage.Usage.TotalTokens != 5 {
		t.Fatalf("event[3] = %#v, want usage update", events[3])
	}
	if done, ok := events[4].(StreamCompleted); !ok || done.FinishReason != "tool_calls" || done.Usage.TotalTokens != 5 {
		t.Fatalf("event[4] = %#v, want completion", events[4])
	}
}

func TestOpenAIBackendStreamCloseUnblocksRecv(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)

	backend, err := NewOpenAIBackend(OpenAIBackendConfig{BaseURL: server.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	recvDone := make(chan struct{})
	go func() {
		_, _ = stream.Recv()
		close(recvDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("server did not start the SSE response")
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	select {
	case <-recvDone:
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock the in-flight Recv")
	}
}

func TestOpenAIBackendStreamFailureIsTerminalEvent(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"provider failed\",\"type\":\"server_error\"}}\n\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := event.(StreamFailed)
	if !ok || failed.Error.Message != "provider failed" {
		t.Fatalf("event = %#v, want terminal provider failure", event)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after terminal failure = %v, want EOF", err)
	}
}

func TestOpenAIBackendStreamNormalizesProviderError(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"rate limited\",\"type\":\"rate_limit_error\",\"code\":\"rate_limit_exceeded\"}}\n\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := event.(StreamFailed)
	if !ok || failed.Error.Kind != ProviderErrorRateLimited || !failed.Error.Retryable || failed.Error.Metadata["provider_code"] != "rate_limit_exceeded" {
		t.Fatalf("stream failure = %#v, want retryable rate-limit error", event)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after terminal failure = %v, want EOF", err)
	}
}

func TestOpenAIBackendStreamWithoutDoneFails(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := event.(StreamContentDelta); !ok {
		t.Fatalf("first event = %T, want content delta", event)
	}
	event, err = stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if failed, ok := event.(StreamFailed); !ok || failed.Error.Kind != ProviderErrorUnavailable || !failed.Error.Retryable {
		t.Fatalf("second event = %#v, want missing-DONE failure", event)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after failure = %v, want EOF", err)
	}
}

func TestOpenAIBackendHonorsRequestCancellation(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := backend.Invoke(ctx, Invocation{Model: "model-a"})
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Invoke error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Invoke did not return after context cancellation")
	}
}

func TestOpenCodeZenBackendAppliesIdentityAndToolGate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "opencode/1.2.3 ai-sdk/provider-utils/4.0.23" {
			t.Errorf("User-Agent = %q", got)
		}
		if r.Header.Get("x-opencode-session") != "session-1" || r.Header.Get("x-opencode-session-id") != "session-1" {
			t.Errorf("session headers = %q / %q", r.Header.Get("x-opencode-session"), r.Header.Get("x-opencode-session-id"))
		}
		if r.Header.Get("x-opencode-client") != "ide" || r.Header.Get("x-opencode-project") != "project-1" || r.Header.Get("x-opencode-request") != "request-1" {
			t.Errorf("OpenCode identity headers = %#v", r.Header)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		tools, ok := body["tools"].([]any)
		if !ok || len(tools) < 4 || body["tool_choice"] != "auto" {
			t.Errorf("Zen tool gate body = %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-zen","model":"model-a","choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	}))
	defer server.Close()
	backend, err := NewOpenCodeZenBackend(OpenAIBackendConfig{BaseURL: server.URL + "/v1", APIKey: "test-key", UserAgent: "fallback-agent"})
	if err != nil {
		t.Fatal(err)
	}
	var _ Backend = backend
	_, err = backend.Invoke(context.Background(), Invocation{
		Model: "model-a",
		Messages: []BackendMessage{{Role: "user", Parts: []InputPart{{Kind: PartText, Text: "hello"}}}},
		Metadata: map[string]string{
			InvocationMetadataOpenCodeUserAgent: "opencode/1.2.3 ai-sdk/provider-utils/4.0.23",
			InvocationMetadataOpenCodeSessionID: "session-1",
			InvocationMetadataOpenCodeClient: "ide",
			InvocationMetadataOpenCodeProject: "project-1",
			InvocationMetadataOpenCodeRequest: "request-1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenCodeZenBackendDoesNotInventSessionOrRequestID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "opencode/1.2.3 ai-sdk/provider-utils/4.0" {
			t.Errorf("User-Agent = %q, want configured User-Agent", got)
		}
		for _, name := range []string{"x-opencode-session", "x-opencode-session-id", "x-opencode-request"} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("%s = %q, want empty", name, got)
			}
		}
		if r.Header.Get("x-opencode-client") != "cli" || r.Header.Get("x-opencode-project") != "global" {
			t.Errorf("default OpenCode headers = %#v", r.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if tools, ok := body["tools"].([]any); !ok || len(tools) < 4 || body["tool_choice"] != "auto" {
			t.Errorf("Zen tool gate body = %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-zen","model":"model-a","choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	}))
	defer server.Close()
	backend, err := NewOpenCodeZenBackend(OpenAIBackendConfig{BaseURL: server.URL + "/v1", UserAgent: "opencode/1.2.3 ai-sdk/provider-utils/4.0"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Invoke(context.Background(), Invocation{Model: "model-a"}); err != nil {
		t.Fatal(err)
	}
}

func TestOpenCodeZenBackendAppliesGateToStreaming(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-opencode-session") != "session-stream" || r.Header.Get("x-opencode-session-id") != "session-stream" {
			t.Errorf("stream session headers = %#v", r.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if tools, ok := body["tools"].([]any); !ok || len(tools) < 4 || body["tool_choice"] != "auto" {
			t.Errorf("stream Zen tool gate body = %#v", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	backend, err := NewOpenCodeZenBackend(OpenAIBackendConfig{BaseURL: server.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	stream, err := backend.Stream(context.Background(), Invocation{
		Model: "model-a",
		Metadata: map[string]string{InvocationMetadataOpenCodeSession: "session-stream"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := event.(StreamCompleted); !ok {
		t.Fatalf("stream event = %#v, want completion", event)
	}
}

func TestOpenAIBackendEncodesExtendedOptionsAndExtensions(t *testing.T) {
	n := 3
	logprobs := true
	topLogprobs := 2
	parallelToolCalls := false
	store := false
	frequencyPenalty := 0.25
	presencePenalty := -0.5
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		var body map[string]any
		if err := decoder.Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if body["n"] != json.Number("3") || body["frequency_penalty"] != json.Number("0.25") || body["presence_penalty"] != json.Number("-0.5") || body["max_completion_tokens"] != json.Number("512") {
			t.Errorf("generation options = %#v", body)
		}
		if body["response_format"] == nil || body["stream_options"] == nil {
			t.Errorf("structured response/stream options missing: %#v", body)
		}
		choice, ok := body["tool_choice"].(map[string]any)
		if !ok || choice["type"] != "function" || choice["function"].(map[string]any)["name"] != "lookup" {
			t.Errorf("function tool choice = %#v", body["tool_choice"])
		}
		if body["reasoning_effort"] != "high" || body["user"] != "client-7" || body["service_tier"] != "flex" {
			t.Errorf("request identity/options = %#v", body)
		}
		if body["logprobs"] != true || body["top_logprobs"] != json.Number("2") || body["parallel_tool_calls"] != false || body["store"] != false {
			t.Errorf("boolean/integer options = %#v", body)
		}
		if body["tool_choice"] == nil || body["custom_vendor_option"] == nil {
			t.Errorf("tool choice or extension missing: %#v", body)
		}
		if body["model"] != "model-a" || body["n"] != json.Number("3") || body["stream"] != nil {
			t.Errorf("typed fields did not take precedence over extensions: %#v", body)
		}
		messages, ok := body["messages"].([]any)
		if !ok || len(messages) != 1 {
			t.Fatalf("messages = %#v", body["messages"])
		}
		message, ok := messages[0].(map[string]any)
		if !ok || message["cache_control"] == nil {
			t.Errorf("message extension missing: %#v", messages[0])
		}
		content, ok := message["content"].([]any)
		if !ok || len(content) != 3 {
			t.Fatalf("content parts = %#v", message["content"])
		}
		audio, ok := content[0].(map[string]any)
		if !ok || audio["type"] != "input_audio" || audio["input_audio"] == nil {
			t.Errorf("audio extension was not preserved: %#v", content[0])
		}
		video, ok := content[1].(map[string]any)
		if !ok || video["type"] != "video_url" || video["video_url"] == nil {
			t.Errorf("video extension was not preserved: %#v", content[1])
		}
		file, ok := content[2].(map[string]any)
		if !ok || file["type"] != "file" || file["file"] == nil {
			t.Errorf("file extension was not preserved: %#v", content[2])
		}
		tools, ok := body["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("tools = %#v", body["tools"])
		}
		tool := tools[0].(map[string]any)
		function := tool["function"].(map[string]any)
		if function["strict"] != true {
			t.Errorf("tool extension missing: %#v", function)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-extended","model":"model-a","choices":[]}`)
	}))
	inv := Invocation{
		Model: "model-a",
		Messages: []BackendMessage{{
			Role: "user",
			Parts: []InputPart{
				{
					Kind: PartAudio,
					Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {
						"type": "input_audio",
						"input_audio": map[string]any{"data": "AQID", "format": "wav"},
					}},
				},
				{
					Kind: PartVideo,
					Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {
						"type": "video_url",
						"video_url": map[string]any{"url": "https://example.invalid/frame.mp4"},
					}},
				},
				{
					Kind: PartFile,
					Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {
						"type": "file",
						"file": map[string]any{"file_id": "file-1"},
					}},
				},
			},
			Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {
				"cache_control": map[string]any{"type": "ephemeral"},
			}},
		}},
		Tools: []ToolDefinition{{
			Name: "lookup", Parameters: map[string]any{"type": "object"},
			Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"strict": true}},
		}},
		Options: GenerationOptions{
			MaxCompletionTokens: 512,
			N: &n, FrequencyPenalty: &frequencyPenalty, PresencePenalty: &presencePenalty,
			Logprobs: &logprobs, TopLogprobs: &topLogprobs,
			ReasoningEffort: "high", User: "client-7", ServiceTier: "flex",
			ParallelToolCalls: &parallelToolCalls, Store: &store,
			ResponseFormat: map[string]any{"type": "json_object"},
			StreamOptions: map[string]any{"include_usage": true},
			ToolChoice: &ToolChoice{Mode: "function", Name: "lookup"},
		},
		Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {
			"custom_vendor_option": map[string]any{"large_number": json.Number("9007199254740993")},
			"model": "must-not-override",
			"messages": []any{map[string]any{"role": "assistant", "content": "must-not-override"}},
			"stream": true,
			"n": 99,
		}},
	}
	if _, err := backend.Invoke(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureZenToolsPreservesLargeNumbers(t *testing.T) {
	payload := []byte(`{"custom":{"large":9007199254740993}}`)
	body, err := ensureZenTools(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"large":9007199254740993`) {
		t.Fatalf("Zen request lost numeric precision: %s", body)
	}
}

func TestOpenAIBackendRejectsInvalidToolChoice(t *testing.T) {
	for _, choice := range []*ToolChoice{
		{Mode: "function"},
		{Mode: "auto", Name: "lookup"},
		{Mode: "unsupported"},
	} {
		if _, err := openAIRequest(Invocation{Model: "model-a", Options: GenerationOptions{ToolChoice: choice}}, false); err == nil {
			t.Errorf("openAIRequest accepted invalid tool choice %+v", choice)
		}
	}
}

func TestOpenCodeZenBackendRejectsNonProviderUtilsUserAgent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "opencode/1.2.3 ai-sdk/provider-utils/4.0" {
			t.Errorf("User-Agent = %q, want configured fallback", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-zen","model":"model-a","choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	}))
	defer server.Close()
	backend, err := NewOpenCodeZenBackend(OpenAIBackendConfig{
		BaseURL: server.URL + "/v1",
		UserAgent: "opencode/1.2.3 ai-sdk/provider-utils/4.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = backend.Invoke(context.Background(), Invocation{
		Model: "model-a",
		Metadata: map[string]string{
			InvocationMetadataOpenCodeUserAgent: "opencode/1.2.3 ai-sdk/openai/5.0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenCodeZenBackendModelsUseDefaultIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("User-Agent"); got != "configured-agent" {
			t.Errorf("User-Agent = %q", got)
		}
		if r.Header.Get("x-opencode-client") != "cli" || r.Header.Get("x-opencode-project") != "global" {
			t.Errorf("default OpenCode headers = %#v", r.Header)
		}
		for _, name := range []string{"x-opencode-session", "x-opencode-session-id", "x-opencode-request"} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("%s = %q, want empty", name, got)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[]}`)
	}))
	defer server.Close()
	backend, err := NewOpenCodeZenBackend(OpenAIBackendConfig{BaseURL: server.URL + "/v1", UserAgent: "configured-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Models(context.Background()); err != nil {
		t.Fatal(err)
	}
}
