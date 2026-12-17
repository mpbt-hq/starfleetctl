// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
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
