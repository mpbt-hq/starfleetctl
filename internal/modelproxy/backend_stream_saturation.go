// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"io"
	"net/http"
	"time"
)

func holdBackendSaturation(w http.ResponseWriter, r *http.Request, stream EventStream, prov *Provider, headersWritten *bool, flusher http.Flusher, providerErr ProviderError) bool {
	if !isProviderSaturationError(providerErr) {
		return true
	}
	hold := time.Duration(prov.HoldTimeoutMS) * time.Millisecond
	if hold <= 0 {
		return true
	}
	timer := time.NewTimer(hold)
	defer timer.Stop()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return false
		case <-timer.C:
			return true
		case <-ticker.C:
			if aware, ok := stream.(CommitAwareEventStream); ok {
				aware.Commit()
			}
			if !*headersWritten {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("X-Accel-Buffering", "no")
				w.Header().Del("Content-Length")
				w.WriteHeader(http.StatusOK)
				*headersWritten = true
			}
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return false
			}
			if err := flushBackendResponse(w, flusher); err != nil {
				return false
			}
		}
	}
}
