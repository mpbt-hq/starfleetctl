// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockingEventStream struct {
	started   chan struct{}
	closed    chan struct{}
	recvDone  chan struct{}
	startOnce sync.Once
	closeOnce sync.Once
}

func (s *blockingEventStream) Recv() (StreamEvent, error) {
	s.startOnce.Do(func() {
		close(s.started)
	})
	defer close(s.recvDone)
	<-s.closed
	return nil, io.EOF
}

func (s *blockingEventStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
	})
	return nil
}

type blockingStreamBackend struct {
	stream *blockingEventStream
}

func (b *blockingStreamBackend) Models(context.Context) (ModelCatalog, error) {
	return ModelCatalog{}, nil
}

func (b *blockingStreamBackend) Invoke(context.Context, Invocation) (BackendResponse, error) {
	return BackendResponse{}, io.ErrUnexpectedEOF
}

func (b *blockingStreamBackend) Stream(context.Context, Invocation) (EventStream, error) {
	return b.stream, nil
}

func TestForwardChatStreamBackendClosesStreamOnRequestCancellation(t *testing.T) {
	stream := &blockingEventStream{
		started:  make(chan struct{}),
		closed:   make(chan struct{}),
		recvDone: make(chan struct{}),
	}
	backend := &blockingStreamBackend{stream: stream}
	provider := &Provider{ID: "test"}
	proxy := newStreamTestProxy(backend, provider)
	body := "{\"model\":\"test/model\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		proxy.forwardChatStreamBackend(httptest.NewRecorder(), request, provider, "upstream-model", []byte(body), "Enterprise", "test/model", 0, "session-1")
		close(done)
	}()

	select {
	case <-stream.started:
	case <-time.After(2 * time.Second):
		t.Fatal("stream Recv did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream handler did not return after request cancellation")
	}
	select {
	case <-stream.closed:
	default:
		t.Fatal("request cancellation did not close the backend stream")
	}
	select {
	case <-stream.recvDone:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked stream Recv did not exit after Close")
	}
}

type commitAwareTestStream struct {
	committed atomic.Bool
}

func (s *commitAwareTestStream) Recv() (StreamEvent, error) {
	return nil, io.EOF
}

func (s *commitAwareTestStream) Close() error {
	return nil
}

func (s *commitAwareTestStream) Commit() {
	s.committed.Store(true)
}

func TestBackendStreamResponseWriteKeepaliveCommitsStream(t *testing.T) {
	recorder := httptest.NewRecorder()
	stream := &commitAwareTestStream{}
	var eventStream EventStream = stream
	response := newBackendStreamResponse(recorder, &eventStream)

	if err := response.writeKeepalive(); err != nil {
		t.Fatal(err)
	}
	if !stream.committed.Load() {
		t.Fatal("keepalive did not commit the retry-aware stream")
	}
	if body := recorder.Body.String(); body != ": keepalive\n\n" {
		t.Fatalf("keepalive body = %q, want SSE comment", body)
	}
	if !response.headersWritten {
		t.Fatal("keepalive did not mark response headers as written")
	}
}
