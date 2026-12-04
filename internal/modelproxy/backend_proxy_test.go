// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForwardChatUnaryUsesBackendAndPreservesOpenAIResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request["model"] != "upstream-model" {
			t.Errorf("upstream model = %#v", request["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-1","object":"chat.completion","model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()
	provider := &Provider{ID: "test", BaseURL: upstream.URL + "/v1", APIKey: "secret", RetryDelayMS: 0}
	backend, err := newProviderBackend(provider)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{
		cfg: &Config{Providers: []Provider{*provider}},
		logger: log.New(io.Discard, "", 0),
		tracker: newShipTracker(),
		sat: make(map[string]*saturationState),
		backends: testBackendRegistry(map[string]Backend{"test": backend}),
	}
	body := []byte(`{"model":"provider/model","messages":[{"role":"user","content":"hi"}]}`)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	p.forwardChatUnary(recorder, request, provider, "upstream-model", body, "Enterprise", "provider/model", 0, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	choices := response["choices"].([]any)
	if choices[0].(map[string]any)["message"].(map[string]any)["content"] != "hello" {
		t.Fatalf("response = %#v", response)
	}
	stats := p.tracker.snapshot()
	if len(stats) != 1 || stats[0].Successes != 1 || stats[0].PromptTokens != 3 || stats[0].CompletionTokens != 2 {
		t.Fatalf("tracker stats = %+v", stats)
	}
}

func TestForwardChatUnaryRetriesSaturationThroughBackend(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"rate limit","type":"rate_limit_error","code":"rate_limit_exceeded","vendor_detail":"keep"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp-2","model":"model-a","choices":[{"index":0,"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	provider := &Provider{ID: "test", BaseURL: upstream.URL, RetryDelayMS: 0, MaxRetries: 1}
	backend, err := newProviderBackend(provider)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{
		cfg: &Config{Providers: []Provider{*provider}},
		logger: log.New(io.Discard, "", 0),
		tracker: newShipTracker(),
		sat: make(map[string]*saturationState),
		backends: testBackendRegistry(map[string]Backend{"test": backend}),
	}
	body := []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	p.forwardChatUnary(recorder, request, provider, "model-a", body, "Voyager", "model-a", 0, "")
	if recorder.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("status=%d calls=%d body=%s", recorder.Code, calls.Load(), recorder.Body.String())
	}
	stats := p.tracker.snapshot()
	if len(stats) != 1 || stats[0].Retries != 1 || stats[0].Successes != 1 {
		t.Fatalf("tracker stats = %+v", stats)
	}
}

func TestForwardChatUnaryPreservesProviderErrorExtensions(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"message":"bad request","type":"invalid_request_error","code":"bad_param","param":"model"}}`)
	}))
	defer upstream.Close()
	provider := &Provider{ID: "test", BaseURL: upstream.URL}
	backend, err := newProviderBackend(provider)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{
		cfg: &Config{Providers: []Provider{*provider}},
		logger: log.New(io.Discard, "", 0),
		tracker: newShipTracker(),
		sat: make(map[string]*saturationState),
		backends: testBackendRegistry(map[string]Backend{"test": backend}),
	}
	body := []byte(`{"model":"model-a","messages":[]}`)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	p.forwardChatUnary(recorder, request, provider, "model-a", body, "Defiant", "model-a", 0, "")
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusBadRequest || response["error"].(map[string]any)["param"] != "model" {
		t.Fatalf("status=%d response=%#v", recorder.Code, response)
	}
}

func TestProviderRequestTimeoutDefaults(t *testing.T) {
	if got := providerRequestTimeout(&Provider{ID: "zen-test"}); got != 15*time.Second {
		t.Fatalf("Zen timeout = %s", got)
	}
	if got := providerRequestTimeout(&Provider{ID: "generic"}); got != 30*time.Second {
		t.Fatalf("generic timeout = %s", got)
	}
	if got := providerRequestTimeout(&Provider{Timeout: 7 * time.Second}); got != 7*time.Second {
		t.Fatalf("configured timeout = %s", got)
	}
}

func TestOpenAIInvocationMetadataUsesZenSessionHeaderPriority(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	request.Header.Set("X-Session-Id", "legacy-session")
	request.Header.Set("x-opencode-session", "session-header")
	request.Header.Set("x-opencode-session-id", "session-id-header")
	metadata := openAIInvocationMetadata(request, "routing-session")
	if metadata[InvocationMetadataOpenCodeSessionID] != "session-id-header" ||
		metadata[InvocationMetadataClientSessionID] != "session-id-header" {
		t.Fatalf("session metadata = %+v", metadata)
	}
}

func TestProxyModelInfoAndModelSetShareOneCatalogSnapshot(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"model-a","object":"model"}]}`)
	}))
	defer upstream.Close()
	provider := Provider{ID: "test", BaseURL: upstream.URL + "/v1"}
	backend, err := newProviderBackend(&provider)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{
		logger:   log.New(io.Discard, "", 0),
		catalogs: make(map[string]providerModelCatalog),
		backends: testBackendRegistry(map[string]Backend{"test": backend}),
	}
	infos := p.providerModelInfo(provider)
	if len(infos) != 1 || infos[0].ID != "model-a" {
		t.Fatalf("provider model info = %#v", infos)
	}
	if !p.providerModelSet(provider)["model-a"] {
		t.Fatal("model ID set does not contain model-a")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream catalog requests = %d, want one shared snapshot", got)
	}
}

func TestBackendForProviderFailsClosedOnInitializationError(t *testing.T) {
	provider := &Provider{ID: "broken", BaseURL: "%"}
	proxy := &Proxy{backends: NewBackendRegistry([]Provider{*provider})}

	backend, err := proxy.backendForProvider(provider)
	if backend != nil {
		t.Fatalf("backend = %T, want nil", backend)
	}
	providerErr, ok := IsProviderError(err)
	if !ok || providerErr.Kind != ProviderErrorInternal {
		t.Fatalf("backend error = %v, want normalized internal provider error", err)
	}
	if !strings.Contains(providerErr.Message, "backend initialization failed") {
		t.Fatalf("backend error = %q, want initialization diagnostic", providerErr.Message)
	}
}

func TestBackendForProviderRejectsMissingAdapter(t *testing.T) {
	proxy := &Proxy{backends: NewBackendRegistry(nil)}
	backend, err := proxy.backendForProvider(&Provider{ID: "missing"})
	if backend != nil {
		t.Fatalf("backend = %T, want nil", backend)
	}
	providerErr, ok := IsProviderError(err)
	if !ok || providerErr.Kind != ProviderErrorInternal || !strings.Contains(providerErr.Message, "no backend adapter") {
		t.Fatalf("backend error = %v, want normalized missing-adapter diagnostic", err)
	}
}

func TestProviderHTTPClientPreservesDefaultProxyTransport(t *testing.T) {
	client := newProviderHTTPClient(&Provider{})
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy == nil {
		t.Fatal("provider transport dropped the default environment proxy")
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("provider transport dropped default HTTP/2 behavior")
	}
}

func TestProviderRetryDelayPrefersRetryAfter(t *testing.T) {
	provider := &Provider{RetryDelayMS: 250}
	if got := providerRetryDelay(provider, ProviderError{RetryAfter: 3 * time.Second}); got != 3*time.Second {
		t.Fatalf("retry delay = %s, want Retry-After", got)
	}
	if got := providerRetryDelay(provider, ProviderError{}); got != 250*time.Millisecond {
		t.Fatalf("retry delay = %s, want configured provider delay", got)
	}
}

func TestUnaryProxyExecutionPolicyHonorsRetryAfter(t *testing.T) {
	provider := &Provider{ID: "test", RetryDelayMS: 100}
	p := &Proxy{}
	decision := p.newUnaryProxyExecutionPolicy(nil, "", "model", "Enterprise").onFailure(
		unaryExecutionTarget{provider: provider},
		ProviderError{Kind: ProviderErrorUnavailable, Retryable: true, RetryAfter: 2 * time.Second},
		1, 2,
	)
	if !decision.retry || !decision.wait {
		t.Fatalf("retry decision = %+v, want retry with wait", decision)
	}
	if decision.delay != 2*time.Second {
		t.Fatalf("retry delay = %s, want Retry-After 2s", decision.delay)
	}
}

func TestUnaryProxyExecutionPolicySaturationUsesCooldownGate(t *testing.T) {
	provider := &Provider{ID: "test", RetryDelayMS: 100}
	p := &Proxy{logger: log.New(io.Discard, "", 0)}
	decision := p.newUnaryProxyExecutionPolicy(nil, "", "model", "Enterprise").onFailure(
		unaryExecutionTarget{provider: provider},
		ProviderError{Kind: ProviderErrorRateLimited, Retryable: true, RetryAfter: 3 * time.Second},
		1, 2,
	)
	if !decision.retry || decision.wait || decision.delay != 0 {
		t.Fatalf("saturation decision = %+v, want retry through cooldown gate without retry sleep", decision)
	}
	p.satMu.Lock()
	state := p.sat[provider.ID]
	p.satMu.Unlock()
	if state == nil || state.retryAfter != 3*time.Second {
		t.Fatalf("saturation state = %+v, want 3s Retry-After cooldown", state)
	}
}
