// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"time"
)

func newProviderBackend(prov *Provider) (Backend, error) {
	cfg := OpenAIBackendConfig{
		BaseURL: prov.BaseURL, APIKey: prov.APIKey,
		Client: newProviderHTTPClient(prov), UserAgent: prov.UserAgent,
	}
	if prov.Type == "opencode-zen" || strings.HasPrefix(prov.ID, "zen-") {
		backend, err := NewOpenCodeZenBackend(cfg)
		if err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, errors.New("OpenCode Zen backend constructor returned nil")
		}
		return backend, nil
	}
	backend, err := NewOpenAIBackend(cfg)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		return nil, errors.New("OpenAI backend constructor returned nil")
	}
	return backend, nil
}

func newProviderHTTPClient(prov *Provider) *http.Client {
	responseHeaderTimeout := 30 * time.Second
	if prov.ResponseHeaderTimeout > 0 {
		responseHeaderTimeout = prov.ResponseHeaderTimeout
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout: 10 * time.Second, KeepAlive: 30 * time.Second,
	}).DialContext
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	transport.ExpectContinueTimeout = 1 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	transport.TLSHandshakeTimeout = 10 * time.Second
	return &http.Client{Transport: transport}
}
