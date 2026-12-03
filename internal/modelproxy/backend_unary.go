// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"strings"
	"time"
)

type unaryExecutionTarget struct {
	provider     *Provider
	backend      Backend
	model        string
	contextLimit int
}

type unaryRetryDecision struct {
	retry       bool
	target      *unaryExecutionTarget
	maxAttempts int
	resetBudget bool
	delay       time.Duration
	wait        bool
	terminalErr error
}

type unaryExecutionStage uint8

const (
	unaryExecutionStageSuccess unaryExecutionStage = iota
	unaryExecutionStageBeforeAttempt
	unaryExecutionStageRequestCanceled
	unaryExecutionStageRetryWait
	unaryExecutionStageProviderError
	unaryExecutionStageTargetError
	unaryExecutionStageRetryBudgetExhausted
)

type unaryExecutionPolicy struct {
	beforeAttempt func(context.Context, *Provider) error
	onFailure     func(unaryExecutionTarget, ProviderError, int, int) unaryRetryDecision
	onSuccess     func(*Provider)
}

type unaryExecutionResult struct {
	target        unaryExecutionTarget
	response      BackendResponse
	retries       int
	providerErr   ProviderError
	err           error
	stage         unaryExecutionStage
	targetChanged bool
}

// executeUnaryBackend runs a replay-safe unary invocation with a replaceable
// provider/model target. Policy hooks decide whether to retry or fail over;
// this execution engine owns attempt timeouts, retry accounting and waits.
func executeUnaryBackend(ctx context.Context, invocation Invocation, target unaryExecutionTarget, maxAttempts int, policy unaryExecutionPolicy) unaryExecutionResult {
	result := unaryExecutionResult{target: target}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if target.provider == nil || target.backend == nil {
			err := ProviderError{Kind: ProviderErrorInternal, Message: "unary execution target is incomplete"}
			result.target = target
			result.err = err
			result.providerErr = err
			result.stage = unaryExecutionStageTargetError
			return result
		}
		if policy.beforeAttempt != nil {
			if err := policy.beforeAttempt(ctx, target.provider); err != nil {
				result.target = target
				result.err = err
				result.stage = unaryExecutionStageBeforeAttempt
				return result
			}
		}
		attemptCtx := ctx
		cancel := func() {}
		if timeout := providerRequestTimeout(target.provider); timeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, timeout)
		}
		response, invokeErr := target.backend.Invoke(attemptCtx, invocation)
		cancel()
		if invokeErr == nil {
			if policy.onSuccess != nil {
				policy.onSuccess(target.provider)
			}
			result.target = target
			result.response = response
			result.stage = unaryExecutionStageSuccess
			return result
		}
		if ctx.Err() != nil {
			result.target = target
			result.err = ctx.Err()
			result.stage = unaryExecutionStageRequestCanceled
			return result
		}
		providerErr := normalizeUnaryInvokeError(invokeErr)
		decision := unaryRetryDecision{}
		if policy.onFailure != nil {
			decision = policy.onFailure(target, providerErr, attempt, maxAttempts)
		}
		if decision.target != nil {
			target = *decision.target
			invocation.Model = target.model
			result.targetChanged = true
		}
		if decision.terminalErr != nil {
			result.target = target
			result.err = decision.terminalErr
			result.providerErr = normalizeUnaryInvokeError(decision.terminalErr)
			result.stage = unaryExecutionStageTargetError
			return result
		}
		if decision.maxAttempts > 0 {
			maxAttempts = decision.maxAttempts
		}
		if !decision.retry {
			result.target = target
			result.err = invokeErr
			result.providerErr = providerErr
			result.stage = unaryExecutionStageProviderError
			return result
		}
		if decision.resetBudget {
			if maxAttempts < 1 {
				maxAttempts = 1
			}
			attempt = 0
			result.retries = 0
			continue
		}
		result.retries++
		if decision.wait {
			if err := waitRetry(ctx, decision.delay); err != nil {
				result.target = target
				result.err = err
				result.stage = unaryExecutionStageRetryWait
				return result
			}
		}
	}
	result.target = target
	result.err = errors.New("unary backend retry budget exhausted")
	result.stage = unaryExecutionStageRetryBudgetExhausted
	return result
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

func normalizeUnaryInvokeError(err error) ProviderError {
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
