// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"fmt"
	"time"
)

// newUnaryProxyExecutionPolicy supplies provider retry and strategy failover
// decisions to the transport-independent unary execution engine.
func (p *Proxy) newUnaryProxyExecutionPolicy(strat *StrategyState, sessionID, requestedModel, ship string) unaryExecutionPolicy {
	return unaryExecutionPolicy{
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
	}
}
