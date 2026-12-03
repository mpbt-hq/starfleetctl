// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func newProviderBackend(prov *Provider) (Backend, error) {
	cfg := OpenAIBackendConfig{
		BaseURL: prov.BaseURL, APIKey: prov.APIKey,
		Client: newProviderHTTPClient(prov), UserAgent: prov.UserAgent,
	}
	if prov.Type == "opencode-zen" || strings.HasPrefix(prov.ID, "zen-") {
		backend, err := NewOpenCodeZenBackend(cfg)
		if err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("OpenCode Zen backend constructor returned nil")
		}
		return backend, nil
	}
	backend, err := NewOpenAIBackend(cfg)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		return nil, errors.New("OpenAI backend constructor returned nil")
	}
	return backend, nil
}

func (p *Proxy) backendForProvider(prov *Provider) (Backend, error) {
	if prov == nil {
		return nil, ProviderError{Kind: ProviderErrorInternal, Message: "provider is nil"}
	}
	if p.backends == nil {
		return nil, ProviderError{Kind: ProviderErrorInternal, Message: "provider backend registry is unavailable"}
	}
	backend := p.backends.Get(prov.ID)
	if backend != nil {
		return backend, nil
	}
	if err := p.backends.InitError(prov.ID); err != nil {
		return nil, ProviderError{
			Kind: ProviderErrorInternal, Message: fmt.Sprintf("provider %s backend initialization failed: %v", prov.ID, err), Cause: err,
		}
	}
	return nil, ProviderError{Kind: ProviderErrorInternal, Message: fmt.Sprintf("provider %s has no backend adapter", prov.ID)}
}

func newProviderHTTPClient(prov *Provider) *http.Client {
	responseHeaderTimeout := 30 * time.Second
	if prov.ResponseHeaderTimeout > 0 {
		responseHeaderTimeout = prov.ResponseHeaderTimeout
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout: 10 * time.Second, KeepAlive: 30 * time.Second,
	}).DialContext
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	transport.ExpectContinueTimeout = 1 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	transport.TLSHandshakeTimeout = 10 * time.Second
	return &http.Client{Transport: transport}
}

func isProviderSaturationError(providerErr ProviderError) bool {
	if providerErr.Kind == ProviderErrorRateLimited {
		return true
	}
	message := strings.ToLower(providerErr.Message)
	for _, fragment := range []string{
		"rate limit", "rate_limit", "too many requests", "resourceexhausted",
		"resource exhausted", "saturated", "saturation", "quota exceeded",
		"request limit", "overloaded",
	} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

// headerFrom reads a client header without exposing HTTP details to provider adapters.
func headerFrom(r *http.Request, key string) string {
	if r == nil {
		return ""
	}
	return r.Header.Get(key)
}

func openAIInvocationMetadata(r *http.Request, sessionID string) map[string]string {
	metadata := make(map[string]string)
	if userAgent := headerFrom(r, "User-Agent"); userAgent != "" {
		metadata[InvocationMetadataOpenCodeUserAgent] = userAgent
	}
	clientSessionID := headerFrom(r, "x-opencode-session-id")
	if clientSessionID == "" {
		clientSessionID = headerFrom(r, "x-opencode-session")
	}
	if clientSessionID == "" {
		clientSessionID = headerFrom(r, "X-Session-Id")
	}
	if clientSessionID == "" {
		clientSessionID = sessionID
	}
	if clientSessionID != "" {
		metadata[InvocationMetadataOpenCodeSessionID] = clientSessionID
		metadata[InvocationMetadataClientSessionID] = clientSessionID
	}
	if value := headerFrom(r, "x-opencode-client"); value != "" {
		metadata[InvocationMetadataOpenCodeClient] = value
	}
	if value := headerFrom(r, "x-opencode-project"); value != "" {
		metadata[InvocationMetadataOpenCodeProject] = value
	}
	if value := headerFrom(r, "x-opencode-request"); value != "" {
		metadata[InvocationMetadataOpenCodeRequest] = value
	}
	return metadata
}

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
	}, attempts, unaryExecutionPolicy{
		beforeAttempt: func(ctx context.Context, currentProvider *Provider) error {
			if !p.waitForSaturationGate(ctx, currentProvider.ID) {
				return fmt.Errorf("provider %s saturated, request cancelled", currentProvider.ID)
			}
			return nil
		},
		onSuccess: func(currentProvider *Provider) {
			p.clearSaturation(currentProvider.ID)
		},
		onFailure: func(target unaryExecutionTarget, providerErr ProviderError, attempt, maxAttempts int) unaryRetryDecision {
			isSaturation := isProviderSaturationError(providerErr)
			isServerError := providerErr.Kind == ProviderErrorServerError
			isUpstreamFault := providerErr.Kind == ProviderErrorBackendFault || upstreamFaultText(providerErr.Message)
			isNotFound := providerErr.Kind == ProviderErrorNotFound
			if (isUpstreamFault || isNotFound) && maxAttempts < 2 {
				maxAttempts = 2
				p.logf("%s/%s: provider error %s/upstream fault on attempt %d — extending budget to %d attempts", ship, target.provider.ID, providerErr.Kind, attempt, maxAttempts)
			}
			if attempt < maxAttempts && (providerErr.Retryable || isSaturation || isUpstreamFault || isNotFound) {
				if isSaturation {
					p.recordSaturationDelay(target.provider, providerErr.RetryAfter)
				}
				shouldReroute := strat != nil && (isSaturation || isServerError || isUpstreamFault || isNotFound)
				if shouldReroute {
					p.logf("%s/%s: provider failure on model %s — trying next model in strategy %s", ship, target.provider.ID, target.model, strat.Name)
					p.checkCircuitBreaker(strat, target.model)
					strat.mu.Lock()
					if cb := strat.CircuitBreakers[target.model]; cb != nil {
						cb.mu.Lock()
						cb.State = CircuitBreakerOpen
						cb.LastStateChange = time.Now()
						cb.mu.Unlock()
					}
					strat.mu.Unlock()
					newModel, newProvider, routeErr := p.routeStrategyModel(strat, sessionID, requestedModel)
					if routeErr == nil && newProvider != nil && newModel != target.model {
						p.logf("%s/%s: switched to model %s (provider %s)", ship, target.provider.ID, newModel, newProvider.ID)
						newBackend, newBackendErr := p.backendForProvider(newProvider)
						newTarget := unaryExecutionTarget{
							provider: newProvider, backend: newBackend, model: newModel,
							contextLimit: p.strategyModelContextLimit(strat, newModel),
						}
						if newBackendErr != nil {
							return unaryRetryDecision{target: &newTarget, terminalErr: newBackendErr, maxAttempts: maxAttempts}
						}
						newAttempts := newProvider.MaxRetries + 1
						if newAttempts < 2 {
							newAttempts = 2
						}
						return unaryRetryDecision{retry: true, target: &newTarget, maxAttempts: newAttempts, resetBudget: true}
					}
					p.logf("%s/%s: no alternative model available in strategy %s", ship, target.provider.ID, strat.Name)
				}
				delay := providerRetryDelay(target.provider, providerErr)
				if isSaturation {
					delay = 0
				}
				return unaryRetryDecision{retry: true, maxAttempts: maxAttempts, delay: delay, wait: !isSaturation}
			}
			if isSaturation {
				p.recordSaturationDelay(target.provider, providerErr.RetryAfter)
			}
			return unaryRetryDecision{maxAttempts: maxAttempts}
		},
	})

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

func (p *Proxy) strategyModelContextLimit(strat *StrategyState, modelID string) int {
	for _, configured := range p.cfg.Strategies {
		if configured.ID == strat.Name {
			if model := configured.GetModelByID(modelID); model != nil && model.ContextWindow > 0 {
				return model.ContextWindow
			}
		}
	}
	return strat.EffectiveLimit
}

func (p *Proxy) recordSaturationDelay(prov *Provider, retryAfter time.Duration) {
	if retryAfter <= 0 {
		retryAfter = time.Duration(prov.RetryDelayMS) * time.Millisecond
	}
	cooldownUntil := time.Now().Add(retryAfter)
	p.satMu.Lock()
	if p.sat == nil {
		p.sat = make(map[string]*saturationState)
	}
	p.sat[prov.ID] = &saturationState{providerID: prov.ID, cooldownUntil: cooldownUntil, retryAfter: retryAfter}
	p.satMu.Unlock()
	p.logf("provider %s saturated, cooldown until %v (retry-after=%v)", prov.ID, cooldownUntil, retryAfter)
}

func providerHTTPStatus(providerErr ProviderError) int {
	switch providerErr.Kind {
	case ProviderErrorInvalidRequest:
		return http.StatusBadRequest
	case ProviderErrorNotFound:
		return http.StatusNotFound
	case ProviderErrorBackendFault:
		return http.StatusBadRequest
	case ProviderErrorAuthentication:
		return http.StatusUnauthorized
	case ProviderErrorRateLimited:
		return http.StatusTooManyRequests
	case ProviderErrorTimeout:
		return http.StatusGatewayTimeout
	case ProviderErrorServerError:
		return http.StatusServiceUnavailable
	case ProviderErrorUnavailable, ProviderErrorProtocol:
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func writeProviderError(w http.ResponseWriter, providerErr ProviderError) {
	status := providerHTTPStatus(providerErr)
	message := providerErr.Message
	if message == "" {
		message = providerErr.Error()
	}
	errorBody := map[string]any{"message": message}
	if providerType := providerErr.Metadata["provider_type"]; providerType != "" {
		errorBody["type"] = providerType
	}
	if providerCode := providerErr.Metadata["provider_code"]; providerCode != "" {
		errorBody["code"] = providerCode
	}
	mergeOpenAIExtensionMap(errorBody, providerErr.Extensions)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": errorBody})
}

func providerRetryDelay(prov *Provider, providerErr ProviderError) time.Duration {
	if providerErr.RetryAfter > 0 {
		return providerErr.RetryAfter
	}
	return time.Duration(prov.RetryDelayMS) * time.Millisecond
}
