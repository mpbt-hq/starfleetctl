// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"net/http"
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

	response := newBackendStreamResponse(w, &stream)

	finish := func(failed bool, failure error) {
		p.tracker.record(ship, prov.ID, requestedModel, response.usage, int(retries.Load()), failed)
		if strat := p.getStrategyForModel(requestedModel); strat != nil {
			tokens := 0
			if response.usage != nil {
				tokens = int(response.usage.PromptTokens + response.usage.CompletionTokens)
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
		response.commit()
		return writeBackendSSEComment(w, response.flusher, &response.headersWritten)
	}

	for {
		select {
		case <-r.Context().Done():
			stopKeepalive()
			finish(true, r.Context().Err())
			closeBackendEventStream(stream)
			return
		case <-keepaliveC:
			if !response.sawContent {
				if err := response.writeKeepalive(); err != nil {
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
				if !response.sawContent && !response.headersWritten {
					if ok, failoverErr := p.tryBackendStreamFailover(w, &prov, &model, &inv, requestedModel, sessionID, ship, &effectiveLimit, &retries, &stream, startTime, providerErr, openStream); ok {
						response.preContent = nil
						response.usage = nil
						response.started = StreamStarted{Model: model}
						response.choiceStarted = make(map[int]bool)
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
				if !response.sawContent {
					if !holdBackendSaturation(w, r, stream, prov, &response.headersWritten, response.flusher, providerErr) {
						failure := r.Context().Err()
						if failure == nil {
							failure = errors.New("SSE saturation hold interrupted")
						}
						finish(true, failure)
						closeBackendEventStream(stream)
						return
					}
					if err := response.flushPreContent(model); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				if err := writeBackendStreamFailure(response.writeJSON, providerErr, StreamFrameMetadata{}); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if err := response.writeFrame(StreamFrameMetadata{}, []byte("[DONE]")); err != nil {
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
				response.started = typed
				if !response.sawContent {
					response.preContent = append(response.preContent, typed)
				}
				startRecv()
			case StreamNotice:
				if response.sawContent {
					if err := writeBackendStreamNotice(response.writeJSON, typed); err != nil {
						stopKeepalive()
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				} else {
					response.preContent = append(response.preContent, typed)
				}
				startRecv()
			case StreamUsageUpdate:
				response.usage = backendUsage(typed.Usage)
				if response.sawContent {
					if err := writeBackendStreamUsage(response.writeJSON, response.started, model, typed); err != nil {
						stopKeepalive()
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
					response.usageSent = true
				} else {
					response.preContent = append(response.preContent, typed)
				}
				startRecv()
			case StreamContentDelta:
				stopKeepalive()
				p.clearSaturation(prov.ID)
				if !response.sawContent {
					response.sawContent = true
					if err := response.flushPreContent(model); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				includeRole := !response.choiceStarted[typed.Index]
				response.choiceStarted[typed.Index] = true
				if err := writeBackendStreamContent(response.writeJSON, response.started, model, typed, includeRole); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				startRecv()
			case StreamToolCallDelta:
				stopKeepalive()
				p.clearSaturation(prov.ID)
				if !response.sawContent {
					response.sawContent = true
					if err := response.flushPreContent(model); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				includeRole := !response.choiceStarted[typed.ChoiceIndex]
				response.choiceStarted[typed.ChoiceIndex] = true
				if err := writeBackendStreamToolCall(response.writeJSON, response.started, model, typed, includeRole); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				startRecv()
			case StreamFailed:
				if isProviderSaturationError(typed.Error) {
					p.recordSaturationDelay(prov, typed.Error.RetryAfter)
				}
				if !response.sawContent && !response.headersWritten {
					if ok, failoverErr := p.tryBackendStreamFailover(w, &prov, &model, &inv, requestedModel, sessionID, ship, &effectiveLimit, &retries, &stream, startTime, typed.Error, openStream); ok {
						response.preContent = nil
						response.usage = nil
						response.started = StreamStarted{Model: model}
						response.choiceStarted = make(map[int]bool)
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
				if !response.sawContent {
					if !holdBackendSaturation(w, r, stream, prov, &response.headersWritten, response.flusher, typed.Error) {
						failure := r.Context().Err()
						if failure == nil {
							failure = errors.New("SSE saturation hold interrupted")
						}
						finish(true, failure)
						closeBackendEventStream(stream)
						return
					}
					if err := response.flushPreContent(model); err != nil {
						finish(true, err)
						closeBackendEventStream(stream)
						return
					}
				}
				if err := writeBackendStreamFailure(response.writeJSON, typed.Error, typed.Frame); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if err := response.writeFrame(StreamFrameMetadata{}, []byte("[DONE]")); err != nil {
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
				if response.usage == nil {
					response.usage = backendUsage(typed.Usage)
				}
				if err := response.flushPreContent(model); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if response.usageSent {
					typed.Usage = TokenUsage{}
				}
				completionFrame := typed.Frame
				typed.Frame = StreamFrameMetadata{}
				if err := writeBackendStreamCompleted(response.writeJSON, response.started, model, typed, response.choiceStarted); err != nil {
					finish(true, err)
					closeBackendEventStream(stream)
					return
				}
				if err := response.writeFrame(completionFrame, []byte("[DONE]")); err != nil {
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

func backendUsage(value TokenUsage) *Usage {
	if value.InputTokens == 0 && value.OutputTokens == 0 && value.TotalTokens == 0 && len(value.Extensions) == 0 {
		return nil
	}
	return &Usage{PromptTokens: value.InputTokens, CompletionTokens: value.OutputTokens}
}
