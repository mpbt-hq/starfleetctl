// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metux/starfleetctl/internal/config"
)

// testProxy builds a Proxy pointing at a single upstream test server that
// serves /models and /chat/completions via the given handler.
func testProxy(t *testing.T, upstream http.Handler) (*Proxy, *httptest.Server) {
	return testProxyRetries(t, upstream, 2)
}

// testProxyRetries is testProxy with an explicit provider retry budget, for
// cases where the budget itself is part of the behaviour under test (the
// production default is 0 — a single attempt).
func testProxyRetries(t *testing.T, upstream http.Handler, maxRetries int) (*Proxy, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{{
			ID:           "test",
			Name:         "Test",
			BaseURL:      srv.URL,
			APIKey:       "k",
			MaxRetries:   maxRetries,
			RetryDelayMS: 1,
		}},
	}
	return New(cfg), srv
}

// modelsHandler serves a fixed model catalog.
func modelsHandler(models ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			data := make([]map[string]string, 0, len(models))
			for _, id := range models {
				data = append(data, map[string]string{"id": id})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		w.WriteHeader(404)
	})
}

func postChat(t *testing.T, p *Proxy, model string, stream bool) *http.Response {
	return postChatAuth(t, p, model, stream, "")
}

func postChatAuth(t *testing.T, p *Proxy, model string, stream bool, auth string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": model, "messages": []any{}, "stream": stream})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	return w.Result()
}

func getShips(t *testing.T, p *Proxy) []ShipStats {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/ships", nil)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	var out struct {
		Ships []ShipStats `json:"ships"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode ships: %v", err)
	}
	return out.Ships
}

func TestModelsConsolidated(t *testing.T) {
	p, _ := testProxy(t, modelsHandler("m-a", "m-b"))
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	seen := map[string]bool{}
	for _, m := range out.Data {
		seen[m.ID] = true
	}
	if !seen["m-a"] || !seen["m-b"] {
		t.Fatalf("models = %v, want m-a and m-b", out.Data)
	}
}

func TestChatRoutesToUpstream(t *testing.T) {
	var gotAuth string
	var gotModel string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "resp", "choices": []any{}})
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", false)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotAuth != "Bearer k" {
		t.Fatalf("authorization = %q, want Bearer k", gotAuth)
	}
	if gotModel != "m1" {
		t.Fatalf("upstream model = %q, want m1", gotModel)
	}
}

func TestChatPrefixRouting(t *testing.T) {
	var gotModel string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "resp"})
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "test/m1", false)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotModel != "m1" {
		t.Fatalf("upstream model = %q, want m1 (prefix stripped)", gotModel)
	}
}

func TestChatUnknownModel(t *testing.T) {
	p, _ := testProxy(t, modelsHandler("m1"))
	resp := postChat(t, p, "nope", false)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestChatRetriesTransient(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"transient"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ok"})
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", false)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after retry (calls=%d)", resp.StatusCode, calls.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestChatNonTransientNotRetried(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad request"}}`)
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", false)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
}

// nimDegradedBody is the verbatim shape NIM answers with when one of its
// functions has flipped to DEGRADED: a backend/cluster fault that is entirely
// independent of our request, yet delivered with HTTP 400.
const nimDegradedBody = `{"status":400,"title":"Bad Request","detail":"Function id '948fe171-ce7a-4332-8bc0-5e14e90259f9': DEGRADED function cannot be invoked"}`

// TestChatDegradedFunctionFaultRetried: a direct model route runs with the
// production retry budget of a single attempt. The DEGRADED-function fault must
// still get one more attempt instead of being handed to the client as a client
// error, because the fault lives upstream and typically clears immediately.
func TestChatDegradedFunctionFaultRetried(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, nimDegradedBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ok"})
	})
	p, _ := testProxyRetries(t, upstream, 0)
	resp := postChat(t, p, "m1", false)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after fault retry (calls=%d)", resp.StatusCode, calls.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

// TestChatDegradedFunctionFaultBudgetBounded: an upstream that stays degraded
// must stop at the lifted budget of 2 attempts and surface the original status
// — one extra attempt, never a retry storm.
func TestChatDegradedFunctionFaultBudgetBounded(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, nimDegradedBody)
	})
	p, _ := testProxyRetries(t, upstream, 0)
	resp := postChat(t, p, "m1", false)
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400 from upstream", resp.StatusCode)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2 (bounded lift from 1 attempt)", calls.Load())
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "DEGRADED function") {
		t.Fatalf("relay lost the upstream detail: %q", string(body))
	}
}

// TestChatDegradedFunctionReroutesStrategy: on a strategy route the fault must
// behave like a server error — open the breaker on the failing model and
// re-route to the next one instead of burning retries on a dead function.
func TestChatDegradedFunctionReroutesStrategy(t *testing.T) {
	var gotModels []string
	var mu sync.Mutex
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}, {"id": "m2"}}})
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotModels = append(gotModels, body.Model)
		first := len(gotModels) == 1
		mu.Unlock()
		if body.Model == "m1" && first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, nimDegradedBody)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "resp", "choices": []any{}})
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{
			{ID: "upstream", Name: "Upstream", BaseURL: srv.URL, APIKey: "k", MaxRetries: 0, RetryDelayMS: 1},
			{ID: "meta-model", Name: "Meta Models", Type: typeMetaModel},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID:             "heavy",
			Description:    "Heavy duty",
			EffectiveLimit: 64000,
			Strategy:       "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "upstream", Priority: 1},
				{ID: "m2", Provider: "upstream", Priority: 2},
			},
		}},
	}
	p := New(cfg)

	resp := postChat(t, p, "heavy", false)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after strategy re-route", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotModels) < 2 || gotModels[0] != "m1" || gotModels[1] != "m2" {
		t.Fatalf("upstream model requests = %v, want [m1 m2]", gotModels)
	}
}

// TestChatStreamingRetriesEarlyDegradedFunction: some backends report the same
// fault as a structured error event inside a 200 stream. Before any content
// it must be absorbed and retried, not forwarded to the client.
func TestChatStreamingRetriesEarlyDegradedFunction(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"Function id '948fe171-ce7a-4332-8bc0-5e14e90259f9': DEGRADED function cannot be invoked\"}}\n\n")
			f.Flush()
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		f.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	})
	p, _ := testProxyRetries(t, upstream, 0)
	resp := postChat(t, p, "m1", true)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if strings.Contains(s, "DEGRADED function") {
		t.Fatalf("client saw the upstream fault, proxy must absorb it: %q", s)
	}
	if !strings.Contains(s, `"hi"`) || !strings.Contains(s, "data: [DONE]") {
		t.Fatalf("client stream wrong, want the successful retry content: %q", s)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestChatStreamingPassthrough(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		f.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", true)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("missing [DONE] sentinel in stream: %q", string(body))
	}
}

// TestChatStreamingInterrupted simulates an upstream that cuts the connection
// mid-stream (after real chunks, before [DONE]). The proxy must emit a
// structured error event + [DONE] instead of returning a silently truncated
// stream.
func TestChatStreamingInterrupted(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		calls.Add(1)
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
		_, _ = fmt.Fprint(buf, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_ = buf.Flush()
		conn.Close()
	})
	p, _ := testProxyRetries(t, upstream, 2)
	resp := postChat(t, p, "m1", true)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if !strings.Contains(s, "stream_interrupted") {
		t.Fatalf("missing error event after interrupted stream: %q", s)
	}
	if strings.Count(s, "stream_interrupted") != 1 || strings.Count(s, `"hi"`) != 1 {
		t.Fatalf("interrupted stream contains duplicated output: %q", s)
	}
	if !strings.Contains(s, "data: [DONE]") {
		t.Fatalf("missing [DONE] after interrupted stream: %q", s)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 after client-visible content", calls.Load())
	}
}

// TestChatStreamingFlushesBeforeUpstreamCompletes proves the proxy flushes a
// complete SSE event to a real HTTP client while the upstream is still open.
func TestChatStreamingFlushesBeforeUpstreamCompletes(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseUpstream()

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	})
	p, _ := testProxy(t, upstream)
	proxyServer := httptest.NewServer(p)
	defer proxyServer.Close()

	req, err := http.NewRequest(http.MethodPost, proxyServer.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("proxy did not flush response headers before upstream completed: %v", err)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil {
		t.Fatalf("read first SSE line: %v", err)
	}
	if !strings.Contains(line, `"first"`) {
		t.Fatalf("first streamed line = %q, want first content chunk", line)
	}
	releaseUpstream()
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// TestChatStreamingPrecontentKeepaliveEndsWithoutRetry verifies that once a
// downstream keepalive commits the response, an upstream interruption is
// terminal and the proxy does not retry another model.
func TestChatStreamingPrecontentKeepaliveEndsWithoutRetry(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer releaseUpstream()
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		if calls.Add(1) == 1 {
			// The upstream must commit its response headers before becoming
			// silent; otherwise the proxy is still waiting in Client.Do and
			// cannot yet send downstream SSE keepalives.
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-release
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	p, _ := testProxyRetries(t, upstream, 2)
	proxyServer := httptest.NewServer(p)
	defer proxyServer.Close()

	req, err := http.NewRequest(http.MethodPost, proxyServer.URL+"/v1/chat/completions", strings.NewReader("{\"model\":\"m1\",\"messages\":[],\"stream\":true}"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("proxy did not send a pre-content keepalive: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read pre-content keepalive: %v", err)
	}
	if !strings.Contains(line, ": keepalive") {
		t.Fatalf("first downstream SSE line = %q, want keepalive comment", line)
	}
	releaseUpstream()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read terminal SSE error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Length"); got != "" {
		t.Fatalf("downstream Content-Length = %q, want removed for transformed SSE stream", got)
	}
	if strings.Contains(string(body), "recovered") || !strings.Contains(string(body), "stream_interrupted") ||
		!strings.Contains(string(body), "data: [DONE]") {
		t.Fatalf("committed stream must end with one terminal interruption error: %q", body)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 after downstream headers were committed", calls.Load())
	}
}
// TestChatStreamingFailureUpdatesStrategyMetrics verifies an interrupted
// client-visible stream is counted as a strategy failure and is not rerouted.
func TestChatStreamingFailureUpdatesStrategyMetrics(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}, {"id": "m2"}}})
			return
		}
		calls.Add(1)
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
		_, _ = fmt.Fprint(buf, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		_ = buf.Flush()
		conn.Close()
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{
			{ID: "upstream", Name: "Upstream", BaseURL: srv.URL, APIKey: "k", MaxRetries: 2, RetryDelayMS: 1},
			{ID: "meta-model", Name: "Meta Models", Type: typeMetaModel},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy", Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "upstream", Priority: 1},
				{ID: "m2", Provider: "upstream", Priority: 2},
			},
		}},
	}
	p := New(cfg)
	resp := postChat(t, p, "heavy", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "stream_interrupted") {
		t.Fatalf("missing interrupted stream error: %q", body)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1; stream must not reroute after content", calls.Load())
	}
	ss := p.getStrategy("heavy")
	metrics := ss.ModelMetrics["m1"]
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if metrics.ErrorCount != 1 || metrics.ConsecutiveFailures != 1 {
		t.Fatalf("m1 metrics = %+v, want one consecutive failure", metrics)
	}
}

// TestChatNonStreamingReadErrorUpdatesStrategyMetrics verifies that a body
// read failure after a successful HTTP response is recorded as a strategy
// failure rather than a successful request.
func TestChatNonStreamingReadErrorUpdatesStrategyMetrics(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}, {"id": "m2"}}})
			return
		}
		hj := w.(http.Hijacker)
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_, _ = fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{\"choices\":[]}")
		_ = buf.Flush()
		_ = conn.Close()
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{
			{ID: "upstream", Name: "Upstream", BaseURL: srv.URL, APIKey: "k"},
			{ID: "meta-model", Name: "Meta Models", Type: typeMetaModel},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy", Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "upstream", Priority: 1},
				{ID: "m2", Provider: "upstream", Priority: 2},
			},
		}},
	}
	p := New(cfg)
	resp := postChat(t, p, "heavy", false)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	ss := p.getStrategy("heavy")
	metrics := ss.ModelMetrics["m1"]
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if metrics.ErrorCount != 1 || metrics.ConsecutiveFailures != 1 {
		t.Fatalf("m1 metrics = %+v, want one body-read failure", metrics)
	}
}

// TestChatStreamingRetriesInterruptedBeforeContent verifies that an upstream
// disconnect before any model content is exposed is retried transparently.
func TestChatStreamingRetriesInterruptedBeforeContent(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		if calls.Add(1) == 1 {
			hj := w.(http.Hijacker)
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_, _ = fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n: ping\n\n")
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"recovered\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	p, _ := testProxyRetries(t, upstream, 0)
	resp := postChat(t, p, "m1", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if strings.Contains(s, "stream_interrupted") || strings.Contains(s, ": ping") || !strings.Contains(s, "recovered") {
		t.Fatalf("client should see only the successful retry, got %q", s)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

// TestChatStreamingInterruptedBeforeContentReroutesStrategy verifies that a
// pre-content disconnect opens the failing model and falls back to the next
// strategy model without committing an error or partial stream to the client.
func TestChatStreamingInterruptedBeforeContentReroutesStrategy(t *testing.T) {
	var callsMu sync.Mutex
	var gotModels []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}, {"id": "m2"}}})
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		callsMu.Lock()
		gotModels = append(gotModels, req["model"])
		call := len(gotModels)
		callsMu.Unlock()
		if call == 1 {
			hj := w.(http.Hijacker)
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_, _ = fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n: ping\n\n")
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fallback\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{
			{ID: "upstream", Name: "Upstream", BaseURL: srv.URL, APIKey: "k", MaxRetries: 1, RetryDelayMS: 1},
			{ID: "meta-model", Name: "Meta Models", Type: typeMetaModel},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy", Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "upstream", Priority: 1},
				{ID: "m2", Provider: "upstream", Priority: 2},
			},
		}},
	}
	p := New(cfg)
	resp := postChat(t, p, "heavy", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if strings.Contains(s, "stream_interrupted") || strings.Contains(s, ": ping") || !strings.Contains(s, "fallback") {
		t.Fatalf("client should see only fallback stream, got %q", s)
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if len(gotModels) != 2 || gotModels[0] != "m1" || gotModels[1] != "m2" {
		t.Fatalf("upstream models = %v, want [m1 m2]", gotModels)
	}
	ss := p.getStrategy("heavy")
	metrics := ss.ModelMetrics["m1"]
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if metrics.ErrorCount != 1 || metrics.ConsecutiveFailures != 1 {
		t.Fatalf("m1 metrics = %+v, want one pre-content failure", metrics)
	}
}

// TestChatStreamingCompletesErrorEvent verifies that an upstream structured
// error without a [DONE] sentinel is properly terminated by the proxy.
func TestChatStreamingCompletesErrorEvent(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"backend failed\"}}\n\n")
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", true)
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if !strings.Contains(s, "backend failed") || !strings.Contains(s, "data: [DONE]") {
		t.Fatalf("structured error stream must end with [DONE], got %q", s)
	}
}

// TestChatStreamingRetriesEarlyResourceExhausted simulates a NIM worker that
// is saturated: the first streaming attempt returns a 200 with a streamed
// "ResourceExhausted" error event before any content. The proxy must absorb
// it (retry internally) so the client only ever sees the successful stream —
// a saturation error must never reach the client.
func TestChatStreamingRetriesEarlyResourceExhausted(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"ResourceExhausted: Worker local total request limit reached\"}}\n\n")
			f.Flush()
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		f.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	})
	p, _ := testProxy(t, upstream)
	resp := postChatAuth(t, p, "m1", true, ShipKey("Phoenix"))
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if strings.Contains(s, "ResourceExhausted") {
		t.Fatalf("client saw the saturation error, proxy must absorb it: %q", s)
	}
	if !strings.Contains(s, `"hi"`) || !strings.Contains(s, "data: [DONE]") {
		t.Fatalf("client stream wrong, want the successful retry content: %q", s)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
	ships := getShips(t, p)
	if len(ships) != 1 || ships[0].Failures != 0 || ships[0].Retries != 1 || ships[0].Successes != 1 {
		t.Fatalf("tracker = %+v, want success after 1 retry", ships)
	}
}

// TestChatStreamingResourceExhaustedExhausted verifies that when the upstream
// stays saturated across the whole retry budget, the final streamed error IS
// relayed to the client (structured error event + [DONE]) so it doesn't hang
// on a silent stream, and the attempt counts as a failure.
func TestChatStreamingResourceExhaustedExhausted(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		calls.Add(1)
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"ResourceExhausted: Worker local total request limit reached\"}}\n\n")
		f.Flush()
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", true)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 (headers committed on first attempt)", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if !strings.Contains(s, "ResourceExhausted") {
		t.Fatalf("retry budget exhausted — error must be relayed, got: %q", s)
	}
	if calls.Load() != 3 { // MaxRetries=2 → 3 attempts
		t.Fatalf("upstream calls = %d, want 3", calls.Load())
	}
	ships := getShips(t, p)
	if len(ships) != 1 || ships[0].Retries != 2 {
		t.Fatalf("tracker = %+v, want 2 retries (relayed upstream error counts as completed request)", ships)
	}
}

// TestChatRetriesResourceExhaustedBody verifies that a non-streaming upstream
// error is retried when the body describes a saturation condition even if the
// HTTP status alone wouldn't be classified as transient (here: 400).
func TestChatRetriesResourceExhaustedBody(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"ResourceExhausted: Worker local total request limit reached"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ok"})
	})
	p, _ := testProxy(t, upstream)
	resp := postChat(t, p, "m1", false)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after retry (calls=%d)", resp.StatusCode, calls.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestHealth(t *testing.T) {
	p, _ := testProxy(t, modelsHandler())
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

func TestShipKeyFormat(t *testing.T) {
	k := ShipKey("Phoenix")
	if !strings.HasPrefix(k, "mp-Phoenix-") || len(k) <= len("mp-Phoenix-") {
		t.Fatalf("ShipKey = %q, want mp-Phoenix-<token>", k)
	}
	if k == ShipKey("Phoenix") {
		t.Fatalf("ShipKey must be unique per call")
	}
}

func TestShipFromRequest(t *testing.T) {
	cases := []struct {
		auth string
		want string
	}{
		{"Bearer mp-Phoenix-aabbcc", "Phoenix"},
		{"mp-Phoenix-aabbcc", "Phoenix"},
		{"Bearer starfleet-model-proxy", "unknown"},
		{"", "unknown"},
		{"Bearer mp-", "unknown"},
	}
	for _, c := range cases {
		if got := shipFromRequest(c.auth); got != c.want {
			t.Errorf("shipFromRequest(%q) = %q, want %q", c.auth, got, c.want)
		}
	}
}

// TestShipsTracking verifies that chat requests carrying a per-ship apiKey are
// attributed to that ship in /v1/ships, including token usage from the
// response.
func TestShipsTracking(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "resp",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "hi"}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
		})
	})
	p, _ := testProxy(t, upstream)

	resp := postChatAuth(t, p, "m1", false, ShipKey("Phoenix"))
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	ships := getShips(t, p)
	if len(ships) != 1 {
		t.Fatalf("ships = %d, want 1: %+v", len(ships), ships)
	}
	s := ships[0]
	if s.ShipID != "Phoenix" {
		t.Fatalf("ship = %q, want Phoenix", s.ShipID)
	}
	if s.TotalRequests != 1 || s.Successes != 1 || s.Failures != 0 {
		t.Fatalf("counters = %+v", s)
	}
	if s.PromptTokens != 10 || s.CompletionTokens != 5 {
		t.Fatalf("tokens = %d/%d, want 10/5", s.PromptTokens, s.CompletionTokens)
	}
	if s.ByProvider["test"] != 1 || s.ByModel["m1"] != 1 {
		t.Fatalf("by provider/model = %+v / %+v", s.ByProvider, s.ByModel)
	}
}

// TestShipsTrackingStreaming verifies usage is picked up from the trailing
// usage chunk of a streaming response.
func TestShipsTrackingStreaming(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		f.Flush()
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
		f.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		f.Flush()
	})
	p, _ := testProxy(t, upstream)

	resp := postChatAuth(t, p, "m1", true, ShipKey("Voyager"))
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	ships := getShips(t, p)
	if len(ships) != 1 {
		t.Fatalf("ships = %d, want 1", len(ships))
	}
	s := ships[0]
	if s.ShipID != "Voyager" {
		t.Fatalf("ship = %q, want Voyager", s.ShipID)
	}
	if s.PromptTokens != 3 || s.CompletionTokens != 2 {
		t.Fatalf("tokens = %d/%d, want 3/2", s.PromptTokens, s.CompletionTokens)
	}
	if s.Failures != 0 || s.Successes != 1 {
		t.Fatalf("counters = %+v", s)
	}
}

// TestShipsTrackingFailure verifies failed requests increment the failure
// counter (and no token usage is recorded).
func TestShipsTrackingFailure(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}}})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"down"}}`)
	})
	p, _ := testProxy(t, upstream)

	resp := postChatAuth(t, p, "m1", false, ShipKey("Reliant"))
	// After exhausting retries (test provider MaxRetries=2 → 3 attempts),
	// the proxy answers 503.
	if resp.StatusCode != 503 {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	ships := getShips(t, p)
	if len(ships) != 1 {
		t.Fatalf("ships = %d, want 1", len(ships))
	}
	s := ships[0]
	if s.Failures != 1 || s.Successes != 0 {
		t.Fatalf("counters = %+v, want failures=1", s)
	}
	if s.Retries != 2 {
		t.Fatalf("retries = %d, want 2", s.Retries)
	}
}

var _ = bufio.NewReader // keep import if refactored

// testProxyWithStrategies builds a Proxy with a real upstream provider plus a
// virtual meta-model provider and a fallback strategy (m1 primary, m2
// secondary). The upstream handler records which model ids it is asked to
// serve and echoes a synthetic chat response.
func testProxyWithStrategies(t *testing.T) (*Proxy, *httptest.Server, *[]string) {
	t.Helper()
	var gotModels []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}, {"id": "m2"}}})
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModels = append(gotModels, body.Model)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "resp", "choices": []any{}})
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{
			{
				ID:           "upstream",
				Name:         "Upstream",
				BaseURL:      srv.URL,
				APIKey:       "k",
				MaxRetries:   2,
				RetryDelayMS: 1,
			},
			{
				ID:   "meta-model",
				Name: "Meta Models",
				Type: typeMetaModel,
			},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID:             "heavy",
			Description:    "Heavy duty",
			EffectiveLimit: 64000,
			Strategy:       "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "upstream", Priority: 1},
				{ID: "m2", Provider: "upstream", Priority: 2},
			},
		}},
	}
	return New(cfg), srv, &gotModels
}

// TestMetaModelVirtualEndpoint verifies the core architecture: a strategy is
// addressed by its own ID as a virtual model endpoint on the meta-model
// provider (optionally "<meta-model>/<strategy-id>"), and the strategy routes
// to the primary real model. Direct access to a real model that sits inside a
// strategy (m2) must NOT be hijacked into the strategy — it goes straight to
// the upstream as m2, not to how the strategy would pick (m1).
func TestMetaModelVirtualEndpoint(t *testing.T) {
	p, _, got := testProxyWithStrategies(t)

	// 1. Virtual model listing under the meta-model provider.
	req := httptest.NewRequest(http.MethodGet, "/v1/models?provider=meta-model", nil)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	var out struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode meta-model listing: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ID != "heavy" || out.Data[0].OwnedBy != "meta-model" {
		t.Fatalf("meta-model listing = %+v, want single strategy 'heavy' owned by meta-model", out.Data)
	}

	// 2. Bare strategy ID routes through the strategy to the primary model.
	resp := postChat(t, p, "heavy", false)
	if resp.StatusCode != 200 {
		t.Fatalf("strategy-id status = %d, want 200", resp.StatusCode)
	}
	// 3. Prefixed form "<meta-model>/<strategy-id>" too.
	resp = postChat(t, p, "meta-model/heavy", false)
	if resp.StatusCode != 200 {
		t.Fatalf("prefixed status = %d, want 200", resp.StatusCode)
	}
	// 4. Direct real-model access (inside the strategy) is NOT hijacked.
	resp = postChat(t, p, "m2", false)
	if resp.StatusCode != 200 {
		t.Fatalf("direct status = %d, want 200", resp.StatusCode)
	}

	// got collects upstream model ids in order. Strategy requests resolve to
	// the primary real model (m1); the direct m2 request must stay m2 (NOT be
	// routed through the strategy, which would pick m1).
	if len(*got) != 3 {
		t.Fatalf("upstream model requests = %v, want 3 entries", *got)
	}
	if (*got)[0] != "m1" || (*got)[1] != "m1" || (*got)[2] != "m2" {
		t.Fatalf("upstream model requests = %v, want [m1 m1 m2]", *got)
	}
}

// TestChatStrategyFailoverResetsProviderRetryBudget verifies the unary
// strategy ordering: try the alternate model before retrying the original
// provider, then reset the retry budget for the new target. If no further
// strategy model is available, the new target still gets its remaining retry.
func TestChatStrategyFailoverResetsProviderRetryBudget(t *testing.T) {
	var mu sync.Mutex
	var gotTargets []string
	attemptsByTarget := make(map[string]int)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "m1"}, {"id": "m2"}}})
			return
		}
		var provider string
		switch r.Header.Get("Authorization") {
		case "Bearer first-key":
			provider = "first"
		case "Bearer second-key":
			provider = "second"
		default:
			t.Errorf("unexpected provider Authorization header %q", r.Header.Get("Authorization"))
		}
		var request struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode chat request: %v", err)
			return
		}
		target := provider + "/" + request.Model
		mu.Lock()
		attemptsByTarget[target]++
		gotTargets = append(gotTargets, target)
		mu.Unlock()

		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"upstream unavailable","type":"server_error"}}`)
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := &Config{
		ListenAddr: "127.0.0.1:1",
		Providers: []Provider{
			{ID: "first", Name: "First", BaseURL: srv.URL, APIKey: "first-key", MaxRetries: 2, RetryDelayMS: 0},
			{ID: "second", Name: "Second", BaseURL: srv.URL, APIKey: "second-key", MaxRetries: 1, RetryDelayMS: 0},
			{ID: "meta-model", Name: "Meta Models", Type: typeMetaModel},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy", Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "first", Priority: 1},
				{ID: "m2", Provider: "second", Priority: 2},
			},
		}},
	}
	p := New(cfg)
	resp := postChat(t, p, "heavy", false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 503 after the replacement provider exhausts its own retry budget: %s", resp.StatusCode, body)
	}

	mu.Lock()
	got := append([]string(nil), gotTargets...)
	mu.Unlock()
	want := []string{"first/m1", "second/m2", "second/m2"}
	if len(got) != len(want) {
		t.Fatalf("upstream targets = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("upstream targets = %v, want %v", got, want)
		}
	}
	if attemptsByTarget["first/m1"] != 1 || attemptsByTarget["second/m2"] != 2 {
		t.Fatalf("attempts by target = %+v, want first/m1=1 and second/m2=2", attemptsByTarget)
	}
	stats := p.tracker.snapshot()
	if len(stats) != 1 || stats[0].Retries != 1 || stats[0].Successes != 0 || stats[0].Failures != 1 {
		t.Fatalf("tracker stats = %+v, want one failed replacement attempt after one retry", stats)
	}
}
