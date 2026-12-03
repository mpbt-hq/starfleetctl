// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// RetryPolicy controls transport-independent retries around a Backend.
// MaxAttempts includes the initial attempt.
type RetryPolicy struct {
	MaxAttempts       int
	BaseDelay         time.Duration
	MaxDelay          time.Duration
	MaxBufferedEvents int
	OnRetry           func(attempt int, providerErr ProviderError)
	ShouldRetry       func(providerErr ProviderError) bool
}

// RetryMiddleware retries normalized transient provider failures. Invocation
// retries require ReplaySafe; stream retries are limited to failures before
// the first content/tool delta has been exposed to the caller.
func RetryMiddleware(policy RetryPolicy) BackendMiddleware {
	if policy.MaxAttempts < 1 {
		policy.MaxAttempts = 1
	}
	if policy.BaseDelay < 0 {
		policy.BaseDelay = 0
	}
	if policy.MaxDelay <= 0 {
		policy.MaxDelay = 30 * time.Second
	}
	if policy.MaxBufferedEvents <= 0 {
		policy.MaxBufferedEvents = 64
	}
	return func(next Backend) Backend {
		return &retryBackend{next: next, policy: policy}
	}
}

type retryBackend struct {
	next   Backend
	policy RetryPolicy
}

func (b *retryBackend) Models(ctx context.Context) (ModelCatalog, error) {
	for attempt := 1; ; attempt++ {
		catalog, err := b.next.Models(ctx)
		if err == nil || attempt >= b.policy.MaxAttempts {
			return catalog, err
		}
		providerErr, ok := IsProviderError(err)
		if !ok || !shouldRetryProviderError(b.policy, providerErr) {
			return ModelCatalog{}, err
		}
		if b.policy.OnRetry != nil {
			b.policy.OnRetry(attempt, providerErr)
		}
		if err := waitRetry(ctx, retryDelay(b.policy, attempt, providerErr)); err != nil {
			return ModelCatalog{}, err
		}
	}
}

func (b *retryBackend) Invoke(ctx context.Context, inv Invocation) (BackendResponse, error) {
	if !inv.ReplaySafe || b.policy.MaxAttempts <= 1 {
		return b.next.Invoke(ctx, inv)
	}
	for attempt := 1; ; attempt++ {
		response, err := b.next.Invoke(ctx, inv)
		if err == nil || attempt >= b.policy.MaxAttempts {
			return response, err
		}
		providerErr, ok := IsProviderError(err)
		if !ok || !shouldRetryProviderError(b.policy, providerErr) {
			return BackendResponse{}, err
		}
		if b.policy.OnRetry != nil {
			b.policy.OnRetry(attempt, providerErr)
		}
		if err := waitRetry(ctx, retryDelay(b.policy, attempt, providerErr)); err != nil {
			return BackendResponse{}, err
		}
	}
}

func (b *retryBackend) Stream(ctx context.Context, inv Invocation) (EventStream, error) {
	maxAttempts := 1
	if inv.ReplaySafe {
		maxAttempts = b.policy.MaxAttempts
	}
	if maxAttempts <= 1 {
		stream, _, err := b.openStream(ctx, inv, maxAttempts)
		return stream, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	stream, attempts, err := b.openStream(streamCtx, inv, maxAttempts)
	if err != nil {
		cancel()
		return nil, err
	}
	return &retryingEventStream{
		ctx: streamCtx, cancel: cancel, backend: b.next, invocation: inv, policy: b.policy,
		maxAttempts: maxAttempts, attempts: attempts, current: stream,
		maxBufferedEvents: b.policy.MaxBufferedEvents, commitCh: make(chan struct{}),
	}, nil
}

func (b *retryBackend) openStream(ctx context.Context, inv Invocation, maxAttempts int) (EventStream, int, error) {
	for attempt := 1; ; attempt++ {
		stream, err := b.next.Stream(ctx, inv)
		if err == nil && stream == nil {
			err = errors.New("backend returned nil event stream")
		}
		if err == nil || attempt >= maxAttempts {
			return stream, attempt, err
		}
		providerErr, ok := IsProviderError(err)
		if !ok || !shouldRetryProviderError(b.policy, providerErr) {
			return nil, attempt, err
		}
		if b.policy.OnRetry != nil {
			b.policy.OnRetry(attempt, providerErr)
		}
		if err := waitRetry(ctx, retryDelay(b.policy, attempt, providerErr)); err != nil {
			return nil, attempt, err
		}
	}
}

func shouldRetryProviderError(policy RetryPolicy, providerErr ProviderError) bool {
	if policy.ShouldRetry != nil {
		return policy.ShouldRetry(providerErr)
	}
	return providerErr.Retryable
}

func retryDelay(policy RetryPolicy, attempt int, providerErr ProviderError) time.Duration {
	if providerErr.RetryAfter > 0 {
		if providerErr.RetryAfter > policy.MaxDelay {
			return policy.MaxDelay
		}
		return providerErr.RetryAfter
	}
	delay := policy.BaseDelay
	for i := 1; i < attempt && delay < policy.MaxDelay; i++ {
		if delay > policy.MaxDelay/2 {
			return policy.MaxDelay
		}
		delay *= 2
	}
	if delay > policy.MaxDelay {
		return policy.MaxDelay
	}
	return delay
}

func waitRetryForStream(ctx context.Context, delay time.Duration, commitCh <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		select {
		case <-commitCh:
			return errStreamCommitted
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-commitCh:
		return errStreamCommitted
	case <-timer.C:
		return nil
	}
}

func waitRetry(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

const (
	streamRetryStateOpen uint32 = iota
	streamRetryStateRetrying
	streamRetryStateAttemptStarted
	streamRetryStateCommitted
)

var errStreamCommitted = errors.New("modelproxy: downstream stream committed")

type retryingEventStream struct {
	mu                sync.Mutex
	ctx               context.Context
	cancel            context.CancelFunc
	backend           Backend
	invocation        Invocation
	policy            RetryPolicy
	maxAttempts       int
	attempts          int
	maxBufferedEvents int
	current           EventStream
	preContent        []StreamEvent
	pending           []StreamEvent
	pendingErr        error
	errSent           bool
	commitState       atomic.Uint32
	commitCh          chan struct{}
	commitOnce        sync.Once
	terminal          bool
	closed            bool
}

func (s *retryingEventStream) Commit() {
	s.commitState.Store(streamRetryStateCommitted)
	s.commitOnce.Do(func() { close(s.commitCh) })
}

func (s *retryingEventStream) committed() bool {
	return s.commitState.Load() == streamRetryStateCommitted
}

func (s *retryingEventStream) beginRetry() bool {
	return s.commitState.CompareAndSwap(streamRetryStateOpen, streamRetryStateRetrying)
}

func (s *retryingEventStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	current := s.current
	s.current = nil
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if current != nil {
		return current.Close()
	}
	return nil
}

func (s *retryingEventStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *retryingEventStream) currentStream() (EventStream, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current, s.closed
}

func (s *retryingEventStream) Recv() (StreamEvent, error) {
	for {
		if s.isClosed() {
			return nil, io.EOF
		}
		if len(s.pending) > 0 {
			event := s.pending[0]
			s.pending = s.pending[1:]
			return event, nil
		}
		if s.pendingErr != nil && !s.errSent {
			s.errSent = true
			return nil, s.pendingErr
		}
		if s.terminal || s.errSent {
			return nil, io.EOF
		}
		current, closed := s.currentStream()
		if closed || current == nil {
			return nil, io.EOF
		}
		event, err := current.Recv()
		if s.isClosed() {
			return nil, io.EOF
		}
		if err != nil {
			providerErr := streamProviderError(err)
			if s.invocation.ReplaySafe && !s.committed() && shouldRetryProviderError(s.policy, providerErr) &&
				s.attempts < s.maxAttempts && s.beginRetry() {
				retryErr, retryProviderErr := s.retry(providerErr)
				if retryErr == nil && retryProviderErr == nil {
					continue
				}
				s.terminal = true
				if retryProviderErr != nil {
					s.queuePreContent(StreamFailed{Error: *retryProviderErr}, true)
					continue
				}
				s.pending = append(s.pending, s.preContent...)
				s.preContent = nil
				s.pendingErr = retryErr
				continue
			}
			s.terminal = true
			s.pending = append(s.pending, s.preContent...)
			s.preContent = nil
			s.pendingErr = err
			continue
		}
		if s.committed() && len(s.preContent) > 0 {
			s.pending = append(s.pending, s.preContent...)
			s.preContent = nil
			s.pending = append(s.pending, event)
			switch event.(type) {
			case StreamFailed, StreamCompleted:
				s.terminal = true
			}
			continue
		}

		switch typed := event.(type) {
		case StreamStarted, StreamNotice, StreamUsageUpdate:
			if s.committed() {
				s.queuePreContent(event, false)
				continue
			}
			if len(s.preContent) >= s.maxBufferedEvents {
				s.commitState.Store(streamRetryStateCommitted)
				s.pending = append(s.pending, s.preContent...)
				s.preContent = nil
				s.pending = append(s.pending, event)
			} else {
				s.preContent = append(s.preContent, event)
			}
		case StreamContentDelta, StreamToolCallDelta:
			if s.committed() {
				if len(s.preContent) > 0 {
					s.queuePreContent(event, false)
					continue
				}
				return event, nil
			}
			s.commitState.Store(streamRetryStateCommitted)
			s.queuePreContent(event, false)
		case StreamFailed:
			if s.invocation.ReplaySafe && shouldRetryProviderError(s.policy, typed.Error) && s.attempts < s.maxAttempts && s.beginRetry() {
				retryErr, providerErr := s.retry(typed.Error)
				if retryErr == nil && providerErr == nil {
					continue
				}
				s.terminal = true
				if providerErr != nil {
					s.queuePreContent(StreamFailed{Error: *providerErr}, true)
					continue
				}
				s.pending = append(s.pending, s.preContent...)
				s.preContent = nil
				s.pendingErr = retryErr
				continue
			}
			s.terminal = true
			s.queuePreContent(event, true)
		case StreamCompleted:
			s.terminal = true
			s.queuePreContent(event, true)
		default:
			if s.committed() {
				if len(s.preContent) > 0 {
					s.queuePreContent(event, false)
					continue
				}
				return event, nil
			}
			s.commitState.Store(streamRetryStateCommitted)
			s.queuePreContent(event, false)
		}
	}
}

func (s *retryingEventStream) queuePreContent(event StreamEvent, terminal bool) {
	s.pending = append(s.pending, s.preContent...)
	s.preContent = nil
	s.pending = append(s.pending, event)
	if terminal {
		s.terminal = true
	}
}

// retry replaces a failed pre-content stream. A provider error from stream
// setup is returned as a terminal event; local/context errors remain Go errors.
func (s *retryingEventStream) retry(failure ProviderError) (error, *ProviderError) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return io.EOF, nil
	}
	current := s.current
	s.current = nil
	s.mu.Unlock()
	if current != nil {
		_ = current.Close()
	}
	lastProviderErr := failure
	for s.attempts < s.maxAttempts {
		if s.commitState.Load() != streamRetryStateRetrying {
			return nil, &lastProviderErr
		}
		if s.policy.OnRetry != nil {
			s.policy.OnRetry(s.attempts, lastProviderErr)
		}
		if err := waitRetryForStream(s.ctx, retryDelay(s.policy, s.attempts, lastProviderErr), s.commitCh); err != nil {
			if errors.Is(err, errStreamCommitted) {
				return nil, &lastProviderErr
			}
			return err, nil
		}
		if !s.commitState.CompareAndSwap(streamRetryStateRetrying, streamRetryStateAttemptStarted) {
			return nil, &lastProviderErr
		}
		s.attempts++
		stream, err := s.backend.Stream(s.ctx, s.invocation)
		if err == nil && stream == nil {
			err = errors.New("backend returned nil event stream")
		}
		if err == nil {
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = stream.Close()
				return io.EOF, nil
			}
			s.current = stream
			s.mu.Unlock()
			s.preContent = nil
			s.commitState.CompareAndSwap(streamRetryStateAttemptStarted, streamRetryStateOpen)
			return nil, nil
		}
		providerErr, ok := IsProviderError(err)
		if !ok {
			return err, nil
		}
		lastProviderErr = providerErr
		if !shouldRetryProviderError(s.policy, providerErr) || s.attempts >= s.maxAttempts {
			return nil, &lastProviderErr
		}
		if !s.commitState.CompareAndSwap(streamRetryStateAttemptStarted, streamRetryStateRetrying) {
			return nil, &lastProviderErr
		}
	}
	return nil, &lastProviderErr
}
