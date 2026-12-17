// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

type retryTestBackend struct {
	modelsFn func(context.Context) (ModelCatalog, error)
	invokeFn func(context.Context, Invocation) (BackendResponse, error)
	streamFn func(context.Context, Invocation) (EventStream, error)
}

func (b *retryTestBackend) Models(ctx context.Context) (ModelCatalog, error) {
	if b.modelsFn != nil {
		return b.modelsFn(ctx)
	}
	return ModelCatalog{}, nil
}

func (b *retryTestBackend) Invoke(ctx context.Context, inv Invocation) (BackendResponse, error) {
	if b.invokeFn != nil {
		return b.invokeFn(ctx, inv)
	}
	return BackendResponse{}, nil
}

func (b *retryTestBackend) Stream(ctx context.Context, inv Invocation) (EventStream, error) {
	if b.streamFn != nil {
		return b.streamFn(ctx, inv)
	}
	return &retryTestEventStream{}, nil
}

type retryTestEventStream struct {
	events []StreamEvent
	index  int
	closed bool
}

func (s *retryTestEventStream) Recv() (StreamEvent, error) {
	if s.index >= len(s.events) {
		return nil, io.EOF
	}
	event := s.events[s.index]
	s.index++
	return event, nil
}

func (s *retryTestEventStream) Close() error {
	s.closed = true
	return nil
}

func TestRetryMiddlewareRetriesModelsAndReplaySafeInvocations(t *testing.T) {
	modelCalls := 0
	invokeCalls := 0
	backend := &retryTestBackend{
		modelsFn: func(context.Context) (ModelCatalog, error) {
			modelCalls++
			if modelCalls == 1 {
				return ModelCatalog{}, ProviderError{Kind: ProviderErrorUnavailable, Message: "temporarily unavailable", Retryable: true}
			}
			return ModelCatalog{Models: []BackendModel{{ID: "model-a"}}}, nil
		},
		invokeFn: func(context.Context, Invocation) (BackendResponse, error) {
			invokeCalls++
			if invokeCalls == 1 {
				return BackendResponse{}, ProviderError{Kind: ProviderErrorUnavailable, Message: "temporary", Retryable: true}
			}
			return BackendResponse{ID: "response-1"}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 2}))

	catalog, err := wrapped.Models(context.Background())
	if err != nil || len(catalog.Models) != 1 || modelCalls != 2 {
		t.Fatalf("Models = %+v, %v; calls=%d", catalog, err, modelCalls)
	}
	if _, err := wrapped.Invoke(context.Background(), Invocation{}); err == nil || invokeCalls != 1 {
		t.Fatalf("non-replay-safe Invoke calls=%d err=%v, want one attempt and error", invokeCalls, err)
	}
	invokeCalls = 0
	response, err := wrapped.Invoke(context.Background(), Invocation{ReplaySafe: true})
	if err != nil || response.ID != "response-1" || invokeCalls != 2 {
		t.Fatalf("replay-safe Invoke = %+v, %v; calls=%d", response, err, invokeCalls)
	}
}

func TestRetryMiddlewareRetriesStreamFailureBeforeContent(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			if streamCalls == 1 {
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "failed-attempt"},
					StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "overloaded", Retryable: true}},
				}}, nil
			}
			return &retryTestEventStream{events: []StreamEvent{
				StreamStarted{ID: "successful-attempt"},
				StreamContentDelta{Part: ResponsePart{Kind: PartText, Text: "hello"}},
				StreamCompleted{FinishReason: "stop"},
			}}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 2}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	var events []StreamEvent
	for {
		event, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
		events = append(events, event)
	}
	if streamCalls != 2 || len(events) != 3 {
		t.Fatalf("stream calls=%d events=%#v", streamCalls, events)
	}
	started, ok := events[0].(StreamStarted)
	if !ok || started.ID != "successful-attempt" {
		t.Fatalf("first visible event = %#v, want successful attempt start", events[0])
	}
	if _, ok := events[1].(StreamContentDelta); !ok {
		t.Fatalf("second visible event = %#v, want content", events[1])
	}
	if _, ok := events[2].(StreamCompleted); !ok {
		t.Fatalf("third visible event = %#v, want completion", events[2])
	}
}

func TestRetryMiddlewareDoesNotRetryAfterStreamContent(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			return &retryTestEventStream{events: []StreamEvent{
				StreamStarted{ID: "attempt"},
				StreamContentDelta{Part: ResponsePart{Kind: PartText, Text: "partial"}},
				StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "interrupted", Retryable: true}},
			}}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 3}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for {
		_, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
	}
	if streamCalls != 1 {
		t.Fatalf("stream calls = %d, want no retry after content", streamCalls)
	}
}

func TestRetryMiddlewareDoesNotTreatStreamNoticeAsRetryPermission(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			return &retryTestEventStream{events: []StreamEvent{
				StreamNotice{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "notice", Retryable: true}},
				StreamCompleted{},
			}}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 3}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := first.(StreamNotice); !ok {
		t.Fatalf("first event = %#v, want notice", first)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if streamCalls != 1 {
		t.Fatalf("stream calls = %d, want no retry for StreamNotice", streamCalls)
	}
}

func TestRetryMiddlewareStopsWhenContextIsCancelled(t *testing.T) {
	calls := 0
	backend := &retryTestBackend{
		modelsFn: func(context.Context) (ModelCatalog, error) {
			calls++
			return ModelCatalog{}, ProviderError{Kind: ProviderErrorUnavailable, Message: "retry", Retryable: true}
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 3, BaseDelay: time.Hour}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := wrapped.Models(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Models error = %v, want context cancellation", err)
	}
	if calls != 1 {
		t.Fatalf("Models calls = %d, want 1", calls)
	}
}

func TestRetryMiddlewareReturnsTerminalFailureWhenRetrySetupFails(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			if streamCalls == 1 {
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "initial-attempt"},
					StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "initial failure", Retryable: true}},
				}}, nil
			}
			return nil, ProviderError{Kind: ProviderErrorUnavailable, Message: "retry setup failed", Retryable: true}
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 2}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	first, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	started, ok := first.(StreamStarted)
	if !ok || started.ID != "initial-attempt" {
		t.Fatalf("first event = %#v, want initial attempt start", first)
	}
	second, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := second.(StreamFailed)
	if !ok || failed.Error.Message != "retry setup failed" {
		t.Fatalf("second event = %#v, want terminal retry setup failure", second)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal Recv error = %v, want EOF", err)
	}
	if streamCalls != 2 {
		t.Fatalf("stream calls = %d, want initial attempt plus one retry", streamCalls)
	}
}

type retryTestBlockingStream struct {
	first   bool
	events  chan StreamEvent
	entered chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (s *retryTestBlockingStream) Recv() (StreamEvent, error) {
	if !s.first {
		s.first = true
		return StreamStarted{ID: "pre-content"}, nil
	}
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	select {
	case event := <-s.events:
		return event, nil
	case <-s.closed:
		return nil, io.EOF
	}
}

func (s *retryTestBlockingStream) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func TestRetryMiddlewareCommitPreventsPreContentRetry(t *testing.T) {
	streamCalls := 0
	source := &retryTestBlockingStream{
		events: make(chan StreamEvent, 1), entered: make(chan struct{}), closed: make(chan struct{}),
	}
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			return source, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 3}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	committer, ok := stream.(CommitAwareEventStream)
	if !ok {
		t.Fatalf("stream %T does not expose downstream commit signal", stream)
	}

	firstEvent := make(chan StreamEvent, 1)
	firstErr := make(chan error, 1)
	go func() {
		event, recvErr := stream.Recv()
		firstEvent <- event
		firstErr <- recvErr
	}()
	select {
	case <-source.entered:
	case <-time.After(time.Second):
		t.Fatal("stream did not reach blocked pre-content read")
	}
	committer.Commit()
	source.events <- StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "after keepalive", Retryable: true}}

	select {
	case event := <-firstEvent:
		if recvErr := <-firstErr; recvErr != nil {
			t.Fatal(recvErr)
		}
		if _, ok := event.(StreamStarted); !ok {
			t.Fatalf("first event = %#v, want buffered start", event)
		}
	case <-time.After(time.Second):
		t.Fatal("Recv did not return after terminal provider failure")
	}
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := event.(StreamFailed); !ok {
		t.Fatalf("second event = %#v, want terminal failure", event)
	}
	if streamCalls != 1 {
		t.Fatalf("stream calls = %d, want no retry after Commit", streamCalls)
	}
}

func TestRetryMiddlewareCloseUnblocksConcurrentRecv(t *testing.T) {
	source := &retryTestBlockingStream{
		events: make(chan StreamEvent, 1), entered: make(chan struct{}), closed: make(chan struct{}),
	}
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			return source, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 2}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, recvErr := stream.Recv()
		result <- recvErr
	}()
	select {
	case <-source.entered:
	case <-time.After(time.Second):
		t.Fatal("Recv did not reach the blocking upstream read")
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case recvErr := <-result:
		if !errors.Is(recvErr, io.EOF) {
			t.Fatalf("Recv error after Close = %v, want EOF", recvErr)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock concurrent Recv")
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after Close = %v, want EOF", err)
	}
}

func TestRetryMiddlewareCommitAbortsRetryBackoff(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			return &retryTestEventStream{events: []StreamEvent{
				StreamStarted{ID: "pre-content"},
				StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "retry", Retryable: true}},
			}}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   time.Hour,
	}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	committer, ok := stream.(CommitAwareEventStream)
	if !ok {
		t.Fatalf("stream %T does not expose downstream commit signal", stream)
	}
	retrying, ok := stream.(*retryingEventStream)
	if !ok {
		t.Fatalf("stream %T is not the retrying stream", stream)
	}

	type recvResult struct {
		event StreamEvent
		err   error
	}
	resultCh := make(chan recvResult, 1)
	go func() {
		event, recvErr := stream.Recv()
		resultCh <- recvResult{event: event, err: recvErr}
	}()
	deadline := time.After(time.Second)
	for retrying.commitState.Load() != streamRetryStateRetrying {
		select {
		case <-deadline:
			t.Fatal("stream did not enter retry backoff")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	committer.Commit()

	select {
	case result := <-resultCh:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if _, ok := result.event.(StreamStarted); !ok {
			t.Fatalf("first event = %#v, want buffered start", result.event)
		}
	case <-time.After(time.Second):
		t.Fatal("Recv did not resume after Commit aborted retry backoff")
	}
	event, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := event.(StreamFailed); !ok {
		t.Fatalf("second event = %#v, want terminal failure", event)
	}
	if streamCalls != 1 {
		t.Fatalf("stream calls = %d, want no retry after Commit", streamCalls)
	}
}

func TestRetryMiddlewareCloseUnblocksRetrySetup(t *testing.T) {
	retryStarted := make(chan struct{})
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(ctx context.Context, _ Invocation) (EventStream, error) {
			streamCalls++
			if streamCalls == 1 {
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "initial-attempt"},
					StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "initial failure", Retryable: true}},
				}}, nil
			}
			close(retryStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 2}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	result := make(chan error, 1)
	go func() {
		for {
			_, recvErr := stream.Recv()
			if recvErr != nil {
				result <- recvErr
				return
			}
		}
	}()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("retry setup did not start")
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case recvErr := <-result:
		if !errors.Is(recvErr, io.EOF) {
			t.Fatalf("Recv error after Close = %v, want EOF", recvErr)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel in-flight retry setup")
	}
	if streamCalls != 2 {
		t.Fatalf("stream calls = %d, want initial attempt plus one retry setup", streamCalls)
	}
}

func TestRetryMiddlewarePreContentBufferLimitCommitsStream(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			return &retryTestEventStream{events: []StreamEvent{
				StreamStarted{ID: "attempt"},
				StreamNotice{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "notice"}},
				StreamUsageUpdate{},
				StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "after buffer limit", Retryable: true}},
			}}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{
		MaxAttempts:       3,
		MaxBufferedEvents: 2,
	}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	for i, want := range []any{
		StreamStarted{},
		StreamNotice{},
		StreamUsageUpdate{},
		StreamFailed{},
	} {
		event, recvErr := stream.Recv()
		if recvErr != nil {
			t.Fatalf("Recv event %d: %v", i, recvErr)
		}
		switch want.(type) {
		case StreamStarted:
			if got, ok := event.(StreamStarted); !ok || got.ID != "attempt" {
				t.Fatalf("event %d = %#v, want initial StreamStarted", i, event)
			}
		case StreamNotice:
			if _, ok := event.(StreamNotice); !ok {
				t.Fatalf("event %d = %#v, want StreamNotice", i, event)
			}
		case StreamUsageUpdate:
			if _, ok := event.(StreamUsageUpdate); !ok {
				t.Fatalf("event %d = %#v, want StreamUsageUpdate", i, event)
			}
		case StreamFailed:
			if got, ok := event.(StreamFailed); !ok || got.Error.Message != "after buffer limit" {
				t.Fatalf("event %d = %#v, want terminal StreamFailed", i, event)
			}
		}
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal Recv error = %v, want EOF", err)
	}
	if streamCalls != 1 {
		t.Fatalf("stream calls = %d, want no retry after pre-content buffer limit commits", streamCalls)
	}
}

func TestRetryMiddlewareStopsAfterMaxStreamSetupAttempts(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			if streamCalls == 1 {
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "initial-attempt"},
					StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "initial failure", Retryable: true}},
				}}, nil
			}
			return nil, ProviderError{
				Kind: ProviderErrorUnavailable, Message: "retry setup failed", Retryable: true,
			}
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 3}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	if event, err := stream.Recv(); err != nil {
		t.Fatalf("first Recv: %v", err)
	} else if started, ok := event.(StreamStarted); !ok || started.ID != "initial-attempt" {
		t.Fatalf("first event = %#v, want initial StreamStarted", event)
	}
	if event, err := stream.Recv(); err != nil {
		t.Fatalf("terminal Recv: %v", err)
	} else if failed, ok := event.(StreamFailed); !ok || failed.Error.Message != "retry setup failed" {
		t.Fatalf("terminal event = %#v, want retry setup failure", event)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after terminal failure = %v, want EOF", err)
	}
	if streamCalls != 3 {
		t.Fatalf("stream calls = %d, want MaxAttempts=3 including the initial attempt", streamCalls)
	}
}

func TestRetryMiddlewareCommitDuringRetrySetupPreventsFurtherRetry(t *testing.T) {
	retryStarted := make(chan struct{})
	finishSetup := make(chan struct{})
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			switch streamCalls {
			case 1:
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "initial-attempt"},
					StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "initial failure", Retryable: true}},
				}}, nil
			case 2:
				close(retryStarted)
				<-finishSetup
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "retry-attempt"},
					StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "failure after commit", Retryable: true}},
				}}, nil
			default:
				return &retryTestEventStream{events: []StreamEvent{
					StreamStarted{ID: "unexpected-third-attempt"},
					StreamCompleted{},
				}}, nil
			}
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 3}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	committer, ok := stream.(CommitAwareEventStream)
	if !ok {
		t.Fatalf("stream %T does not expose downstream commit signal", stream)
	}

	type recvResult struct {
		events []StreamEvent
		err    error
	}
	result := make(chan recvResult, 1)
	go func() {
		var events []StreamEvent
		for {
			event, recvErr := stream.Recv()
			if errors.Is(recvErr, io.EOF) {
				result <- recvResult{events: events}
				return
			}
			if recvErr != nil {
				result <- recvResult{events: events, err: recvErr}
				return
			}
			events = append(events, event)
		}
	}()
	select {
	case <-retryStarted:
	case <-time.After(time.Second):
		t.Fatal("retry backend setup did not start")
	}
	committer.Commit()
	close(finishSetup)

	select {
	case got := <-result:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if len(got.events) != 2 {
			t.Fatalf("events = %#v, want retry start and terminal failure", got.events)
		}
		if started, ok := got.events[0].(StreamStarted); !ok || started.ID != "retry-attempt" {
			t.Fatalf("first event = %#v, want retry attempt start", got.events[0])
		}
		if failed, ok := got.events[1].(StreamFailed); !ok || failed.Error.Message != "failure after commit" {
			t.Fatalf("second event = %#v, want terminal failure after commit", got.events[1])
		}
	case <-time.After(time.Second):
		t.Fatal("Recv did not finish after retry setup completed")
	}
	if streamCalls != 2 {
		t.Fatalf("stream calls = %d, want no further retry after Commit", streamCalls)
	}
}


func TestRetryMiddlewareRetriesInitialStreamSetupFailure(t *testing.T) {
	streamCalls := 0
	backend := &retryTestBackend{
		streamFn: func(context.Context, Invocation) (EventStream, error) {
			streamCalls++
			if streamCalls == 1 {
				return nil, ProviderError{
					Kind: ProviderErrorUnavailable, Message: "initial setup failure", Retryable: true,
				}
			}
			return &retryTestEventStream{events: []StreamEvent{
				StreamStarted{ID: "successful-attempt"},
				StreamContentDelta{Part: ResponsePart{Kind: PartText, Text: "hello"}},
				StreamCompleted{FinishReason: "stop"},
			}}, nil
		},
	}
	wrapped := WrapBackend(backend, RetryMiddleware(RetryPolicy{MaxAttempts: 2}))
	stream, err := wrapped.Stream(context.Background(), Invocation{ReplaySafe: true})
	if err != nil {
		t.Fatalf("Stream after retryable initial setup failure: %v", err)
	}
	defer stream.Close()

	var events []StreamEvent
	for {
		event, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			t.Fatal(recvErr)
		}
		events = append(events, event)
	}
	if streamCalls != 2 {
		t.Fatalf("stream calls = %d, want initial setup plus one retry", streamCalls)
	}
	if len(events) != 3 {
		t.Fatalf("events = %#v, want successful attempt start, content, and completion", events)
	}
	if started, ok := events[0].(StreamStarted); !ok || started.ID != "successful-attempt" {
		t.Fatalf("first event = %#v, want successful retry start", events[0])
	}
	if delta, ok := events[1].(StreamContentDelta); !ok || delta.Part.Text != "hello" {
		t.Fatalf("second event = %#v, want successful content delta", events[1])
	}
	if _, ok := events[2].(StreamCompleted); !ok {
		t.Fatalf("third event = %#v, want completion", events[2])
	}
}
