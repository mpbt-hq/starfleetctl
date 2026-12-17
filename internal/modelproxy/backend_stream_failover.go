// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

func (p *Proxy) tryBackendStreamFailover(w http.ResponseWriter, currentProvider **Provider, model *string, inv *Invocation, requestedModel, sessionID, ship string, effectiveLimit *int, retries *atomic.Int64, stream *EventStream, startTime time.Time, providerErr ProviderError, openStream func() error) (bool, error) {
	strategy := p.getStrategyForModel(requestedModel)
	if strategy == nil || !(providerErr.Retryable || providerErr.Kind == ProviderErrorServerError || providerErr.Kind == ProviderErrorNotFound || providerErr.Kind == ProviderErrorBackendFault || upstreamFaultText(providerErr.Message) || retryableErrorText(providerErr.Message)) {
		return false, nil
	}
	fallback, ok := p.nextStrategyTargetAfterFailure(strategy, *model, requestedModel, sessionID)
	if !ok {
		return false, nil
	}
	nextModel := fallback.model
	nextProvider := fallback.provider
	p.recordStrategyMetrics(strategy, *model, time.Since(startTime), 0, providerErr)
	p.checkCircuitBreaker(strategy, *model)
	p.tracker.record(ship, (*currentProvider).ID, requestedModel, nil, int(retries.Load()), true)
	if *stream != nil {
		_ = (*stream).Close()
	}
	*currentProvider = nextProvider
	*model = nextModel
	inv.Model = nextModel
	*effectiveLimit = fallback.contextLimit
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
