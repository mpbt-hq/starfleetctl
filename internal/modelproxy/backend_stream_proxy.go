// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type backendStreamResult struct {
	usage           *Usage
	failed          bool
	committed       bool
	buffered        []StreamEvent
	started         StreamStarted
	roleSent        bool
	precommitFailure *ProviderError
	localErr        error
}

type backendStreamRead struct {
	event StreamEvent
	err   error
}

func (p *Proxy) forwardChatStream(w http.ResponseWriter, r *http.Request, prov *Provider, model string, body []byte, ship, requestedModel string, effectiveLimit int, sessionID string) {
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
	retries := 0
	attemptBudget := prov.MaxRetries + 1
	if p.getStrategyForModel(requestedModel) != nil && attemptBudget < 2 {
		attemptBudget = 2
	}
	sameProviderAttempt := 1

	for {
		if !p.waitForSaturationGate(r.Context(), prov.ID) {
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf("provider %s saturated, request cancelled", prov.ID))
			return
		}
		backend := p.backends[prov.ID]
		if backend == nil {
			p.forwardChat(w, r, prov, model, body, true, ship, requestedModel, effectiveLimit, sessionID)
			return
		}

		attempts := attemptBudget - sameProviderAttempt + 1
		if attempts < 1 {
			attempts = 1
		}
		if p.getStrategyForModel(requestedModel) != nil {
			// Strategy routes must expose pre-content failures to the proxy so
			// it can switch models before retrying the same provider.
			attempts = 1
		}
		policy := RetryPolicy{
			MaxAttempts: attempts,
			BaseDelay: time.Duration(prov.RetryDelayMS) * time.Millisecond,
			MaxDelay: 30 * time.Second,
			MaxBufferedEvents: 64,
			OnRetry: func(_ int, providerErr ProviderError) {
				retries++
				sameProviderAttempt++
				if providerErr.Kind == ProviderErrorRateLimited {
					p.recordSaturationDelay(prov, providerErr.RetryAfter)
				}
			},
		}
		retryingBackend := WrapBackend(backend, RetryMiddleware(policy))
		stream, streamErr := retryingBackend.Stream(r.Context(), inv)
		if streamErr != nil {
			if r.Context().Err() != nil {
				p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
				return
			}
			providerErr := normalizeBackendStreamError(streamErr)
			strat := p.getStrategyForModel(requestedModel)
			metricsRecorded := false
			if strat != nil && shouldRerouteStreamError(providerErr) {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, streamErr)
				p.checkCircuitBreaker(strat, model)
				metricsRecorded = true
				if nextModel, nextProvider, ok := p.rerouteStreamStrategy(strat, model, sessionID, requestedModel, ship, prov); ok {
					p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
					model, prov = nextModel, nextProvider
					inv.Model = model
					effectiveLimit = p.strategyModelContextLimit(strat, model)
					setContextLimitHeader(w, effectiveLimit)
					attemptBudget = prov.MaxRetries + 1
					if attemptBudget < 2 {
						attemptBudget = 2
					}
					sameProviderAttempt = 1
					retries = 0
					continue
				}
			}
			status := providerHTTPStatus(providerErr)
			if attemptBudget == 1 && (status == http.StatusNotFound || upstreamFaultText(providerErr.Message)) {
				attemptBudget = 2
			}
			if sameProviderAttempt < attemptBudget && shouldRetryStreamSetupError(providerErr) {
				if providerErr.Kind == ProviderErrorRateLimited {
					p.recordSaturationDelay(prov, providerErr.RetryAfter)
				} else if err := waitRetry(r.Context(), streamRetryDelay(prov, providerErr)); err != nil {
					p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
					writeErr(w, http.StatusServiceUnavailable, err.Error())
					return
				}
				sameProviderAttempt++
				retries++
				continue
			}
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			if strat != nil && !metricsRecorded {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, streamErr)
				p.checkCircuitBreaker(strat, model)
			}
			writeProviderError(w, providerErr)
			return
		}

		result := p.pipeBackendEventStream(w, r, stream)
		metricsRecorded := false
		if result.precommitFailure != nil {
			providerErr := *result.precommitFailure
			strat := p.getStrategyForModel(requestedModel)
			if strat != nil && isStreamInterruption(providerErr) {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), usageTokenCount(result.usage), providerErr)
				p.checkCircuitBreaker(strat, model)
				metricsRecorded = true
				if nextModel, nextProvider, ok := p.rerouteStreamStrategy(strat, model, sessionID, requestedModel, ship, prov); ok {
					p.tracker.record(ship, prov.ID, requestedModel, result.usage, retries, true)
					model, prov = nextModel, nextProvider
					inv.Model = model
					effectiveLimit = p.strategyModelContextLimit(strat, model)
					setContextLimitHeader(w, effectiveLimit)
					attemptBudget = prov.MaxRetries + 1
					if attemptBudget < 2 {
						attemptBudget = 2
					}
					sameProviderAttempt = 1
					retries = 0
					continue
				}
			}
			if attemptBudget == 1 && retryableStreamEventError(providerErr) {
				attemptBudget = 2
			}
			if sameProviderAttempt < attemptBudget && retryableStreamEventError(providerErr) {
				if providerErr.Kind == ProviderErrorRateLimited {
					p.recordSaturationDelay(prov, providerErr.RetryAfter)
				} else if err := waitRetry(r.Context(), streamRetryDelay(prov, providerErr)); err != nil {
					p.tracker.record(ship, prov.ID, requestedModel, result.usage, retries, true)
					writeErr(w, http.StatusServiceUnavailable, err.Error())
					return
				}
				sameProviderAttempt++
				retries++
				continue
			}
			writeBackendStreamFailure(w, result, providerErr)
			result.failed = true
		} else if result.localErr != nil {
			if errors.Is(result.localErr, context.Canceled) && r.Context().Err() != nil {
				p.tracker.record(ship, prov.ID, requestedModel, result.usage, retries, true)
				return
			}
			if !result.committed {
				writeErr(w, http.StatusBadGateway, "upstream stream: "+result.localErr.Error())
			} else {
				writeBackendStreamFailure(w, result, ProviderError{
					Kind: ProviderErrorUnavailable, Message: "model-proxy: stream consumption failed",
					Cause: result.localErr,
				})
			}
			result.failed = true
		}

		p.tracker.record(ship, prov.ID, requestedModel, result.usage, retries, result.failed)
		if strat := p.getStrategyForModel(requestedModel); strat != nil && !metricsRecorded {
			p.recordStrategyMetrics(strat, model, time.Since(startTime), usageTokenCount(result.usage), streamResultError(result))
			if result.failed {
				p.checkCircuitBreaker(strat, model)
			}
		}
		if !result.failed {
			p.clearSaturation(prov.ID)
		}
		return
	}
}

func normalizeBackendStreamError(err error) ProviderError {
	if providerErr, ok := IsProviderError(err); ok {
		return providerErr
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ProviderError{Kind: ProviderErrorTimeout, Message: err.Error(), Retryable: true, Cause: err}
	case errors.Is(err, context.Canceled):
		return ProviderError{Kind: ProviderErrorUnavailable, Message: err.Error(), Retryable: true, Cause: err}
	default:
		return ProviderError{Kind: ProviderErrorInternal, Message: err.Error(), Cause: err}
	}
}

func shouldRetryStreamSetupError(providerErr ProviderError) bool {
	status := providerHTTPStatus(providerErr)
	return providerErr.Retryable || providerErr.Kind == ProviderErrorRateLimited ||
		status == http.StatusNotFound || (status >= 500 && status < 600) ||
		upstreamFaultText(providerErr.Message)
}

func retryableStreamEventError(providerErr ProviderError) bool {
	return providerErr.Retryable || providerErr.Kind == ProviderErrorRateLimited ||
		retryableErrorText(providerErr.Message) || upstreamFaultText(providerErr.Message)
}

func isStreamInterruption(providerErr ProviderError) bool {
	if providerErr.Metadata["code"] == "stream_interrupted" {
		return true
	}
	message := strings.ToLower(providerErr.Message)
	return strings.Contains(message, "stream ended before [done]") ||
		strings.Contains(message, "read provider stream")
}

func streamRetryDelay(prov *Provider, providerErr ProviderError) time.Duration {
	if providerErr.RetryAfter > 0 {
		return providerErr.RetryAfter
	}
	return time.Duration(prov.RetryDelayMS) * time.Millisecond
}

func shouldRerouteStreamError(providerErr ProviderError) bool {
	status := providerHTTPStatus(providerErr)
	return providerErr.Kind == ProviderErrorRateLimited ||
		(status >= 500 && status < 600) ||
		status == http.StatusNotFound ||
		upstreamFaultText(providerErr.Message)
}

func (p *Proxy) rerouteStreamStrategy(strat *StrategyState, failedModel, sessionID, requestedModel, ship string, failedProvider *Provider) (string, *Provider, bool) {
	strat.mu.Lock()
	breaker := strat.CircuitBreakers[failedModel]
	oldState := CircuitBreakerClosed
	oldStateChange := time.Time{}
	if breaker != nil {
		breaker.mu.Lock()
		oldState = breaker.State
		oldStateChange = breaker.LastStateChange
		breaker.State = CircuitBreakerOpen
		breaker.LastStateChange = time.Now()
		breaker.mu.Unlock()
	}
	strat.mu.Unlock()

	model, provider, err := p.routeStrategyModel(strat, sessionID, requestedModel)
	if err != nil || provider == nil || model == failedModel {
		if breaker != nil {
			breaker.mu.Lock()
			breaker.State = oldState
			breaker.LastStateChange = oldStateChange
			breaker.mu.Unlock()
		}
		p.logf("%s/%s: no alternative model available in strategy %s", ship, failedProvider.ID, strat.Name)
		return "", nil, false
	}
	p.logf("%s/%s: switched to model %s (provider %s) for streaming retry", ship, failedProvider.ID, model, provider.ID)
	return model, provider, true
}

func setContextLimitHeader(w http.ResponseWriter, limit int) {
	if limit > 0 {
		w.Header().Set("X-Context-Limit", strconv.Itoa(limit))
	} else {
		w.Header().Del("X-Context-Limit")
	}
}

func usageTokenCount(usage *Usage) int {
	if usage == nil {
		return 0
	}
	return int(usage.PromptTokens + usage.CompletionTokens)
}

func streamResultError(result backendStreamResult) error {
	if result.precommitFailure != nil {
		return *result.precommitFailure
	}
	if result.localErr != nil {
		return result.localErr
	}
	if result.failed {
		return fmt.Errorf("provider stream failed")
	}
	return nil
}

func (p *Proxy) pipeBackendEventStream(w http.ResponseWriter, r *http.Request, stream EventStream) backendStreamResult {
	result := backendStreamResult{}
	defer stream.Close()

	committer, _ := stream.(CommitAwareEventStream)
	controller := http.NewResponseController(w)
	committed := false
	commit := func() {
		if committed {
			return
		}
		if committer != nil {
			committer.Commit()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		committed = true
		result.committed = true
	}
	writeFrame := func(frame StreamFrameMetadata, payload string) error {
		commit()
		if err := writeBackendSSEFrame(w, frame, payload); err != nil {
			return err
		}
		_ = controller.Flush()
		return nil
	}
	flushBuffered := func() error {
		for _, event := range result.buffered {
			if err := writeBackendStreamEvent(writeFrame, event, &result.started, &result.roleSent, &result.usage); err != nil {
				return err
			}
		}
		result.buffered = nil
		return nil
	}

	reads := make(chan backendStreamRead, 1)
	done := make(chan struct{})
	go func() {
		defer close(reads)
		for {
			event, err := stream.Recv()
			select {
			case reads <- backendStreamRead{event: event, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer close(done)

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	terminal := false
	for !terminal {
		select {
		case <-r.Context().Done():
			result.failed = true
			result.localErr = r.Context().Err()
			return result
		case <-ticker.C:
			commit()
			if err := flushBuffered(); err != nil {
				result.failed = true
				result.localErr = err
				return result
			}
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				result.failed = true
				result.localErr = err
				return result
			}
			_ = controller.Flush()
		case read, ok := <-reads:
			if !ok {
				if !committed {
					providerErr := ProviderError{Kind: ProviderErrorUnavailable, Message: "model-proxy: stream ended before completion", Retryable: true, Cause: io.EOF, Metadata: map[string]string{"code": "stream_interrupted"}}
					result.precommitFailure = &providerErr
					return result
				}
				if err := writeBackendStreamFailure(w, result, ProviderError{
					Kind: ProviderErrorUnavailable, Message: "model-proxy: stream interrupted before completion", Metadata: map[string]string{"code": "stream_interrupted"},
				}); err != nil {
					result.localErr = err
				}
				result.failed = true
				return result
			}
			if read.err != nil {
				if errors.Is(read.err, io.EOF) {
					if !committed {
						providerErr := ProviderError{Kind: ProviderErrorUnavailable, Message: "model-proxy: stream ended before completion", Retryable: true, Cause: io.EOF, Metadata: map[string]string{"code": "stream_interrupted"}}
						result.precommitFailure = &providerErr
						return result
					}
					if err := writeBackendStreamFailure(w, result, ProviderError{
						Kind: ProviderErrorUnavailable, Message: "model-proxy: stream interrupted before completion", Metadata: map[string]string{"code": "stream_interrupted"},
					}); err != nil {
						result.localErr = err
					}
					result.failed = true
					return result
				}
				result.localErr = read.err
				result.failed = true
				return result
			}

			switch event := read.event.(type) {
			case StreamStarted, StreamNotice, StreamUsageUpdate:
				if !committed {
					if len(result.buffered) >= 64 {
						commit()
						if err := flushBuffered(); err != nil {
							result.failed = true
							result.localErr = err
							return result
						}
					} else {
						result.buffered = append(result.buffered, read.event)
						continue
					}
				}
			case StreamFailed:
				if !committed {
					providerErr := event.Error
					result.precommitFailure = &providerErr
					return result
				}
				if err := flushBuffered(); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
				if err := writeBackendStreamEvent(writeFrame, event, &result.started, &result.roleSent, &result.usage); err != nil {
					result.localErr = err
				}
				if err := writeFrame(event.Frame, "[DONE]"); err != nil && result.localErr == nil {
					result.localErr = err
				}
				result.failed = true
				return result
			case StreamCompleted:
				commit()
				if err := flushBuffered(); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
				if err := writeBackendStreamEvent(writeFrame, event, &result.started, &result.roleSent, &result.usage); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
				if err := writeFrame(event.Frame, "[DONE]"); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
				terminal = true
				result.failed = false
			case StreamContentDelta, StreamToolCallDelta:
				commit()
				if err := flushBuffered(); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
				if err := writeBackendStreamEvent(writeFrame, read.event, &result.started, &result.roleSent, &result.usage); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
			default:
				if !committed {
					result.buffered = append(result.buffered, read.event)
					continue
				}
				if err := writeBackendStreamEvent(writeFrame, read.event, &result.started, &result.roleSent, &result.usage); err != nil {
					result.localErr = err
					result.failed = true
					return result
				}
			}
		}
	}
	return result
}

func writeBackendStreamFailure(w http.ResponseWriter, result backendStreamResult, providerErr ProviderError) error {
	controller := http.NewResponseController(w)
	if !result.committed {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		result.committed = true
	}
	write := func(frame StreamFrameMetadata, payload string) error {
		if err := writeBackendSSEFrame(w, frame, payload); err != nil {
			return err
		}
		_ = controller.Flush()
		return nil
	}
	for _, event := range result.buffered {
		if err := writeBackendStreamEvent(write, event, &result.started, &result.roleSent, &result.usage); err != nil {
			return err
		}
	}
	if err := writeBackendStreamEvent(write, StreamFailed{Error: providerErr}, &result.started, &result.roleSent, &result.usage); err != nil {
		return err
	}
	return write(StreamFrameMetadata{}, "[DONE]")
}

func writeBackendStreamEvent(write func(StreamFrameMetadata, string) error, event StreamEvent, started *StreamStarted, roleSent *bool, usage **Usage) error {
	switch typed := event.(type) {
	case StreamStarted:
		*started = typed
		if *roleSent {
			return nil
		}
		*roleSent = true
		choice := map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}
		payload, err := marshalBackendStreamChunk(started, []any{choice}, nil, typed.Extensions)
		if err != nil {
			return err
		}
		return write(typed.Frame, string(payload))
	case StreamContentDelta:
		if !*roleSent {
			*roleSent = true
			role := map[string]any{"index": typed.Index, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}
			payload, err := marshalBackendStreamChunk(started, []any{role}, nil, nil)
			if err != nil {
				return err
			}
			if err := write(typed.Frame, string(payload)); err != nil {
				return err
			}
		}
		content, err := encodeOpenAIOutputContent([]ResponsePart{typed.Part})
		if err != nil {
			return err
		}
		if content == nil {
			return nil
		}
		delta := map[string]any{"content": content}
		choice := map[string]any{"index": typed.Index, "delta": delta, "finish_reason": nil}
		if typed.Logprobs != nil {
			choice["logprobs"] = typed.Logprobs
		}
		mergeOpenAIExtensionMap(choice, typed.Extensions)
		payload, err := marshalBackendStreamChunk(started, []any{choice}, nil, typed.Extensions)
		if err != nil {
			return err
		}
		return write(typed.Frame, string(payload))
	case StreamToolCallDelta:
		if !*roleSent {
			*roleSent = true
			role := map[string]any{"index": typed.ChoiceIndex, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}
			payload, err := marshalBackendStreamChunk(started, []any{role}, nil, nil)
			if err != nil {
				return err
			}
			if err := write(typed.Frame, string(payload)); err != nil {
				return err
			}
		}
		function := map[string]any{}
		if typed.Name != "" {
			function["name"] = typed.Name
		}
		if typed.ArgumentsDelta != "" {
			function["arguments"] = typed.ArgumentsDelta
		}
		mergeOpenAIExtensionMap(function, typed.FunctionExtensions)
		toolCall := map[string]any{"index": typed.Index, "type": "function", "function": function}
		if typed.ID != "" {
			toolCall["id"] = typed.ID
		}
		choice := map[string]any{"index": typed.ChoiceIndex, "delta": map[string]any{"tool_calls": []any{toolCall}}, "finish_reason": nil}
		if typed.Logprobs != nil {
			choice["logprobs"] = typed.Logprobs
		}
		mergeOpenAIExtensionMap(choice, typed.Extensions)
		payload, err := marshalBackendStreamChunk(started, []any{choice}, nil, typed.Extensions)
		if err != nil {
			return err
		}
		return write(typed.Frame, string(payload))
	case StreamUsageUpdate:
		*usage = &Usage{PromptTokens: typed.Usage.InputTokens, CompletionTokens: typed.Usage.OutputTokens}
		payload, err := marshalBackendStreamChunk(started, []any{}, &typed.Usage, typed.Extensions)
		if err != nil {
			return err
		}
		return write(typed.Frame, string(payload))
	case StreamNotice:
		message := typed.Error.Message
		if message == "" {
			message = typed.Error.Error()
		}
		errorObject := map[string]any{"message": message, "type": string(typed.Error.Kind)}
		if code := typed.Error.Metadata["code"]; code != "" {
			errorObject["code"] = code
		}
		mergeOpenAIExtensionMap(errorObject, typed.Error.Extensions)
		payload, err := json.Marshal(map[string]any{"error": errorObject})
		if err != nil {
			return err
		}
		frame := typed.Frame
		if frame.Event == "" {
			frame.Event = "notice"
		}
		return write(frame, string(payload))
	case StreamFailed:
		message := typed.Error.Message
		if message == "" {
			message = typed.Error.Error()
		}
		errorObject := map[string]any{"message": message, "type": string(typed.Error.Kind)}
		if code := typed.Error.Metadata["code"]; code != "" {
			errorObject["code"] = code
		}
		mergeOpenAIExtensionMap(errorObject, typed.Error.Extensions)
		payload, err := json.Marshal(map[string]any{"error": errorObject})
		if err != nil {
			return err
		}
		return write(typed.Frame, string(payload))
	case StreamCompleted:
		choices := make([]any, 0, len(typed.Choices))
		for _, completed := range typed.Choices {
			choice := map[string]any{
				"index": completed.Index, "delta": map[string]any{},
				"finish_reason": completed.FinishReason,
			}
			if completed.Logprobs != nil {
				choice["logprobs"] = completed.Logprobs
			}
			mergeOpenAIExtensionMap(choice, completed.Extensions)
			choices = append(choices, choice)
		}
		if len(choices) == 0 && typed.FinishReason != "" {
			choices = append(choices, map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": typed.FinishReason})
		}
		var usageValue *TokenUsage
		if typed.Usage.InputTokens != 0 || typed.Usage.OutputTokens != 0 || typed.Usage.TotalTokens != 0 || len(typed.Usage.Extensions) > 0 {
			if *usage == nil ||
				(*usage).PromptTokens != typed.Usage.InputTokens ||
				(*usage).CompletionTokens != typed.Usage.OutputTokens {
				usageValue = &typed.Usage
			}
			*usage = &Usage{PromptTokens: typed.Usage.InputTokens, CompletionTokens: typed.Usage.OutputTokens}
		}
		payload, err := marshalBackendStreamChunk(started, choices, usageValue, typed.Extensions)
		if err != nil {
			return err
		}
		return write(typed.Frame, string(payload))
	}
	return nil
}

func marshalBackendStreamChunk(started *StreamStarted, choices []any, usage *TokenUsage, extensions ExtensionBag) ([]byte, error) {
	root := map[string]any{"object": "chat.completion.chunk", "choices": choices}
	if started != nil {
		if started.ID != "" {
			root["id"] = started.ID
		}
		if started.Model != "" {
			root["model"] = started.Model
		}
		if started.Created != 0 {
			root["created"] = started.Created
		}
		if started.Object != "" {
			root["object"] = started.Object
		}
		if started.SystemFingerprint != "" {
			root["system_fingerprint"] = started.SystemFingerprint
		}
		if started.ServiceTier != "" {
			root["service_tier"] = started.ServiceTier
		}
		mergeOpenAIExtensionMap(root, started.Extensions)
	}
	if usage != nil {
		wireUsage := map[string]any{
			"prompt_tokens": usage.InputTokens,
			"completion_tokens": usage.OutputTokens,
			"total_tokens": usage.TotalTokens,
		}
		mergeOpenAIExtensionMap(wireUsage, usage.Extensions)
		root["usage"] = wireUsage
	}
	mergeOpenAIExtensionMap(root, extensions)
	return json.Marshal(root)
}

func writeBackendSSEFrame(w http.ResponseWriter, frame StreamFrameMetadata, payload string) error {
	var builder strings.Builder
	if frame.Event != "" {
		builder.WriteString("event: ")
		builder.WriteString(sanitizeSSEField(frame.Event))
		builder.WriteByte('\n')
	}
	if frame.ID != "" {
		builder.WriteString("id: ")
		builder.WriteString(sanitizeSSEField(frame.ID))
		builder.WriteByte('\n')
	}
	if frame.Retry != "" {
		builder.WriteString("retry: ")
		builder.WriteString(sanitizeSSEField(frame.Retry))
		builder.WriteByte('\n')
	}
	for _, line := range strings.Split(payload, "\n") {
		builder.WriteString("data: ")
		builder.WriteString(line)
		builder.WriteByte('\n')
	}
	builder.WriteByte('\n')
	_, err := io.WriteString(w, builder.String())
	return err
}

func sanitizeSSEField(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r", ""), "\n", "")
}
