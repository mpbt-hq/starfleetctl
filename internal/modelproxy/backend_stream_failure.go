// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"net/http"
)

func finishBackendStreamFailure(w http.ResponseWriter, r *http.Request, stream EventStream, prov *Provider, model string, response *backendStreamResponse, providerErr ProviderError, frame StreamFrameMetadata, failure error, finish func(bool, error)) {
	fail := func(err error) {
		finish(true, err)
		closeBackendEventStream(stream)
	}
	if !response.sawContent {
		if err := holdBackendSaturation(w, r, stream, prov, &response.headersWritten, response.flusher, providerErr); err != nil {
			fail(err)
			return
		}
		if err := response.flushPreContent(model); err != nil {
			fail(err)
			return
		}
	}
	if err := writeBackendStreamFailure(response.writeJSON, providerErr, frame); err != nil {
		fail(err)
		return
	}
	if err := response.writeFrame(StreamFrameMetadata{}, []byte("[DONE]")); err != nil {
		fail(err)
		return
	}
	fail(failure)
}
