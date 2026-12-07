// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"testing"
	"strings"
)

type failingRecvEventStream struct {
	event  StreamEvent
	err    error
	closed bool
	sent   bool
}

func (s *failingRecvEventStream) Recv() (StreamEvent, error) {
	if !s.sent {
		s.sent = true
		return s.event, nil
	}
	return nil, s.err
}

func (s *failingRecvEventStream) Close() error {
	s.closed = true
	return nil
}

type failingRecvStreamBackend struct {
	stream *failingRecvEventStream
}

func (b *failingRecvStreamBackend) Models(context.Context) (ModelCatalog, error) {
	return ModelCatalog{}, nil
}

func (b *failingRecvStreamBackend) Invoke(context.Context, Invocation) (BackendResponse, error) {
	return BackendResponse{}, errors.New("unexpected Invoke")
}

func (b *failingRecvStreamBackend) Stream(context.Context, Invocation) (EventStream, error) {
	return b.stream, nil
}

func TestForwardChatStreamBackendHandlesRecvFailure(t *testing.T) {
	stream := &failingRecvEventStream{
		event: StreamStarted{ID: "response-1", Model: "upstream-model"},
		err:   errors.New("receive failed"),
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
