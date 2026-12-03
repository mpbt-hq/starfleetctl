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

func providerRequestTimeout(prov *Provider) time.Duration {
	if prov.Timeout > 0 {
		return prov.Timeout
	}
	if prov.Type == "opencode-zen" || strings.HasPrefix(prov.ID, "zen-") {
		return 15 * time.Second
	}
	return 30 * time.Second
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
// Backend boundary. Streaming remains on the legacy relay path until its
// event-to-SSE frontend is migrated separately.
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

	attempts := prov.MaxRetries + 1
	if p.getStrategyForModel(requestedModel) != nil && attempts < 2 {
		attempts = 2
	}
	retries := 0
	startTime := time.Now()
	for attempt := 1; attempt <= attempts; attempt++ {
		if !p.waitForSaturationGate(r.Context(), prov.ID) {
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			writeErr(w, http.StatusServiceUnavailable, fmt.Sprintf("provider %s saturated, request cancelled", prov.ID))
			return
		}
		ctx := r.Context()
		cancel := func() {}
		if timeout := providerRequestTimeout(prov); timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
		}
		response, invokeErr := backend.Invoke(ctx, inv)
		cancel()
		if invokeErr != nil {
			if r.Context().Err() != nil {
				p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
				return
			}
			providerErr, ok := IsProviderError(invokeErr)
			if !ok {
				switch {
				case errors.Is(invokeErr, context.DeadlineExceeded):
					providerErr = ProviderError{Kind: ProviderErrorTimeout, Message: invokeErr.Error(), Retryable: true, Cause: invokeErr}
				case errors.Is(invokeErr, context.Canceled):
					providerErr = ProviderError{Kind: ProviderErrorUnavailable, Message: invokeErr.Error(), Retryable: true, Cause: invokeErr}
				default:
					providerErr = ProviderError{Kind: ProviderErrorInternal, Message: invokeErr.Error(), Cause: invokeErr}
				}
			}
			isSaturation := isProviderSaturationError(providerErr)
			isServerError := providerErr.Kind == ProviderErrorServerError
			isUpstreamFault := providerErr.Kind == ProviderErrorBackendFault || upstreamFaultText(providerErr.Message)
			isNotFound := providerErr.Kind == ProviderErrorNotFound
			if (isUpstreamFault || isNotFound) && attempts < 2 {
				attempts = 2
				p.logf("%s/%s: provider error %s/upstream fault on attempt 1 — extending budget to 2 attempts", ship, prov.ID, providerErr.Kind)
			}
			strat := p.getStrategyForModel(requestedModel)
			if attempt < attempts && (providerErr.Retryable || isSaturation || isUpstreamFault || isNotFound) {
				if isSaturation {
					p.recordSaturationDelay(prov, providerErr.RetryAfter)
				}
				shouldReroute := strat != nil && (isSaturation || isServerError || isUpstreamFault || isNotFound)
				if shouldReroute {
					p.logf("%s/%s: provider failure on model %s — trying next model in strategy %s", ship, prov.ID, model, strat.Name)
					p.checkCircuitBreaker(strat, model)
					strat.mu.Lock()
					if cb := strat.CircuitBreakers[model]; cb != nil {
						cb.mu.Lock()
						cb.State = CircuitBreakerOpen
						cb.LastStateChange = time.Now()
						cb.mu.Unlock()
					}
					strat.mu.Unlock()
					newModel, newProv, routeErr := p.routeStrategyModel(strat, sessionID, requestedModel)
					if routeErr == nil && newProv != nil && newModel != model {
						p.logf("%s/%s: switched to model %s (provider %s)", ship, prov.ID, newModel, newProv.ID)
						model, prov = newModel, newProv
						inv.Model = newModel
						effectiveLimit = p.strategyModelContextLimit(strat, newModel)
						if effectiveLimit > 0 {
							w.Header().Set("X-Context-Limit", strconv.Itoa(effectiveLimit))
						} else {
							w.Header().Del("X-Context-Limit")
						}
						backend, backendErr = p.backendForProvider(prov)
						if backendErr != nil {
							providerErr := streamProviderError(backendErr)
							p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
							p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, backendErr)
							p.checkCircuitBreaker(strat, model)
							writeProviderError(w, providerErr)
							return
						}
						attempts = prov.MaxRetries + 1
						if attempts < 2 {
							attempts = 2
						}
						attempt = 0
						retries = 0
						continue
					}
					p.logf("%s/%s: no alternative model available in strategy %s", ship, prov.ID, strat.Name)
				}
				retries++
				if !isSaturation {
					if waitErr := waitRetry(r.Context(), providerRetryDelay(prov, providerErr)); waitErr != nil {
						p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
						writeErr(w, http.StatusServiceUnavailable, waitErr.Error())
						return
					}
				}
				continue
			}
			if isSaturation {
				p.recordSaturationDelay(prov, providerErr.RetryAfter)
			}
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			if strat != nil {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, invokeErr)
				p.checkCircuitBreaker(strat, model)
			}
			writeProviderError(w, providerErr)
			return
		}

		p.clearSaturation(prov.ID)
		responseBody, encodeErr := encodeOpenAIChatResponse(response)
		if encodeErr != nil {
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			writeErr(w, http.StatusBadGateway, "encode backend response: "+encodeErr.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(responseBody)
		usage := &Usage{PromptTokens: response.Usage.InputTokens, CompletionTokens: response.Usage.OutputTokens}
		p.tracker.record(ship, prov.ID, requestedModel, usage, retries, false)
		if strat := p.getStrategyForModel(requestedModel); strat != nil {
			tokens := response.Usage.TotalTokens
			if tokens == 0 {
				tokens = response.Usage.InputTokens + response.Usage.OutputTokens
			}
			p.recordStrategyMetrics(strat, model, time.Since(startTime), int(tokens), nil)
			p.checkCircuitBreaker(strat, model)
		}
		return
	}
	p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
	if strat := p.getStrategyForModel(requestedModel); strat != nil {
		p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, fmt.Errorf("retry budget exhausted"))
		p.checkCircuitBreaker(strat, model)
	}
	writeErr(w, http.StatusBadGateway, fmt.Sprintf("upstream %s: retry budget exhausted", prov.ID))
}

func providerRetryDelay(prov *Provider, providerErr ProviderError) time.Duration {
	if providerErr.RetryAfter > 0 {
		return providerErr.RetryAfter
	}
	return time.Duration(prov.RetryDelayMS) * time.Millisecond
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
