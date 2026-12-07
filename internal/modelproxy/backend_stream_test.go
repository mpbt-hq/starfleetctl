// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/metux/starfleetctl/internal/config"
)

type scriptedStreamBackend struct {
	streams      [][]StreamEvent
	streamErrors []error
	calls        int
}

func (b *scriptedStreamBackend) Models(context.Context) (ModelCatalog, error) {
	return ModelCatalog{}, nil
}

func (b *scriptedStreamBackend) Invoke(context.Context, Invocation) (BackendResponse, error) {
	return BackendResponse{}, errors.New("unexpected Invoke")
}

func (b *scriptedStreamBackend) Stream(context.Context, Invocation) (EventStream, error) {
	b.calls++
	if index := b.calls - 1; index < len(b.streamErrors) && b.streamErrors[index] != nil {
		return nil, b.streamErrors[index]
	}
	index := b.calls - 1
	if index >= len(b.streams) {
		return nil, errors.New("unexpected stream attempt")
	}
	return &scriptedEventStream{events: b.streams[index]}, nil
}

type scriptedEventStream struct {
	events []StreamEvent
	index  int
	closed bool
}

func (s *scriptedEventStream) Recv() (StreamEvent, error) {
	if s.closed || s.index >= len(s.events) {
		return nil, io.EOF
	}
	event := s.events[s.index]
	s.index++
	return event, nil
}

func (s *scriptedEventStream) Close() error {
	s.closed = true
	return nil
}

func newStreamTestProxy(backend Backend, provider *Provider) *Proxy {
	return &Proxy{
		cfg:      &Config{Providers: []Provider{*provider}},
		logger:   log.New(io.Discard, "", 0),
		tracker:  newShipTracker(),
		sat:      make(map[string]*saturationState),
		backends: testBackendRegistry(map[string]Backend{provider.ID: backend}),
	}
}

func runStreamTestRequest(p *Proxy, provider *Provider, body string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	p.forwardChatStreamBackend(recorder, request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")
	return recorder
}

func TestForwardChatStreamBackendRetriesBeforeFirstContent(t *testing.T) {
	backend := &scriptedStreamBackend{
		streams: [][]StreamEvent{
			{
				StreamStarted{ID: "discarded", Model: "upstream-model"},
				StreamFailed{Error: ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limit", Retryable: true}},
			},
			{
				StreamStarted{ID: "response-2", Model: "upstream-model"},
				StreamContentDelta{
					Index: 0, Part: ResponsePart{Kind: PartText, Text: "hello"},
					Frame: StreamFrameMetadata{Event: "message", ID: "frame-2", Retry: "1000"},
				},
				StreamCompleted{
					FinishReason: "stop",
					Usage: TokenUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5},
					Choices: []StreamChoiceCompletion{{Index: 0, FinishReason: "stop"}},
				},
			},
		},
	}
	provider := &Provider{ID: "test", MaxRetries: 1}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)

	if backend.calls != 2 {
		t.Fatalf("stream attempts = %d, want 2", backend.calls)
	}
	response := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(response, "\"id\":\"response-2\"") ||
		strings.Contains(response, "discarded") || !strings.Contains(response, "\"content\":\"hello\"") ||
		!strings.Contains(response, "event: message\nid: frame-2\nretry: 1000\n") ||
		!strings.Contains(response, "data: [DONE]") {
		t.Fatalf("unexpected stream response (status %d): %s", recorder.Code, response)
	}
	stats := proxy.tracker.snapshot()
	if len(stats) != 1 || stats[0].Retries != 1 || stats[0].Successes != 1 ||
		stats[0].PromptTokens != 3 || stats[0].CompletionTokens != 2 {
		t.Fatalf("tracker stats = %+v", stats)
	}
}

func TestForwardChatStreamBackendDoesNotRetryAfterContent(t *testing.T) {
	backend := &scriptedStreamBackend{
		streams: [][]StreamEvent{{
			StreamStarted{ID: "response-1", Model: "upstream-model"},
			StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "partial"}},
			StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "connection lost", Retryable: true}},
		}},
	}
	provider := &Provider{ID: "test", MaxRetries: 2}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)

	response := recorder.Body.String()
	if backend.calls != 1 {
		t.Fatalf("stream attempts = %d, want 1", backend.calls)
	}
	if recorder.Code != http.StatusOK || !strings.Contains(response, "\"content\":\"partial\"") ||
		!strings.Contains(response, "\"error\"") || !strings.Contains(response, "data: [DONE]") {
		t.Fatalf("unexpected terminal stream response (status %d): %s", recorder.Code, response)
	}
}

func TestForwardChatStreamBackendRetriesRetryableHTTPNotFound(t *testing.T) {
	backend := &scriptedStreamBackend{
		streamErrors: []error{
			ProviderError{
				Kind: ProviderErrorNotFound, Message: "model not found",
			},
		},
		streams: [][]StreamEvent{
			nil,
			{StreamCompleted{FinishReason: "stop"}},
		},
	}
	provider := &Provider{ID: "test", MaxRetries: 1}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)

	if backend.calls != 2 || recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "data: [DONE]") {
		t.Fatalf("calls=%d status=%d body=%s", backend.calls, recorder.Code, recorder.Body.String())
	}
}

func TestForwardChatStreamBackendRespectsZeroRetryBudgetAndRecordsSetupSaturation(t *testing.T) {
	backend := &scriptedStreamBackend{
		streamErrors: []error{ProviderError{
			Kind: ProviderErrorRateLimited, Message: "rate limit", Retryable: true,
			RetryAfter: 2 * time.Second,
		}},
	}
	provider := &Provider{ID: "test", MaxRetries: 0}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)
	if backend.calls != 1 {
		t.Fatalf("stream attempts = %d, want one when MaxRetries is zero", backend.calls)
	}
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429: %s", recorder.Code, recorder.Body.String())
	}
	proxy.satMu.Lock()
	state := proxy.sat[provider.ID]
	proxy.satMu.Unlock()
	if state == nil || state.retryAfter != 2*time.Second {
		t.Fatalf("saturation state = %+v, want 2s cooldown", state)
	}
}

func TestWriteBackendStreamToolCallPreservesExtensionsAndFrame(t *testing.T) {
	recorder := httptest.NewRecorder()
	headersWritten := false
	writeJSON := func(frame StreamFrameMetadata, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return writeBackendSSEFrame(recorder, nil, &headersWritten, frame, payload)
	}
	err := writeBackendStreamToolCall(writeJSON, StreamStarted{ID: "response-1", Model: "model-a"}, "model-a", StreamToolCallDelta{
		Index: 1, ChoiceIndex: 0, ID: "call-1", Name: "lookup", ArgumentsDelta: "{\"q\":",
		FunctionExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: map[string]any{"vendor_function": "keep"}},
		ToolCallExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: map[string]any{"vendor_tool": true}},
		DeltaExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: map[string]any{"vendor_delta": true}},
		Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: map[string]any{"vendor_choice": true}},
		Frame: StreamFrameMetadata{Event: "tool-delta", ID: "frame-9", Retry: "250"},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	body := recorder.Body.String()
	for _, expected := range []string{
		"event: tool-delta\nid: frame-9\nretry: 250\n",
		"\"vendor_function\":\"keep\"",
		"\"vendor_choice\":true",
		"\"vendor_delta\":true",
		"\"vendor_tool\":true",
		"\"arguments\":\"{\\\"q\\\":\"",
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("stream frame missing %q: %s", expected, body)
		}
	}
}

func TestProviderSaturationClassification(t *testing.T) {
	cases := []struct {
		name string
		err  ProviderError
		want bool
	}{
		{name: "rate limited kind", err: ProviderError{Kind: ProviderErrorRateLimited}, want: true},
		{name: "not found", err: ProviderError{Kind: ProviderErrorNotFound}, want: false},
		{name: "resource exhausted", err: ProviderError{Message: "ResourceExhausted: Worker local total request limit reached"}, want: true},
		{name: "transport reset", err: ProviderError{Kind: ProviderErrorUnavailable, Message: "connection reset by peer", Retryable: true}, want: false},
		{name: "generic timeout", err: ProviderError{Kind: ProviderErrorTimeout, Message: "request timed out", Retryable: true}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isProviderSaturationError(tc.err); got != tc.want {
				t.Fatalf("isProviderSaturationError(%+v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestHoldBackendSaturationHonorsDisabledTimeout(t *testing.T) {
	provider := &Provider{ID: "test", HoldTimeoutMS: 0}
	stream := &scriptedEventStream{}
	recorder := httptest.NewRecorder()
	headersWritten := false
	start := time.Now()
	if err := holdBackendSaturation(recorder, httptest.NewRequest(http.MethodPost, "/", nil), stream, provider, &headersWritten, nil,
		ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limit"}); err != nil {
		t.Fatalf("disabled saturation hold returned error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("disabled saturation hold waited %s", elapsed)
	}
	if headersWritten || recorder.Body.Len() != 0 {
		t.Fatalf("disabled hold wrote downstream data: headers=%v body=%q", headersWritten, recorder.Body.String())
	}
	provider.HoldTimeoutMS = 15000
	start = time.Now()
	if err := holdBackendSaturation(recorder, httptest.NewRequest(http.MethodPost, "/", nil), stream, provider, &headersWritten, nil,
		ProviderError{Kind: ProviderErrorUnavailable, Message: "connection reset by peer", Retryable: true}); err != nil {
		t.Fatalf("non-saturation transport failure returned error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("non-saturation error entered saturation hold for %s", elapsed)
	}
}

func TestForwardChatStreamBackendFailsOverBeforeContent(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		mu.Lock()
		calls[request.Model]++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if request.Model == "m1" {
			_, _ = fmt.Fprint(w, "data: {\"error\":{\"message\":\"upstream unavailable\",\"type\":\"server_error\"}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"fallback\",\"model\":\"m2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fallback content\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	cfg := &Config{
		Providers: []Provider{{ID: "upstream", Name: "Upstream", BaseURL: server.URL, MaxRetries: 1, RetryDelayMS: 1}},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy", Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "upstream", Priority: 1},
				{ID: "m2", Provider: "upstream", Priority: 2},
			},
		}},
	}
	proxy := New(cfg)
	provider := &proxy.cfg.Providers[0]
	body := "{\"model\":\"heavy\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	proxy.forwardChatStreamBackend(recorder, request, provider, "m1", []byte(body), "Enterprise", "heavy", 0, "session-1")

	mu.Lock()
	firstCalls, fallbackCalls := calls["m1"], calls["m2"]
	mu.Unlock()
	response := recorder.Body.String()
	if recorder.Code != http.StatusOK || firstCalls != 2 || fallbackCalls != 1 ||
		strings.Contains(response, "upstream unavailable") ||
		!strings.Contains(response, "fallback content") || !strings.Contains(response, "data: [DONE]") {
		t.Fatalf("calls m1=%d m2=%d status=%d body=%s", firstCalls, fallbackCalls, recorder.Code, response)
	}
	strategy := proxy.getStrategy("heavy")
	metrics := strategy.ModelMetrics["m1"]
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	if metrics.ErrorCount != 1 || metrics.ConsecutiveFailures != 1 {
		t.Fatalf("m1 metrics = %+v, want one pre-content failure", metrics)
	}
}

func TestForwardChatStreamBackendHandlesFailedStrategyStreamOpen(t *testing.T) {
	var firstCalls, fallbackCalls atomic.Int32
	firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"error\":{\"message\":\"upstream unavailable\",\"type\":\"server_error\"}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer firstServer.Close()
	fallbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprint(w, "{\"error\":{\"message\":\"fallback unavailable\",\"type\":\"server_error\"}}")
	}))
	defer fallbackServer.Close()

	cfg := &Config{
		Providers: []Provider{
			{ID: "first", Name: "First", BaseURL: firstServer.URL, MaxRetries: 1, RetryDelayMS: 1},
			{ID: "fallback", Name: "Fallback", BaseURL: fallbackServer.URL, MaxRetries: 1, RetryDelayMS: 1},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy", Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "m1", Provider: "first", Priority: 1},
				{ID: "m2", Provider: "fallback", Priority: 2},
			},
		}},
	}
	proxy := New(cfg)
	provider := &proxy.cfg.Providers[0]
	body := "{\"model\":\"heavy\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	proxy.forwardChatStreamBackend(recorder, request, provider, "m1", []byte(body), "Enterprise", "heavy", 0, "session-1")

	response := recorder.Body.String()
	if firstCalls.Load() != 2 || fallbackCalls.Load() != 2 || recorder.Code != http.StatusOK ||
		!strings.Contains(response, "fallback unavailable") || !strings.Contains(response, "data: [DONE]") {
		t.Fatalf("first calls=%d fallback calls=%d status=%d body=%s", firstCalls.Load(), fallbackCalls.Load(), recorder.Code, response)
	}
}

func TestStreamProviderErrorTreatsPrematureEOFAsRetryable(t *testing.T) {
	providerErr := streamProviderError(io.EOF)
	if providerErr.Kind != ProviderErrorUnavailable || !providerErr.Retryable {
		t.Fatalf("streamProviderError(io.EOF) = %+v, want retryable unavailable error", providerErr)
	}
	if !isBackendStreamInterruption(providerErr) {
		t.Fatal("plain EOF should be classified as a pre-content stream interruption")
	}
}

func TestForwardChatStreamBackendEmitsUsageOnlyOnce(t *testing.T) {
	usage := TokenUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5}
	backend := &scriptedStreamBackend{streams: [][]StreamEvent{{
		StreamStarted{ID: "response", Model: "upstream-model"},
		StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "hello"}},
		StreamUsageUpdate{Usage: usage},
		StreamCompleted{FinishReason: "stop", Usage: usage, Frame: StreamFrameMetadata{Event: "done", ID: "done-id", Retry: "1000"}, Choices: []StreamChoiceCompletion{{Index: 0, FinishReason: "stop"}}},
	}}}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)
	response := recorder.Body.String()
	if count := strings.Count(response, "\"usage\""); count != 1 {
		t.Fatalf("stream emitted %d usage chunks, want one: %s", count, response)
	}
	if !strings.Contains(response, "event: done\nid: done-id\nretry: 1000\ndata: [DONE]") {
		t.Fatalf("DONE frame metadata was not preserved: %s", response)
	}
}

func TestWriteBackendStreamContentPreservesChoiceAndDeltaExtensionsAndRole(t *testing.T) {
	recorder := httptest.NewRecorder()
	headersWritten := false
	writeJSON := func(frame StreamFrameMetadata, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return writeBackendSSEFrame(recorder, nil, &headersWritten, frame, payload)
	}
	err := writeBackendStreamContent(writeJSON, StreamStarted{Model: "model-a"}, "model-a", StreamContentDelta{
		Index: 2, Part: ResponsePart{Kind: PartText, Text: "hello"},
		Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: map[string]any{"vendor_choice": true}},
		DeltaExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: map[string]any{"vendor_delta": true}},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	body := recorder.Body.String()
	for _, expected := range []string{
		"\"index\":2",
		"\"role\":\"assistant\"",
		"\"vendor_choice\":true",
		"\"vendor_delta\":true",
		"\"content\":\"hello\"",
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("stream frame missing %q: %s", expected, body)
		}
	}
}

func TestWriteBackendStreamCompletedStartsUnstartedChoices(t *testing.T) {
	recorder := httptest.NewRecorder()
	headersWritten := false
	writeJSON := func(frame StreamFrameMetadata, value any) error {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return writeBackendSSEFrame(recorder, nil, &headersWritten, frame, payload)
	}
	started := map[int]bool{0: true}
	err := writeBackendStreamCompleted(writeJSON, StreamStarted{Model: "model-a"}, "model-a", StreamCompleted{
		Choices: []StreamChoiceCompletion{
			{Index: 0, FinishReason: "stop"},
			{Index: 2, FinishReason: "stop"},
		},
	}, started)
	if err != nil {
		t.Fatal(err)
	}
	body := recorder.Body.String()
	payload := strings.TrimSuffix(strings.TrimPrefix(body, "data: "), "\n\n")
	var decoded struct {
		Choices []struct {
			Index int            `json:"index"`
			Delta map[string]any `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode completion frame: %v; body=%s", err, body)
	}
	for _, choice := range decoded.Choices {
		if choice.Index == 2 && choice.Delta["role"] == "assistant" {
			return
		}
	}
	t.Fatalf("unstarted choice missing assistant role: %s", body)
}

func TestForwardChatStreamBackendDoesNotRetrySaturationWhenRetriesDisabled(t *testing.T) {
	backend := &scriptedStreamBackend{
		streams: [][]StreamEvent{{
			StreamStarted{ID: "response-1", Model: "upstream-model"},
			StreamFailed{Error: ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limit", Retryable: true}},
		}},
	}
	provider := &Provider{ID: "test", MaxRetries: 0, RetryDelayMS: 1000}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)
	if backend.calls != 1 {
		t.Fatalf("stream attempts = %d, want 1 when retries are disabled", backend.calls)
	}
	proxy.satMu.Lock()
	cooldown := proxy.sat["test"]
	proxy.satMu.Unlock()
	if cooldown == nil {
		t.Fatal("terminal saturation failure did not establish provider cooldown")
	}
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "\"error\"") {
		t.Fatalf("unexpected stream error response (status %d): %s", recorder.Code, recorder.Body.String())
	}
}

func TestForwardChatStreamBackendAllowsOnePreContentInterruptionRetryWithZeroBudget(t *testing.T) {
	backend := &scriptedStreamBackend{
		streams: [][]StreamEvent{
			{
				StreamStarted{ID: "interrupted", Model: "upstream-model"},
				StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "stream ended before [DONE]", Retryable: true}},
			},
			{StreamCompleted{FinishReason: "stop"}},
		},
	}
	provider := &Provider{ID: "test", MaxRetries: 0}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)
	if backend.calls != 2 || recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "data: [DONE]") ||
		strings.Contains(recorder.Body.String(), "interrupted") {
		t.Fatalf("calls=%d status=%d body=%s", backend.calls, recorder.Code, recorder.Body.String())
	}
}

func TestFinishBackendStreamFailurePreservesSaturationFlushError(t *testing.T) {
	flushErr := errors.New("saturation keepalive flush failed")
	writer := &failingFlushStreamResponseWriter{header: make(http.Header), err: flushErr}
	provider := &Provider{ID: "test", HoldTimeoutMS: 30000}
	var stream EventStream = &scriptedEventStream{}
	response := newBackendStreamResponse(writer, &stream)
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	var finished bool
	var finishErr error

	finishBackendStreamFailure(writer, request, stream, provider, "model", response,
		ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limited"},
		StreamFrameMetadata{}, errors.New("upstream stream failure"),
		func(failed bool, err error) {
			finished = failed
			finishErr = err
		})

	if !finished || !errors.Is(finishErr, flushErr) {
		t.Fatalf("finish(failed=%v, err=%v), want downstream flush error %v", finished, finishErr, flushErr)
	}
	if !response.headersWritten || writer.status != http.StatusOK || writer.writes != 1 ||
		writer.flushes != 1 || writer.legacyFlushes != 0 {
		t.Fatalf("headers=%v status=%d writes=%d flushes=%d legacy_flushes=%d",
			response.headersWritten, writer.status, writer.writes, writer.flushes, writer.legacyFlushes)
	}
	if !stream.(*scriptedEventStream).closed {
		t.Fatal("backend event stream was not closed after downstream flush failure")
	}
}

func TestFinishBackendStreamFailurePreservesSaturationWriteError(t *testing.T) {
	writeErr := errors.New("saturation keepalive write failed")
	writer := &failingStreamResponseWriter{header: make(http.Header), err: writeErr, failAt: 1}
	provider := &Provider{ID: "test", HoldTimeoutMS: 30000}
	var stream EventStream = &scriptedEventStream{}
	response := newBackendStreamResponse(writer, &stream)
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	var finished bool
	var finishErr error

	finishBackendStreamFailure(writer, request, stream, provider, "model", response,
		ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limited"},
		StreamFrameMetadata{}, errors.New("upstream stream failure"),
		func(failed bool, err error) {
			finished = failed
			finishErr = err
		})

	if !finished || !errors.Is(finishErr, writeErr) {
		t.Fatalf("finish(failed=%v, err=%v), want downstream write error %v", finished, finishErr, writeErr)
	}
	if !response.headersWritten || writer.status != http.StatusOK || writer.writes != 1 {
		t.Fatalf("headers=%v status=%d writes=%d", response.headersWritten, writer.status, writer.writes)
	}
	if !stream.(*scriptedEventStream).closed {
		t.Fatal("backend event stream was not closed after downstream write failure")
	}
}

func TestFinishBackendStreamFailurePreservesSaturationCancellation(t *testing.T) {
	provider := &Provider{ID: "test", HoldTimeoutMS: 30000}
	var stream EventStream = &scriptedEventStream{}
	writer := httptest.NewRecorder()
	response := newBackendStreamResponse(writer, &stream)
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	ctx, cancel := context.WithCancel(request.Context())
	cancel()
	request = request.WithContext(ctx)
	var finished bool
	var finishErr error

	finishBackendStreamFailure(writer, request, stream, provider, "model", response,
		ProviderError{Kind: ProviderErrorRateLimited, Message: "rate limited"},
		StreamFrameMetadata{}, errors.New("upstream stream failure"),
		func(failed bool, err error) {
			finished = failed
			finishErr = err
		})

	if !finished || !errors.Is(finishErr, context.Canceled) {
		t.Fatalf("finish(failed=%v, err=%v), want context cancellation", finished, finishErr)
	}
	if response.headersWritten || writer.Body.Len() != 0 {
		t.Fatalf("response committed=%v body=%q, want no downstream response after cancellation", response.headersWritten, writer.Body.String())
	}
	if !stream.(*scriptedEventStream).closed {
		t.Fatal("backend event stream was not closed after request cancellation")
	}
}
