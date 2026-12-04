// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"strings"
	"time"
)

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

func providerRetryDelay(prov *Provider, providerErr ProviderError) time.Duration {
	if providerErr.RetryAfter > 0 {
		return providerErr.RetryAfter
	}
	return time.Duration(prov.RetryDelayMS) * time.Millisecond
}
