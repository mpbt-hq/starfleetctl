// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"errors"
	"net/http"
)

func finishBackendStreamFailure(w http.ResponseWriter, r *http.Request, stream EventStream, prov *Provider, model string, response *backendStreamResponse, providerErr ProviderError, frame StreamFrameMetadata, failure error, finish func(bool, error)) {
	if !response.sawContent {
		if !holdBackendSaturation(w, r, stream, prov, &response.headersWritten, response.flusher, providerErr) {
			failure := r.Context().Err()
			if failure == nil {
				failure = errors.New("SSE saturation hold interrupted")
			}
			finish(true, failure)
			closeBackendEventStream(stream)
			return
		}
		if err := response.flushPreContent(model); err != nil {
			finish(true, err)
			closeBackendEventStream(stream)
			return
		}
	}
	if err := writeBackendStreamFailure(response.writeJSON, providerErr, frame); err != nil {
		finish(true, err)
		closeBackendEventStream(stream)
		return
	}
	if err := response.writeFrame(StreamFrameMetadata{}, []byte("[DONE]")); err != nil {
		finish(true, err)
		closeBackendEventStream(stream)
		return
	}
	finish(true, failure)
	closeBackendEventStream(stream)
}
