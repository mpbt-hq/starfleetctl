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
		backend := p.backends.Get(prov.ID)
		if backend == nil {
			return fmt.Errorf("provider %s has no backend adapter", prov.ID)
		}
		strategyAvailable := p.getStrategyForModel(requestedModel) != nil
		maxAttempts := prov.MaxRetries + 1
		if maxAttempts < 1 {
			maxAttempts = 1
		}
		singleAttemptBudget := maxAttempts == 1 && !strategyAvailable
		if maxAttempts < 2 && (strategyAvailable || singleAttemptBudget) {
			maxAttempts = 2
		}
		streamProvider := prov
		policy := RetryPolicy{
			MaxAttempts: maxAttempts,
			BaseDelay: time.Duration(prov.RetryDelayMS) * time.Millisecond,
			MaxDelay: 30 * time.Second,
			MaxBufferedEvents: 64,
			ShouldRetry: func(providerErr ProviderError) bool {
				if strategyAvailable && isBackendStreamInterruption(providerErr) {
					return false
				}
				if singleAttemptBudget {
					return isBackendStreamInterruption(providerErr) ||
						providerErr.Kind == ProviderErrorNotFound || providerErr.Kind == ProviderErrorBackendFault ||
						upstreamFaultText(providerErr.Message) || isDegradedFunctionError(providerErr.Message)
				}
				return providerErr.Retryable || providerErr.Kind == ProviderErrorNotFound || providerErr.Kind == ProviderErrorBackendFault || upstreamFaultText(providerErr.Message) || retryableErrorText(providerErr.Message) || isDegradedFunctionError(providerErr.Message)
			},
			OnRetry: func(_ int, providerErr ProviderError) {
				retries.Add(1)
				if isProviderSaturationError(providerErr) {
					p.recordSaturationDelay(streamProvider, providerErr.RetryAfter)
				}
			},
		}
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

func isBackendStreamInterruption(providerErr ProviderError) bool {
	message := strings.ToLower(providerErr.Message)
	for _, fragment := range []string{
		"stream ended before [done]", "read provider stream", "unexpected eof",
		"connection reset", "broken pipe", "stream interrupted", "eof",
	} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

func isDegradedFunctionError(message string) bool {
	return strings.Contains(strings.ToLower(message), "degraded function cannot be invoked")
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

func flushBackendResponse(w http.ResponseWriter, flusher http.Flusher) {
	if flusher != nil {
		flusher.Flush()
		return
	}
	_ = http.NewResponseController(w).Flush()
}

func writeBackendSSEComment(w http.ResponseWriter, flusher http.Flusher, headersWritten *bool) error {
	if !*headersWritten {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusOK)
		*headersWritten = true
	}
	if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
		return err
	}
	flushBackendResponse(w, flusher)
	return nil
}

func writeBackendSSEFrame(w http.ResponseWriter, flusher http.Flusher, headersWritten *bool, frame StreamFrameMetadata, payload []byte) error {
	if !*headersWritten {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusOK)
		*headersWritten = true
	}
	writeField := func(name, value string) error {
		value = strings.NewReplacer("\r", " ", "\n", " ").Replace(value)
		_, err := io.WriteString(w, name+": "+value+"\n")
		return err
	}
	if frame.Event != "" {
		if err := writeField("event", frame.Event); err != nil {
			return err
		}
	}
	if frame.ID != "" {
		if err := writeField("id", frame.ID); err != nil {
			return err
		}
	}
	if frame.Retry != "" {
		if _, err := strconv.Atoi(frame.Retry); err == nil {
			if err := writeField("retry", frame.Retry); err != nil {
				return err
			}
		}
	}
	if _, err := io.WriteString(w, "data: "+string(payload)+"\n\n"); err != nil {
		return err
	}
	flushBackendResponse(w, flusher)
	return nil
}

func backendStreamRoot(start StreamStarted, model string) map[string]any {
	object := start.Object
	if object == "" {
		object = "chat.completion.chunk"
	}
	root := map[string]any{"object": object}
	if start.ID != "" {
		root["id"] = start.ID
	}
	if start.Model != "" {
		root["model"] = start.Model
	} else if model != "" {
		root["model"] = model
	}
	if start.Created != 0 {
		root["created"] = start.Created
	}
	if start.SystemFingerprint != "" {
		root["system_fingerprint"] = start.SystemFingerprint
	}
	if start.ServiceTier != "" {
		root["service_tier"] = start.ServiceTier
	}
	mergeOpenAIExtensionMap(root, start.Extensions)
	return root
}

func writeBackendStreamStarted(writeJSON func(StreamFrameMetadata, any) error, event StreamStarted, model string) error {
	root := backendStreamRoot(event, model)
	choice := map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}
	root["choices"] = []any{choice}
	return writeJSON(event.Frame, root)
}

func writeBackendStreamContent(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamContentDelta, includeRole bool) error {
	if event.Part.Kind == PartToolCall && event.Part.ToolCall != nil {
		return writeBackendStreamToolCall(writeJSON, start, model, StreamToolCallDelta{
			Index: 0, ChoiceIndex: event.Index, ID: event.Part.ToolCall.ID,
			Name: event.Part.ToolCall.Name, ArgumentsDelta: event.Part.ToolCall.Arguments,
			FunctionExtensions: event.Part.ToolCall.FunctionExtensions,
			ToolCallExtensions: event.Part.ToolCall.Extensions,
			DeltaExtensions: event.DeltaExtensions, Logprobs: event.Logprobs,
			Extensions: event.Extensions, Frame: event.Frame,
		}, includeRole)
	}
	delta := make(map[string]any)
	if includeRole {
		delta["role"] = "assistant"
	}
	content, err := encodeOpenAIOutputContent([]ResponsePart{event.Part})
	if err != nil {
		return err
	}
	if content != nil {
		delta["content"] = content
	}
	mergeOpenAIExtensionMap(delta, event.DeltaExtensions)
	choice := map[string]any{"index": event.Index, "delta": delta, "finish_reason": nil}
	if event.Logprobs != nil {
		choice["logprobs"] = event.Logprobs
	}
	mergeOpenAIExtensionMap(choice, event.Extensions)
	root := backendStreamRoot(start, model)
	root["choices"] = []any{choice}
	return writeJSON(event.Frame, root)
}

func writeBackendStreamToolCall(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamToolCallDelta, includeRole bool) error {
	function := make(map[string]any)
	if event.Name != "" {
		function["name"] = event.Name
	}
	if event.ArgumentsDelta != "" {
		function["arguments"] = event.ArgumentsDelta
	}
	mergeOpenAIExtensionMap(function, event.FunctionExtensions)
	toolCall := map[string]any{"index": event.Index, "type": "function", "function": function}
	if event.ID != "" {
		toolCall["id"] = event.ID
	}
	mergeOpenAIExtensionMap(toolCall, event.ToolCallExtensions)
	delta := make(map[string]any)
	if includeRole {
		delta["role"] = "assistant"
	}
	delta["tool_calls"] = []any{toolCall}
	mergeOpenAIExtensionMap(delta, event.DeltaExtensions)
	choice := map[string]any{"index": event.ChoiceIndex, "delta": delta, "finish_reason": nil}
	mergeOpenAIExtensionMap(choice, event.Extensions)
	if event.Logprobs != nil {
		choice["logprobs"] = event.Logprobs
	}
	root := backendStreamRoot(start, model)
	root["choices"] = []any{choice}
	return writeJSON(event.Frame, root)
}

func writeBackendStreamUsage(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamUsageUpdate) error {
	root := backendStreamRoot(start, model)
	totalTokens := event.Usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = event.Usage.InputTokens + event.Usage.OutputTokens
	}
	usage := map[string]any{
		"prompt_tokens": event.Usage.InputTokens,
		"completion_tokens": event.Usage.OutputTokens,
		"total_tokens": totalTokens,
	}
	mergeOpenAIExtensionMap(usage, event.Usage.Extensions)
	mergeOpenAIExtensionMap(root, event.Extensions)
	root["choices"] = []any{}
	root["usage"] = usage
	return writeJSON(event.Frame, root)
}

func writeBackendStreamNotice(writeJSON func(StreamFrameMetadata, any) error, event StreamNotice) error {
	return writeJSON(event.Frame, map[string]any{"error": backendProviderErrorObject(event.Error)})
}

func writeBackendStreamFailure(writeJSON func(StreamFrameMetadata, any) error, providerErr ProviderError, frame StreamFrameMetadata) error {
	return writeJSON(frame, map[string]any{"error": backendProviderErrorObject(providerErr)})
}

func backendProviderErrorObject(providerErr ProviderError) map[string]any {
	if isBackendStreamInterruption(providerErr) && providerErr.Metadata["provider_code"] == "" {
		if providerErr.Metadata == nil {
			providerErr.Metadata = make(map[string]string)
		}
		providerErr.Metadata["provider_type"] = "server_error"
		providerErr.Metadata["provider_code"] = "stream_interrupted"
	}
	message := providerErr.Message
	if message == "" {
		message = providerErr.Error()
	}
	value := map[string]any{"message": message}
	if providerType := providerErr.Metadata["provider_type"]; providerType != "" {
		value["type"] = providerType
	}
	if providerCode := providerErr.Metadata["provider_code"]; providerCode != "" {
		value["code"] = providerCode
	}
	mergeOpenAIExtensionMap(value, providerErr.Extensions)
	return value
}

func writeBackendStreamCompleted(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamCompleted, choiceStarted map[int]bool) error {
	root := backendStreamRoot(start, model)
	if choiceStarted == nil {
		choiceStarted = make(map[int]bool)
	}
	choices := make([]any, 0, len(event.Choices))
	for _, completion := range event.Choices {
		delta := make(map[string]any)
		if !choiceStarted[completion.Index] {
			delta["role"] = "assistant"
			choiceStarted[completion.Index] = true
		}
		choice := map[string]any{"index": completion.Index, "delta": delta, "finish_reason": completion.FinishReason}
		if completion.Logprobs != nil {
			choice["logprobs"] = completion.Logprobs
		}
		mergeOpenAIExtensionMap(choice, completion.Extensions)
		choices = append(choices, choice)
	}
	if len(choices) == 0 {
		delta := make(map[string]any)
		if !choiceStarted[0] {
			delta["role"] = "assistant"
			choiceStarted[0] = true
		}
		choices = append(choices, map[string]any{"index": 0, "delta": delta, "finish_reason": event.FinishReason})
	}
	root["choices"] = choices
	if event.Usage.InputTokens != 0 || event.Usage.OutputTokens != 0 || event.Usage.TotalTokens != 0 || len(event.Usage.Extensions) > 0 {
		totalTokens := event.Usage.TotalTokens
		if totalTokens == 0 {
			totalTokens = event.Usage.InputTokens + event.Usage.OutputTokens
		}
		usage := map[string]any{
			"prompt_tokens": event.Usage.InputTokens,
			"completion_tokens": event.Usage.OutputTokens,
			"total_tokens": totalTokens,
		}
		mergeOpenAIExtensionMap(usage, event.Usage.Extensions)
		root["usage"] = usage
	}
	mergeOpenAIExtensionMap(root, event.Extensions)
	return writeJSON(event.Frame, root)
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

