// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

type backendStreamRecvResult struct {
	event StreamEvent
	err   error
}

func (p *Proxy) forwardChatStreamBackend(w http.ResponseWriter, r *http.Request, prov *Provider, model string, body []byte, ship, requestedModel string, effectiveLimit int, sessionID string) {
	inv, streaming, err := decodeOpenAIChatRequest(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !streaming {
		p.forwardChatUnary(w, r, prov, model, body, ship, requestedModel, effectiveLimit, sessionID)
		return
	}
	inv.Model = model
	inv.ReplaySafe = true
	inv.Metadata = openAIInvocationMetadata(r, sessionID)

	startTime := time.Now()
	var retries atomic.Int64
	var stream EventStream
	openStream := func() error {
		if !p.waitForSaturationGate(r.Context(), prov.ID) {
			return r.Context().Err()
		}
		backend, backendErr := p.backendForProvider(prov)
		if backendErr != nil {
			return backendErr
		}
		policy := p.newBackendStreamRetryPolicy(prov, requestedModel, &retries)

		wrapped := WrapBackend(backend, RetryMiddleware(policy))
		var openErr error
		stream, openErr = wrapped.Stream(r.Context(), inv)
		if openErr == nil {
			p.clearSaturation(prov.ID)
		}
		return openErr
	}

	if err := openStream(); err != nil {
		if r.Context().Err() != nil {
			p.tracker.record(ship, prov.ID, requestedModel, nil, int(retries.Load()), true)
			return
		}
		providerErr := streamProviderError(err)
		if isProviderSaturationError(providerErr) {
			p.recordSaturationDelay(prov, providerErr.RetryAfter)
		}
		if ok, failoverErr := p.tryBackendStreamFailover(w, &prov, &model, &inv, requestedModel, sessionID, ship, &effectiveLimit, &retries, &stream, startTime, providerErr, openStream); !ok {
			if failoverErr != nil {
				providerErr = streamProviderError(failoverErr)
				if isProviderSaturationError(providerErr) {
					p.recordSaturationDelay(prov, providerErr.RetryAfter)
				}
			}
			p.tracker.record(ship, prov.ID, requestedModel, nil, int(retries.Load()), true)
			if strat := p.getStrategyForModel(requestedModel); strat != nil {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, providerErr)
				p.checkCircuitBreaker(strat, model)
			}
			writeProviderError(w, providerErr)
			return
		}
	}

	headersWritten := false
	sawContent := false
	var usage *Usage
	usageSent := false
	var started StreamStarted
	var preContent []StreamEvent
	choiceStarted := make(map[int]bool)
	flusher, _ := w.(http.Flusher)

	commit := func() {
		if aware, ok := stream.(CommitAwareEventStream); ok {
			aware.Commit()
		}
	}
	writeFrame := func(frame StreamFrameMetadata, payload []byte) error {
		commit()
		return writeBackendSSEFrame(w, flusher, &headersWritten, frame, payload)
	}
	writeJSON := func(frame StreamFrameMetadata, value any) error {
		payload, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return marshalErr
		}
		return writeFrame(frame, payload)
	}
	flushPreContent := func() error {
		for _, buffered := range preContent {
			switch event := buffered.(type) {
			case StreamStarted:
				if err := writeBackendStreamStarted(writeJSON, event, model); err != nil {
					return err
				}
				choiceStarted[0] = true
			case StreamNotice:
				if err := writeBackendStreamNotice(writeJSON, event); err != nil {
					return err
				}
			case StreamUsageUpdate:
				usage = backendUsage(event.Usage)
				if err := writeBackendStreamUsage(writeJSON, started, model, event); err != nil {
					return err
				}
				usageSent = true
			}
		}
		preContent = nil
		return nil
	}
	finish := func(failed bool, failure error) {
		p.tracker.record(ship, prov.ID, requestedModel, usage, int(retries.Load()), failed)
		if strat := p.getStrategyForModel(requestedModel); strat != nil {
			tokens := 0
			if usage != nil {
				tokens = int(usage.PromptTokens + usage.CompletionTokens)
			}
			p.recordStrategyMetrics(strat, model, time.Since(startTime), tokens, failure)
			p.checkCircuitBreaker(strat, model)
		}
	}

	recvCh := make(chan backendStreamRecvResult, 1)
	startRecv := func() {
		current := stream
		go func() {
			event, recvErr := current.Recv()
			select {
			case recvCh <- backendStreamRecvResult{event: event, err: recvErr}:
			case <-r.Context().Done():
			}
		}()
	}
	startRecv()

	keepaliveTicker := time.NewTicker(3 * time.Second)
	defer keepaliveTicker.Stop()
	keepaliveC := keepaliveTicker.C
	keepaliveActive := true
	stopKeepalive := func() {
		if keepaliveActive {
			keepaliveTicker.Stop()
			keepaliveActive = false
			keepaliveC = nil
		}
	}
	writeKeepalive := func() error {
		commit()
		return writeBackendSSEComment(w, flusher, &headersWritten)
	}

	for {
		select {
		case <-r.Context().Done():
			stopKeepalive()
			finish(true, r.Context().Err())
			closeBackendEventStream(stream)
			return
		case <-keepaliveC:
			if !sawContent {
				if err := writeKeepalive(); err != nil {
					stopKeepalive()
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
			} else {
				stopKeepalive()
			}
		case result := <-recvCh:
			event, recvErr := result.event, result.err
			if recvErr != nil {
				if r.Context().Err() != nil {
					stopKeepalive()
					finish(true, r.Context().Err())
					closeBackendEventStream(stream)
					return
				}
				providerErr := streamProviderError(recvErr)
				if isProviderSaturationError(providerErr) {
					p.recordSaturationDelay(prov, providerErr.RetryAfter)
				}
				if !sawContent && !headersWritten {
					if ok, failoverErr := p.tryBackendStreamFailover(w, &prov, &model, &inv, requestedModel, sessionID, ship, &effectiveLimit, &retries, &stream, startTime, providerErr, openStream); ok {
						preContent = nil
						usage = nil
						started = StreamStarted{Model: model}
						choiceStarted = make(map[int]bool)
						startRecv()
						continue
					} else if failoverErr != nil {
						providerErr = streamProviderError(failoverErr)
						if isProviderSaturationError(providerErr) {
							p.recordSaturationDelay(prov, providerErr.RetryAfter)
						}
					}
				}
				stopKeepalive()
				if !sawContent {
					if !holdBackendSaturation(w, r, stream, prov, &headersWritten, flusher, providerErr) {
						failure := r.Context().Err()
						if failure == nil {
							failure = errors.New("SSE saturation hold interrupted")
						}
						finish(true, failure)
						closeBackendEventStream(stream)
						return
					}
					if err := flushPreContent(); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				if err := writeBackendStreamFailure(writeJSON, providerErr, StreamFrameMetadata{}); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if err := writeFrame(StreamFrameMetadata{}, []byte("[DONE]")); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				finish(true, recvErr)
				closeBackendEventStream(stream)
				return
			}

			switch typed := event.(type) {
			case StreamStarted:
				started = typed
				if !sawContent {
					preContent = append(preContent, typed)
				}
				startRecv()
			case StreamNotice:
				if sawContent {
					if err := writeBackendStreamNotice(writeJSON, typed); err != nil {
						stopKeepalive()
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				} else {
					preContent = append(preContent, typed)
				}
				startRecv()
			case StreamUsageUpdate:
				usage = backendUsage(typed.Usage)
				if sawContent {
					if err := writeBackendStreamUsage(writeJSON, started, model, typed); err != nil {
						stopKeepalive()
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
					usageSent = true
				} else {
					preContent = append(preContent, typed)
				}
				startRecv()
			case StreamContentDelta:
				stopKeepalive()
				p.clearSaturation(prov.ID)
				if !sawContent {
					sawContent = true
					if err := flushPreContent(); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				includeRole := !choiceStarted[typed.Index]
				choiceStarted[typed.Index] = true
				if err := writeBackendStreamContent(writeJSON, started, model, typed, includeRole); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				startRecv()
			case StreamToolCallDelta:
				stopKeepalive()
				p.clearSaturation(prov.ID)
				if !sawContent {
					sawContent = true
					if err := flushPreContent(); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				includeRole := !choiceStarted[typed.ChoiceIndex]
				choiceStarted[typed.ChoiceIndex] = true
				if err := writeBackendStreamToolCall(writeJSON, started, model, typed, includeRole); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				startRecv()
			case StreamFailed:
				if isProviderSaturationError(typed.Error) {
					p.recordSaturationDelay(prov, typed.Error.RetryAfter)
				}
				if !sawContent && !headersWritten {
					if ok, failoverErr := p.tryBackendStreamFailover(w, &prov, &model, &inv, requestedModel, sessionID, ship, &effectiveLimit, &retries, &stream, startTime, typed.Error, openStream); ok {
						preContent = nil
						usage = nil
						started = StreamStarted{Model: model}
						choiceStarted = make(map[int]bool)
						startRecv()
						continue
					} else if failoverErr != nil {
						typed.Error = streamProviderError(failoverErr)
						if isProviderSaturationError(typed.Error) {
							p.recordSaturationDelay(prov, typed.Error.RetryAfter)
						}
					}
				}
				stopKeepalive()
				if !sawContent {
					if !holdBackendSaturation(w, r, stream, prov, &headersWritten, flusher, typed.Error) {
						failure := r.Context().Err()
						if failure == nil {
							failure = errors.New("SSE saturation hold interrupted")
						}
						finish(true, failure)
						closeBackendEventStream(stream)
						return
					}
					if err := flushPreContent(); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				if err := writeBackendStreamFailure(writeJSON, typed.Error, typed.Frame); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if err := writeFrame(StreamFrameMetadata{}, []byte("[DONE]")); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				finish(true, typed.Error)
				closeBackendEventStream(stream)
				return
			case StreamCompleted:
				stopKeepalive()
				p.clearSaturation(prov.ID)
				if usage == nil {
					usage = backendUsage(typed.Usage)
				}
				if err := flushPreContent(); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if usageSent {
					typed.Usage = TokenUsage{}
				}
				completionFrame := typed.Frame
				typed.Frame = StreamFrameMetadata{}
				if err := writeBackendStreamCompleted(writeJSON, started, model, typed, choiceStarted); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if err := writeFrame(completionFrame, []byte("[DONE]")); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				finish(false, nil)
				closeBackendEventStream(stream)
				return
			default:
				startRecv()
			}
		}
	}

}

func closeBackendEventStream(stream EventStream) {
	if stream != nil {
		_ = stream.Close()
	}
}

func streamProviderError(err error) ProviderError {
	if providerErr, ok := IsProviderError(err); ok {
		return providerErr
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ProviderError{Kind: ProviderErrorTimeout, Message: err.Error(), Retryable: true, Cause: err}
	case errors.Is(err, context.Canceled):
		return ProviderError{Kind: ProviderErrorUnavailable, Message: err.Error(), Retryable: true, Cause: err}
	default:
		return ProviderError{Kind: ProviderErrorUnavailable, Message: err.Error(), Retryable: true, Cause: err}
	}
}

func (p *Proxy) tryBackendStreamFailover(w http.ResponseWriter, currentProvider **Provider, model *string, inv *Invocation, requestedModel, sessionID, ship string, effectiveLimit *int, retries *atomic.Int64, stream *EventStream, startTime time.Time, providerErr ProviderError, openStream func() error) (bool, error) {
	strategy := p.getStrategyForModel(requestedModel)
	if strategy == nil || !(providerErr.Retryable || providerErr.Kind == ProviderErrorServerError || providerErr.Kind == ProviderErrorNotFound || providerErr.Kind == ProviderErrorBackendFault || upstreamFaultText(providerErr.Message) || retryableErrorText(providerErr.Message)) {
		return false, nil
	}
	p.checkCircuitBreaker(strategy, *model)
	strategy.mu.Lock()
	if breaker := strategy.CircuitBreakers[*model]; breaker != nil {
		breaker.mu.Lock()
		breaker.State = CircuitBreakerOpen
		breaker.LastStateChange = time.Now()
		breaker.mu.Unlock()
	}
	strategy.mu.Unlock()

	nextModel, nextProvider, routeErr := p.routeStrategyModel(strategy, sessionID, requestedModel)
	if routeErr != nil || nextProvider == nil || nextModel == *model {
		return false, nil
	}
	p.recordStrategyMetrics(strategy, *model, time.Since(startTime), 0, providerErr)
	p.checkCircuitBreaker(strategy, *model)
	p.tracker.record(ship, (*currentProvider).ID, requestedModel, nil, int(retries.Load()), true)
	if *stream != nil {
		_ = (*stream).Close()
	}
	*currentProvider = nextProvider
	*model = nextModel
	inv.Model = nextModel
	*effectiveLimit = p.strategyModelContextLimit(strategy, nextModel)
	if *effectiveLimit > 0 {
		w.Header().Set("X-Context-Limit", strconv.Itoa(*effectiveLimit))
	} else {
		w.Header().Del("X-Context-Limit")
	}
	retries.Store(0)
	if err := openStream(); err != nil {
		return false, err
	}
	return true, nil
}

func backendUsage(value TokenUsage) *Usage {
	if value.InputTokens == 0 && value.OutputTokens == 0 && value.TotalTokens == 0 && len(value.Extensions) == 0 {
		return nil
	}
	return &Usage{PromptTokens: value.InputTokens, CompletionTokens: value.OutputTokens}
}

func holdBackendSaturation(w http.ResponseWriter, r *http.Request, stream EventStream, prov *Provider, headersWritten *bool, flusher http.Flusher, providerErr ProviderError) bool {
	if !isProviderSaturationError(providerErr) {
		return true
	}
	hold := time.Duration(prov.HoldTimeoutMS) * time.Millisecond
	if hold <= 0 {
		return true
	}
	timer := time.NewTimer(hold)
	defer timer.Stop()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return false
		case <-timer.C:
			return true
		case <-ticker.C:
			if aware, ok := stream.(CommitAwareEventStream); ok {
				aware.Commit()
			}
			if !*headersWritten {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("X-Accel-Buffering", "no")
				w.Header().Del("Content-Length")
				w.WriteHeader(http.StatusOK)
				*headersWritten = true
			}
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return false
			}
			flushBackendResponse(w, flusher)
		}
	}
}

