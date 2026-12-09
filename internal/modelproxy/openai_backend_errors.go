// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func normalizeTransportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ProviderError{Kind: ProviderErrorTimeout, Message: err.Error(), Retryable: true, Cause: err}
	}
	return ProviderError{Kind: ProviderErrorUnavailable, Message: err.Error(), Retryable: true, Cause: err}
}

func readProviderHTTPError(resp *http.Response) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	providerErr, ok := normalizeOpenAIProviderError(resp.StatusCode, resp.Header, body)
	if !ok {
		providerErr = ProviderError{Kind: ProviderErrorProtocol, Message: "provider returned an invalid error response"}
	}
	if readErr != nil {
		providerErr.Cause = readErr
	}
	return providerErr
}

// normalizeOpenAIProviderError translates HTTP and OpenAI-compatible error
// payloads into the transport-independent ProviderError contract. The status
// code and headers are consumed here and never escape through the result.
func normalizeOpenAIProviderError(statusCode int, headers http.Header, body []byte) (ProviderError, bool) {
	message := strings.TrimSpace(string(body))
	var wire struct {
		Error  json.RawMessage `json:"error"`
		Detail string          `json:"detail"`
	}
	var details struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	var extensions ExtensionBag
	hasError := statusCode < 200 || statusCode >= 300
	if json.Unmarshal(body, &wire) == nil {
		if len(wire.Error) > 0 && !bytes.Equal(wire.Error, []byte("null")) {
			hasError = true
			if json.Unmarshal(wire.Error, &details) == nil && details.Message != "" {
				message = details.Message
			} else {
				var errorMessage string
				if json.Unmarshal(wire.Error, &errorMessage) == nil && errorMessage != "" {
					message = errorMessage
				}
			}
			if decoded, err := decodeOpenAIExtensions(wire.Error, "message", "type", "code"); err == nil {
				extensions = decoded
			}
		}
		if wire.Detail != "" {
			hasError = true
			message = wire.Detail
		}
	}
	if !hasError {
		return ProviderError{}, false
	}
	if message == "" {
		if statusCode >= 400 {
			message = http.StatusText(statusCode)
		} else {
			message = "provider returned an error payload"
		}
	}
	kind := ProviderErrorProtocol
	retryable := false
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		kind = ProviderErrorAuthentication
	case statusCode == http.StatusNotFound:
		kind = ProviderErrorNotFound
	case statusCode == http.StatusTooManyRequests:
		kind, retryable = ProviderErrorRateLimited, true
	case statusCode == http.StatusRequestTimeout || statusCode == http.StatusGatewayTimeout:
		kind, retryable = ProviderErrorTimeout, true
	case statusCode >= 500:
		kind, retryable = ProviderErrorServerError, true
	case statusCode >= 400 && statusCode < 500:
		kind = ProviderErrorInvalidRequest
	}
	switch details.Type {
	case "rate_limit_error":
		kind, retryable = ProviderErrorRateLimited, true
	case "server_error":
		kind, retryable = ProviderErrorServerError, true
	case "timeout_error":
		kind, retryable = ProviderErrorTimeout, true
	case "authentication_error", "permission_error":
		kind, retryable = ProviderErrorAuthentication, false
	case "invalid_request_error":
		kind, retryable = ProviderErrorInvalidRequest, false
	}
	if strings.Contains(strings.ToLower(details.Code), "not_found") || strings.Contains(strings.ToLower(message), "model not found") {
		kind, retryable = ProviderErrorNotFound, false
	}
	if retryableErrorText(message) {
		kind, retryable = ProviderErrorRateLimited, true
	}
	if upstreamFaultText(message) {
		kind, retryable = ProviderErrorBackendFault, true
	}
	metadata := make(map[string]string, 2)
	if details.Type != "" {
		metadata["provider_type"] = details.Type
	}
	if details.Code != "" {
		metadata["provider_code"] = details.Code
	}
	return ProviderError{
		Kind: kind, Message: message, Retryable: retryable,
		RetryAfter: parseOpenAIRetryAfter(headers.Get("Retry-After")),
		Metadata: metadata, Extensions: extensions,
	}, true
}

func parseOpenAIRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}
