// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"encoding/json"
	"net/http"
)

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
