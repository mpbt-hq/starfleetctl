// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/metux/starfleetctl/internal/config"
)

type failingRecvEventStream struct {
	events []StreamEvent
	err    error
	closed bool
	index  int
}

func (s *failingRecvEventStream) Recv() (StreamEvent, error) {
	if s.index < len(s.events) {
		event := s.events[s.index]
		s.index++
		return event, nil
	}
	return nil, s.err
}

func (s *failingRecvEventStream) Close() error {
	s.closed = true
	return nil
}

type blockingRecvEventStream struct {
	started   chan struct{}
	closed    chan struct{}
	recvDone  chan struct{}
	closeOnce sync.Once
}

func (s *blockingRecvEventStream) Recv() (StreamEvent, error) {
	close(s.started)
	<-s.closed
	close(s.recvDone)
	return nil, io.EOF
}

func (s *blockingRecvEventStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
	})
	return nil
}

type failingRecvStreamBackend struct {
	stream EventStream
	calls  int
}

func (b *failingRecvStreamBackend) Models(context.Context) (ModelCatalog, error) {
	return ModelCatalog{}, nil
}

func (b *failingRecvStreamBackend) Invoke(context.Context, Invocation) (BackendResponse, error) {
	return BackendResponse{}, errors.New("unexpected Invoke")
}

func (b *failingRecvStreamBackend) Stream(context.Context, Invocation) (EventStream, error) {
	b.calls++
	return b.stream, nil
}

func TestForwardChatStreamBackendHandlesRecvFailure(t *testing.T) {
	stream := &failingRecvEventStream{
		events: []StreamEvent{StreamStarted{ID: "response-1", Model: "upstream-model"}},
		err:    errors.New("receive failed"),
	}
	backend := &failingRecvStreamBackend{stream: stream}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := runStreamTestRequest(proxy, provider, body)

	response := recorder.Body.String()
	if recorder.Code != 200 || !strings.Contains(response, "\"id\":\"response-1\"") ||
		!strings.Contains(response, "\"error\"") || !strings.Contains(response, "data: [DONE]") {
		t.Fatalf("unexpected terminal response (status %d): %s", recorder.Code, response)
	}
	if !stream.closed {
		t.Fatal("event stream was not closed after Recv failure")
	}
	stats := proxy.tracker.snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
		t.Fatalf("tracker stats = %+v, want one failed request", stats)
	}
}

func TestForwardChatStreamBackendDoesNotFailOverAfterRecvFailureFollowingContent(t *testing.T) {
	stream := &failingRecvEventStream{
		events: []StreamEvent{
			StreamStarted{ID: "response-1", Model: "upstream-model"},
			StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "partial"}},
		},
		err: errors.New("receive failed"),
	}
	backend := &failingRecvStreamBackend{stream: stream}
	fallbackBackend := &failingRecvStreamBackend{}
	cfg := &Config{
		Providers: []Provider{
			{ID: "test"},
			{ID: "fallback"},
		},
		Strategies: []config.ModelProxyStrategy{{
			ID: "heavy",
			Strategy: "fallback",
			Models: []config.ModelProxyStrategyModel{
				{ID: "upstream-model", Provider: "test", Priority: 1},
				{ID: "fallback-model", Provider: "fallback", Priority: 2},
			},
		}},
	}
	proxy := New(cfg)
	proxy.backends = testBackendRegistry(map[string]Backend{
		"test": backend, "fallback": fallbackBackend,
	})
	provider := &proxy.cfg.Providers[0]
	body := "{\"model\":\"heavy\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	proxy.forwardChatStreamBackend(recorder, request, provider, "upstream-model", []byte(body), "Enterprise", "heavy", 0, "session-1")

	response := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(response, "\"content\":\"partial\"") ||
		!strings.Contains(response, "\"error\"") || !strings.Contains(response, "data: [DONE]") {
		t.Fatalf("unexpected terminal response (status %d): %s", recorder.Code, response)
	}
	if backend.calls != 1 || fallbackBackend.calls != 0 {
		t.Fatalf("stream calls = upstream:%d fallback:%d, want upstream:1 fallback:0", backend.calls, fallbackBackend.calls)
	}
	if !stream.closed {
		t.Fatal("event stream was not closed after Recv failure")
	}
}

type failingStreamResponseWriter struct {
	header http.Header
	status int
	writes int
	err    error
	failAt int
}

func (w *failingStreamResponseWriter) Header() http.Header {
	return w.header
}

func (w *failingStreamResponseWriter) WriteHeader(status int) {
	w.status = status
}

func (w *failingStreamResponseWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes == w.failAt {
		return 0, w.err
	}
	return len(data), nil
}

func TestForwardChatStreamBackendClosesStreamOnDownstreamWriteFailure(t *testing.T) {
	writeErr := errors.New("downstream write failed")
	stream := &failingRecvEventStream{
		events: []StreamEvent{
			StreamStarted{ID: "response-1", Model: "upstream-model"},
			StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "hello"}},
		},
		err: errors.New("unexpected receive after write failure"),
	}
	backend := &failingRecvStreamBackend{stream: stream}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	writer := &failingStreamResponseWriter{header: make(http.Header), err: writeErr, failAt: 1}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

	proxy.forwardChatStreamBackend(writer, request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")

	if writer.status != http.StatusOK || writer.writes != 1 {
		t.Fatalf("downstream writes = %d, status = %d, want one failed write after status 200", writer.writes, writer.status)
	}
	if !stream.closed {
		t.Fatal("backend event stream was not closed after downstream write failure")
	}
	stats := proxy.tracker.snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
		t.Fatalf("tracker stats = %+v, want one failed request", stats)
	}
}

func TestForwardChatStreamBackendClosesStreamOnContentWriteFailure(t *testing.T) {
	writeErr := errors.New("downstream content write failed")
	stream := &failingRecvEventStream{
		events: []StreamEvent{
			StreamStarted{ID: "response-1", Model: "upstream-model"},
			StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "hello"}},
		},
		err: errors.New("unexpected receive after write failure"),
	}
	backend := &failingRecvStreamBackend{stream: stream}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	writer := &failingStreamResponseWriter{header: make(http.Header), err: writeErr, failAt: 2}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

	proxy.forwardChatStreamBackend(writer, request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")

	if writer.status != http.StatusOK || writer.writes != 2 {
		t.Fatalf("downstream writes = %d, status = %d, want two writes with content write failing after status 200", writer.writes, writer.status)
	}
	if !stream.closed {
		t.Fatal("backend event stream was not closed after downstream content write failure")
	}
	stats := proxy.tracker.snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
		t.Fatalf("tracker stats = %+v, want one failed request", stats)
	}
}

type failingFlushStreamResponseWriter struct {
	header        http.Header
	status        int
	writes        int
	flushes       int
	legacyFlushes int
	err           error
}

func (w *failingFlushStreamResponseWriter) Header() http.Header {
	return w.header
}

func (w *failingFlushStreamResponseWriter) WriteHeader(status int) {
	w.status = status
}

func (w *failingFlushStreamResponseWriter) Write(data []byte) (int, error) {
	w.writes++
	return len(data), nil
}

func (w *failingFlushStreamResponseWriter) Flush() {
	w.legacyFlushes++
}

func (w *failingFlushStreamResponseWriter) FlushError() error {
	w.flushes++
	return w.err
}

func TestForwardChatStreamBackendClosesStreamOnDownstreamFlushFailure(t *testing.T) {
	flushErr := errors.New("downstream flush failed")
	stream := &failingRecvEventStream{
		events: []StreamEvent{
			StreamStarted{ID: "response-1", Model: "upstream-model"},
			StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "hello"}},
		},
		err: errors.New("unexpected receive after flush failure"),
	}
	backend := &failingRecvStreamBackend{stream: stream}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	writer := &failingFlushStreamResponseWriter{header: make(http.Header), err: flushErr}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

	proxy.forwardChatStreamBackend(writer, request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")

	if writer.status != http.StatusOK || writer.writes != 1 || writer.flushes != 1 || writer.legacyFlushes != 0 {
		t.Fatalf("downstream writes=%d flushes=%d status=%d, want one write and one failed flush after status 200", writer.writes, writer.flushes, writer.status)
	}
	if !stream.closed {
		t.Fatal("backend event stream was not closed after downstream flush failure")
	}
	stats := proxy.tracker.snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
		t.Fatalf("tracker stats = %+v, want one failed request", stats)
	}
}

func TestWriteBackendSSECommentReturnsFlushError(t *testing.T) {
	flushErr := errors.New("keepalive flush failed")
	writer := &failingFlushStreamResponseWriter{header: make(http.Header), err: flushErr}
	headersWritten := false

	err := writeBackendSSEComment(writer, writer, &headersWritten)
	if !errors.Is(err, flushErr) {
		t.Fatalf("writeBackendSSEComment() error = %v, want %v", err, flushErr)
	}
	if writer.flushes != 1 || writer.legacyFlushes != 0 {
		t.Fatalf("flushes=%d legacy flushes=%d, want FlushError only", writer.flushes, writer.legacyFlushes)
	}
}

func TestForwardChatStreamBackendClosesStreamOnTerminalWriteFailure(t *testing.T) {
	cases := []struct {
		name   string
		failAt int
	}{
		{name: "completion frame", failAt: 3},
		{name: "done frame", failAt: 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeErr := errors.New("downstream terminal write failed")
			stream := &failingRecvEventStream{
				events: []StreamEvent{
					StreamStarted{ID: "response-1", Model: "upstream-model"},
					StreamContentDelta{Index: 0, Part: ResponsePart{Kind: PartText, Text: "hello"}},
					StreamCompleted{FinishReason: "stop"},
				},
			}
			backend := &failingRecvStreamBackend{stream: stream}
			provider := &Provider{ID: "test"}
			proxy := newStreamTestProxy(backend, provider)
			body := `{"model":"test/model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			writer := &failingStreamResponseWriter{header: make(http.Header), err: writeErr, failAt: tc.failAt}
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

			proxy.forwardChatStreamBackend(writer, request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")

			if writer.status != http.StatusOK || writer.writes != tc.failAt {
				t.Fatalf("downstream writes = %d, status = %d, want failure on write %d after status 200", writer.writes, writer.status, tc.failAt)
			}
			if !stream.closed {
				t.Fatal("backend event stream was not closed after terminal write failure")
			}
			stats := proxy.tracker.snapshot()
			if len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
				t.Fatalf("tracker stats = %+v, want one failed request", stats)
			}
		})
	}
}

func TestForwardChatStreamBackendClosesBlockedRecvOnCancellation(t *testing.T) {
	stream := &blockingRecvEventStream{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
		recvDone: make(chan struct{}),
	}
	backend := &failingRecvStreamBackend{stream: stream}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := `{"model":"test/model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	writer := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		proxy.forwardChatStreamBackend(writer, request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")
		close(done)
	}()

	select {
	case <-stream.started:
	case <-time.After(time.Second):
		t.Fatal("backend Recv did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream request did not return after cancellation")
	}
	select {
	case <-stream.recvDone:
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock the in-flight backend Recv")
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("backend stream was not closed after request cancellation")
	}
	if writer.Body.Len() != 0 {
		t.Fatalf("canceled request wrote downstream data: %q", writer.Body.String())
	}
	stats := proxy.tracker.snapshot()
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].Successes != 0 {
		t.Fatalf("tracker stats = %+v, want one failed request", stats)
	}
}
