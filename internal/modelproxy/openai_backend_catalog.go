// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
)

type openAIModelList struct {
	Data []struct {
		ID            string            `json:"id"`
		Object        string            `json:"object"`
		Created       int64             `json:"created"`
		OwnedBy       string            `json:"owned_by"`
		DisplayName   string            `json:"display_name"`
		Label         string            `json:"label"`
		Name          string            `json:"name"`
		ContextLimit  int               `json:"context_length"`
		Context       int               `json:"context"`
		ContextWindow int               `json:"context_window"`
		OutputLimit   int               `json:"max_output_tokens"`
		Output        int               `json:"output"`
		Capabilities  []string          `json:"capabilities"`
		Caps          []string          `json:"caps"`
		Metadata      map[string]string `json:"metadata"`
	} `json:"data"`
}

// Models discovers and normalizes the provider's model catalog.
func (b *OpenAIBackend) Models(ctx context.Context) (ModelCatalog, error) {
	req, err := b.newRequest(ctx, http.MethodGet, "/models", nil, nil)
	if err != nil {
		return ModelCatalog{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return ModelCatalog{}, normalizeTransportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ModelCatalog{}, readProviderHTTPError(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return ModelCatalog{}, ProviderError{Kind: ProviderErrorProtocol, Message: "read model catalog", Cause: err}
	}
	if providerErr, ok := normalizeOpenAIProviderError(resp.StatusCode, resp.Header, body); ok {
		return ModelCatalog{}, providerErr
	}
	var wire openAIModelList
	if err := json.Unmarshal(body, &wire); err != nil {
		return ModelCatalog{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode model catalog", Cause: err}
	}
	catalog := ModelCatalog{Models: make([]BackendModel, 0, len(wire.Data))}
	for _, model := range wire.Data {
		if model.ID == "" {
			continue
		}
		displayName := model.DisplayName
		if displayName == "" {
			displayName = model.Label
		}
		if displayName == "" {
			displayName = model.Name
		}
		contextLimit := model.ContextLimit
		if contextLimit == 0 {
			contextLimit = model.ContextWindow
		}
		if contextLimit == 0 {
			contextLimit = model.Context
		}
		outputLimit := model.OutputLimit
		if outputLimit == 0 {
			outputLimit = model.Output
		}
		capabilities := model.Capabilities
		if len(capabilities) == 0 {
			capabilities = model.Caps
		}
		metadata := cloneStringMap(model.Metadata)
		if model.Object != "" {
			metadata["object"] = model.Object
		}
		if model.OwnedBy != "" {
			metadata["owned_by"] = model.OwnedBy
		}
		if model.Created != 0 {
			metadata["created"] = strconv.FormatInt(model.Created, 10)
		}
		catalog.Models = append(catalog.Models, BackendModel{
			ID: model.ID, DisplayName: displayName,
			ContextLimit: contextLimit, OutputLimit: outputLimit,
			Capabilities: append([]string(nil), capabilities...), Metadata: metadata,
		})
	}
	return catalog, nil
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}
