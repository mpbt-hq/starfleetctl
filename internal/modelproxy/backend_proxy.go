// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// forwardChatUnary executes non-streaming requests through the normalized
// Backend boundary. Strategy and retry policy are supplied to the transport-
// independent unary execution engine.
func (p *Proxy) forwardChatUnary(w http.ResponseWriter, r *http.Request, prov *Provider, model string, body []byte, ship, requestedModel string, effectiveLimit int, sessionID string) {
	inv, streaming, err := decodeOpenAIChatRequest(body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if streaming {
		p.forwardChatStreamBackend(w, r, prov, model, body, ship, requestedModel, effectiveLimit, sessionID)
		return
	}
	backend, backendErr := p.backendForProvider(prov)
	if backendErr != nil {
		p.tracker.record(ship, prov.ID, requestedModel, nil, 0, true)
		writeProviderError(w, streamProviderError(backendErr))
		return
	}
	inv.Model = model
	inv.ReplaySafe = true
	inv.Metadata = openAIInvocationMetadata(r, sessionID)

	strat := p.getStrategyForModel(requestedModel)
	attempts := prov.MaxRetries + 1
	if strat != nil && attempts < 2 {
		attempts = 2
	}
	startTime := time.Now()
	result := executeUnaryBackend(r.Context(), inv, unaryExecutionTarget{
		provider: prov, backend: backend, model: model, contextLimit: effectiveLimit,
	}, attempts, p.newUnaryProxyExecutionPolicy(strat, sessionID, requestedModel, ship))

	target := result.target
	if result.targetChanged {
		if target.contextLimit > 0 {
			w.Header().Set("X-Context-Limit", strconv.Itoa(target.contextLimit))
		} else {
			w.Header().Del("X-Context-Limit")
		}
	}
	switch result.stage {
	case unaryExecutionStageBeforeAttempt:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		writeErr(w, http.StatusServiceUnavailable, result.err.Error())
		return
	case unaryExecutionStageRequestCanceled:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		return
	case unaryExecutionStageRetryWait:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		writeErr(w, http.StatusServiceUnavailable, result.err.Error())
		return
	case unaryExecutionStageTargetError:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		if strat != nil {
			p.recordStrategyMetrics(strat, target.model, time.Since(startTime), 0, result.err)
			p.checkCircuitBreaker(strat, target.model)
		}
		writeProviderError(w, result.providerErr)
		return
	case unaryExecutionStageProviderError:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		if strat != nil {
			p.recordStrategyMetrics(strat, target.model, time.Since(startTime), 0, result.err)
			p.checkCircuitBreaker(strat, target.model)
		}
		writeProviderError(w, result.providerErr)
		return
	case unaryExecutionStageRetryBudgetExhausted:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		if strat != nil {
			p.recordStrategyMetrics(strat, target.model, time.Since(startTime), 0, fmt.Errorf("retry budget exhausted"))
			p.checkCircuitBreaker(strat, target.model)
		}
		writeErr(w, http.StatusBadGateway, fmt.Sprintf("upstream %s: retry budget exhausted", target.provider.ID))
		return
	case unaryExecutionStageSuccess:
		responseBody, encodeErr := encodeOpenAIChatResponse(result.response)
		if encodeErr != nil {
			p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
			writeErr(w, http.StatusBadGateway, "encode backend response: "+encodeErr.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(responseBody)
		usage := &Usage{PromptTokens: result.response.Usage.InputTokens, CompletionTokens: result.response.Usage.OutputTokens}
		p.tracker.record(ship, target.provider.ID, requestedModel, usage, result.retries, false)
		if strat != nil {
			tokens := result.response.Usage.TotalTokens
			if tokens == 0 {
				tokens = result.response.Usage.InputTokens + result.response.Usage.OutputTokens
			}
			p.recordStrategyMetrics(strat, target.model, time.Since(startTime), int(tokens), nil)
			p.checkCircuitBreaker(strat, target.model)
		}
		return
	default:
		p.tracker.record(ship, target.provider.ID, requestedModel, nil, result.retries, true)
		writeErr(w, http.StatusBadGateway, "unhandled unary backend execution result")
		return
	}
}

