// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"errors"
	"strings"
	"time"
)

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
