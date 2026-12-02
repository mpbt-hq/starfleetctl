// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type backendContractStub struct {
	calls *[]string
}

func (b backendContractStub) Models(context.Context) (ModelCatalog, error) {
	*b.calls = append(*b.calls, "backend")
	return ModelCatalog{}, nil
}

func (backendContractStub) Invoke(context.Context, Invocation) (BackendResponse, error) {
	return BackendResponse{}, nil
}

func (backendContractStub) Stream(context.Context, Invocation) (EventStream, error) {
	return nil, nil
}

type recordingBackend struct {
	Backend
	calls *[]string
	name  string
}

func (b recordingBackend) Models(ctx context.Context) (ModelCatalog, error) {
	*b.calls = append(*b.calls, b.name)
	return b.Backend.Models(ctx)
}

func TestWrapBackendMiddlewareOrder(t *testing.T) {
	var calls []string
	middleware := func(name string) BackendMiddleware {
		return func(next Backend) Backend {
			return recordingBackend{Backend: next, calls: &calls, name: name}
		}
	}
	backend := WrapBackend(
		backendContractStub{calls: &calls},
		middleware("outer"),
		middleware("inner"),
	)
	if _, err := backend.Models(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"outer", "inner", "backend"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("middleware order = %v, want %v", calls, want)
	}
}

func TestProviderErrorUnwrap(t *testing.T) {
	cause := errors.New("connection reset")
	err := ProviderError{
		Kind:      ProviderErrorUnavailable,
		Message:   "upstream unavailable",
		Retryable: true,
		Cause:     cause,
	}
	if got := err.Error(); got != "upstream unavailable" {
		t.Fatalf("Error() = %q, want upstream message", got)
	}
	if !errors.Is(err, cause) {
		t.Fatal("ProviderError does not unwrap its cause")
	}
	got, ok := IsProviderError(err)
	if !ok || got.Kind != ProviderErrorUnavailable || !got.Retryable {
		t.Fatalf("IsProviderError = (%+v, %v), want retryable unavailable error", got, ok)
	}
	pointerError := &ProviderError{Kind: ProviderErrorTimeout, Message: "deadline"}
	got, ok = IsProviderError(pointerError)
	if !ok || got.Kind != ProviderErrorTimeout {
		t.Fatalf("IsProviderError(pointer) = (%+v, %v), want timeout error", got, ok)
	}
}

func TestStreamFailureIsAStreamEvent(t *testing.T) {
	var event StreamEvent = StreamFailed{
		Error: ProviderError{
			Kind:      ProviderErrorRateLimited,
			Message:   "rate limited",
			Retryable: true,
		},
	}
	failed, ok := event.(StreamFailed)
	if !ok {
		t.Fatalf("event type = %T, want StreamFailed", event)
	}
	if failed.Error.Kind != ProviderErrorRateLimited || !failed.Error.Retryable {
		t.Fatalf("stream failure = %+v", failed)
	}
}
