// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"strings"
	"sync/atomic"
	"time"
)

func (p *Proxy) newBackendStreamRetryPolicy(prov *Provider, requestedModel string, retries *atomic.Int64) RetryPolicy {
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
	return RetryPolicy{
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
