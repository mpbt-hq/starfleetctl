// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHealthStateRoundtrip(t *testing.T) {
	root := t.TempDir()
	state := &HealthState{
		At:    time.Now(),
		Probe: true,
		Models: map[string]ModelHealth{
			"nim-proxy/nvidia/nemotron-3-ultra-550b-a55b": {
				ID:       "nim-proxy/nvidia/nemotron-3-ultra-550b-a55b",
				Provider: "nim-proxy",
				Served:   true,
				Status:   StatusOK,
				Detail:   "ok",
			},
		},
	}
	if err := WriteHealthState(root, state); err != nil {
		t.Fatalf("WriteHealthState: %v", err)
	}
	loaded := LoadHealthState(root)
	if len(loaded.Models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(loaded.Models))
	}
	mh, ok := loaded.Get("nim-proxy/nvidia/nemotron-3-ultra-550b-a55b")
	if !ok {
		t.Fatal("model not found after roundtrip")
	}
	if mh.Status != StatusOK {
		t.Errorf("status mismatch: %s != %s", mh.Status, StatusOK)
	}
	if !loaded.Probe {
		t.Error("Probe flag not preserved")
	}
}

// seedCheckConfig writes a model-proxy.yaml with one direct provider pointing
// at the given upstream, so RunCheck's catalog source (ProxyModelInfos) and
// served-set fetch both hit the same /v1/models endpoint.
func seedCheckConfig(t *testing.T, root, upstreamURL string, maxRetries int) {
	t.Helper()
	confDir := filepath.Join(root, ".starfleet-ai", "conf")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	proxyYaml := "model_proxy:\n" +
		"  listen_addr: \"127.0.0.1:12345\"\n" +
		"  providers:\n" +
		"    - id: \"nim-proxy\"\n" +
		"      name: \"NVIDIA NIM\"\n" +
		"      base_url: \"" + upstreamURL + "\"\n" +
		"      api_key: \"test-key\"\n" +
		"      model_filter: \"all\"\n" +
		"      direct: true\n" +
		"      max_retries: " + strconv.Itoa(maxRetries) + "\n" +
		"      retry_delay_ms: 1\n"
	if err := os.WriteFile(filepath.Join(confDir, "model-proxy.yaml"), []byte(proxyYaml), 0o644); err != nil {
		t.Fatal(err)
	}
}

// upstreamServingModels returns an httptest server that serves /v1/models and
// (optionally) /chat/completions.
func upstreamServingModels(t *testing.T, chat func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"data":[{"id":"model-a","object":"model"},{"id":"model-b","object":"model"}]}`))
		case "/chat/completions":
			if chat != nil {
				chat(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	return srv
}

func TestRunCheck_ServedOK(t *testing.T) {
	upstream := upstreamServingModels(t, nil)
	defer upstream.Close()

	root := t.TempDir()
	seedCheckConfig(t, root, upstream.URL, 0)

	report, err := RunCheck(root, false)
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if report.OK != 2 {
		t.Errorf("OK=2, got %d", report.OK)
	}
	for _, mh := range report.Models {
		if mh.ID != "model-a" && mh.ID != "model-b" {
			t.Errorf("unexpected model id: %s", mh.ID)
		}
		if mh.Status != StatusOK {
			t.Errorf("model %s status: %s, want %s", mh.ID, mh.Status, StatusOK)
		}
		if !mh.Served {
			t.Errorf("model %s should be served", mh.ID)
		}
	}
}

func TestRunCheck_Probe_Success(t *testing.T) {
	upstream := upstreamServingModels(t, nil)
	defer upstream.Close()

	root := t.TempDir()
	seedCheckConfig(t, root, upstream.URL, 0)

	report, err := RunCheck(root, true)
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if report.OK != 2 {
		t.Errorf("OK=2, got %d", report.OK)
	}
	for _, mh := range report.Models {
		if mh.Status != StatusOK {
			t.Errorf("model %s status: %s, want %s", mh.ID, mh.Status, StatusOK)
		}
		if mh.Retries != 0 {
			t.Errorf("model %s retries should be 0, got %d", mh.ID, mh.Retries)
		}
	}
}

func TestRunCheckPreservesKnownModelsAsUnknownWhenCatalogFails(t *testing.T) {
	root := t.TempDir()
	cfg := &Config{Providers: []Provider{{
		ID: "broken", BaseURL: "%", Direct: true,
	}}}
	state := &HealthState{Models: map[string]ModelHealth{
		"broken/model-a": {
			ID: "broken/model-a", Provider: "broken", Served: true,
			Status: StatusOK, Reachable: true, CheckedAt: time.Now(),
		},
	}}
	if err := WriteHealthState(root, state); err != nil {
		t.Fatal(err)
	}
	report, err := runCheckWithConfig(cfg, root, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.Total != 1 || report.Unknown != 1 || len(report.Models) != 1 {
		t.Fatalf("report = %+v, want one unknown model retained from the previous health state", report)
	}
	got := report.Models[0]
	if got.ID != "broken/model-a" || got.Status != StatusUnknown ||
		!strings.Contains(got.Detail, "provider catalog unavailable") ||
		got.Reachable || got.ToolCalls != nil {
		t.Fatalf("model health = %+v, want unknown catalog availability with stale probe data cleared", got)
	}
}

func TestRunCheck_Probe_HardFail_404(t *testing.T) {
	upstream := upstreamServingModels(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"message":"Not found for account","type":"not_found"}}`))
	})
	defer upstream.Close()

	root := t.TempDir()
	seedCheckConfig(t, root, upstream.URL, 0)

	report, err := RunCheck(root, true)
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if report.Failed != 2 {
		t.Errorf("Failed=2, got %d", report.Failed)
	}
	for _, mh := range report.Models {
		if mh.Status != StatusFailed {
			t.Errorf("model %s status: %s, want %s", mh.ID, mh.Status, StatusFailed)
		}
		if !strings.Contains(mh.Detail, "Not found for account") || strings.Contains(mh.Detail, "HTTP 404") {
			t.Errorf("detail should contain normalized not-found message without HTTP status: %s", mh.Detail)
		}
	}
}

func TestRunCheck_Probe_TransientRetries_ThenOK(t *testing.T) {
	attempts := map[string]int{}
	var attemptsMu sync.Mutex
	upstream := upstreamServingModels(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		attemptsMu.Lock()
		attempts[req.Model]++
		n := attempts[req.Model]
		attemptsMu.Unlock()
		if n <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"ResourceExhausted: rate limit","type":"rate_limit"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
	})
	defer upstream.Close()

	root := t.TempDir()
	seedCheckConfig(t, root, upstream.URL, 2)

	report, err := RunCheck(root, true)
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if report.OK != 2 {
		t.Errorf("OK=2, got %d", report.OK)
	}
	for _, mh := range report.Models {
		if mh.Status != StatusOK {
			t.Errorf("model %s status: %s, want %s", mh.ID, mh.Status, StatusOK)
		}
		if mh.Retries != 2 {
			t.Errorf("model %s retries should be 2, got %d", mh.ID, mh.Retries)
		}
	}
}

func TestRunCheck_Probe_TransientExhausted_Degraded(t *testing.T) {
	upstream := upstreamServingModels(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"message":"ResourceExhausted: rate limit","type":"rate_limit"}}`))
	})
	defer upstream.Close()

	root := t.TempDir()
	seedCheckConfig(t, root, upstream.URL, 2)

	report, err := RunCheck(root, true)
	if err != nil {
		t.Fatalf("RunCheck: %v", err)
	}
	if report.Degraded != 2 {
		t.Errorf("Degraded=2, got %d", report.Degraded)
	}
	for _, mh := range report.Models {
		if mh.Status != StatusDegraded {
			t.Errorf("model %s status: %s, want %s", mh.ID, mh.Status, StatusDegraded)
		}
		if mh.Retries != 2 {
			t.Errorf("model %s retries should be 2, got %d", mh.ID, mh.Retries)
		}
		if !strings.HasPrefix(mh.Detail, "transient:") {
			t.Errorf("detail should be transient-prefixed: %s", mh.Detail)
		}
	}
}

// TestProbeAgentCapability_ToolCall verifies the capability probe recognizes a
// chat reply carrying tool_calls as tool-call capable.
type probeTestBackend struct {
	invoke func(context.Context, Invocation) (BackendResponse, error)
}

func (b probeTestBackend) Models(context.Context) (ModelCatalog, error) {
	return ModelCatalog{}, nil
}

func (b probeTestBackend) Invoke(ctx context.Context, invocation Invocation) (BackendResponse, error) {
	return b.invoke(ctx, invocation)
}

func (b probeTestBackend) Stream(context.Context, Invocation) (EventStream, error) {
	return nil, fmt.Errorf("stream not implemented")
}

func TestProbeAgentCapability_ToolCall(t *testing.T) {
	backend := probeTestBackend{invoke: func(_ context.Context, invocation Invocation) (BackendResponse, error) {
		if invocation.Model != "model-x" || !invocation.ReplaySafe {
			t.Fatalf("invocation = %+v, want replay-safe model-x request", invocation)
		}
		if invocation.Options.ToolChoice == nil || invocation.Options.ToolChoice.Mode != "function" || invocation.Options.ToolChoice.Name != "e2e_check" {
			t.Fatalf("tool choice = %+v, want forced e2e_check function", invocation.Options.ToolChoice)
		}
		if len(invocation.Tools) != 1 || invocation.Tools[0].Name != "e2e_check" {
			t.Fatalf("tools = %+v, want e2e_check", invocation.Tools)
		}
		return BackendResponse{Choices: []BackendChoice{{
			Parts: []ResponsePart{{Kind: PartToolCall, ToolCall: &ToolCall{Name: "e2e_check", Arguments: "{}"}}},
		}}}, nil
	}}
	got, note := probeAgentCapability(backend, "model-x", 5*time.Second)
	if !got || note != "tool_calls ok" {
		t.Fatalf("probeAgentCapability = %t, %q; want true, tool_calls ok", got, note)
	}
}

func TestProbeAgentCapability_NoToolCall(t *testing.T) {
	backend := probeTestBackend{invoke: func(context.Context, Invocation) (BackendResponse, error) {
		return BackendResponse{Choices: []BackendChoice{{
			Parts: []ResponsePart{{Kind: PartText, Text: "ok here is my text answer"}},
		}}}, nil
	}}
	got, note := probeAgentCapability(backend, "model-x", 5*time.Second)
	if got || !strings.Contains(note, "no tool_calls") {
		t.Fatalf("probeAgentCapability = %t, %q; want no tool call", got, note)
	}
}

func TestProbeAgentCapability_ProviderError(t *testing.T) {
	backend := probeTestBackend{invoke: func(context.Context, Invocation) (BackendResponse, error) {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorNotFound, Message: "model not found"}
	}}
	got, note := probeAgentCapability(backend, "model-x", 5*time.Second)
	if got || !strings.Contains(note, "model not found") || strings.Contains(note, "HTTP") {
		t.Fatalf("probeAgentCapability = %t, %q; want normalized provider error", got, note)
	}
}

func TestProbeModelUsesConfiguredTimeout(t *testing.T) {
	timeout := 250 * time.Millisecond
	backend := probeTestBackend{invoke: func(ctx context.Context, _ Invocation) (BackendResponse, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("probe context has no deadline")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || remaining > timeout {
			t.Fatalf("probe deadline remaining = %s, want >0 and <= %s", remaining, timeout)
		}
		return BackendResponse{}, nil
	}}
	_, _, ok := probeModel(backend, Provider{}, "model-x", timeout)
	if !ok {
		t.Fatal("probeModel failed")
	}
}

func TestProbeModelRetriesNormalizedProviderError(t *testing.T) {
	calls := 0
	backend := probeTestBackend{invoke: func(_ context.Context, invocation Invocation) (BackendResponse, error) {
		calls++
		if invocation.Model != "model-x" || !invocation.ReplaySafe || invocation.Options.MaxOutputTokens != 1 {
			t.Fatalf("probe invocation = %+v, want replay-safe one-token ping", invocation)
		}
		if calls == 1 {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limited", Retryable: true}
		}
		return BackendResponse{}, nil
	}}
	detail, retries, ok := probeModel(backend, Provider{MaxRetries: 1}, "model-x", 30*time.Second)
	if !ok || retries != 1 || calls != 2 || detail != "" {
		t.Fatalf("probeModel = (%q, %d, %t), calls=%d; want (empty, 1, true), 2 calls", detail, retries, ok, calls)
	}
}

func TestProbeModelReportsExhaustedTransientFailure(t *testing.T) {
	backend := probeTestBackend{invoke: func(context.Context, Invocation) (BackendResponse, error) {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limited", Retryable: true}
	}}
	detail, retries, ok := probeModel(backend, Provider{MaxRetries: 1}, "model-x", 30*time.Second)
	if ok || retries != 1 || !strings.HasPrefix(detail, "transient:") {
		t.Fatalf("probeModel = (%q, %d, %t); want transient failure after one retry", detail, retries, ok)
	}
}

// TestHealthState_ToolCallsRoundtrip checks the capability verdict survives a
// persist/load cycle.
func TestHealthState_ToolCallsRoundtrip(t *testing.T) {
	root := t.TempDir()
	tc := true
	state := &HealthState{
		At:    time.Now(),
		Probe: true,
		Models: map[string]ModelHealth{
			"nim-proxy/m": {ID: "nim-proxy/m", Provider: "nim-proxy", Served: true, Status: StatusOK, Reachable: true, ToolCalls: &tc},
		},
	}
	if err := WriteHealthState(root, state); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded := LoadHealthState(root)
	mh, _ := loaded.Get("nim-proxy/m")
	if mh.ToolCalls == nil || *mh.ToolCalls != true {
		t.Errorf("ToolCalls verdict lost in roundtrip: %+v", mh.ToolCalls)
	}
}

func TestStatusOfErrorReadsLegacyHTTPStatusOnly(t *testing.T) {
	if got := statusOfError(ProviderError{Kind: ProviderErrorRateLimited, Retryable: true}); got != 0 {
		t.Fatalf("statusOfError(normalized) = %d, want no transport status", got)
	}
	if got := statusOfError(fmt.Errorf("models: upstream HTTP 503")); got != http.StatusServiceUnavailable {
		t.Fatalf("statusOfError(legacy) = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestFetchModelsRetryUsesBackendRetryability(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
	}))
	defer server.Close()

	ids, err := fetchModelsRetry(Provider{ID: "test", BaseURL: server.URL, MaxRetries: 1, RetryDelayMS: 1})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(ids) != 1 || ids[0] != "model-a" {
		t.Fatalf("calls=%d ids=%v, want two calls and model-a", calls, ids)
	}
}
