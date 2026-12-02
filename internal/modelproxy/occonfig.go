// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// jsonDecode decodes a JSON response body into v (and closes it).
func jsonDecode(resp *http.Response, v any) error {
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

// ShipKey returns the per-ship API key written into a ship's opencode
// provider config (format "mp-<shipID>-<token>"). The proxy derives the ship
// identity from it, so per-ship usage/status tracking works even though all
// ships connect from 127.0.0.1. The token is random per generated config.
func ShipKey(shipID string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is virtually impossible; fall back to a fixed
		// suffix so config generation never hard-fails on it.
		return "mp-" + shipID + "-insecure"
	}
	return "mp-" + shipID + "-" + hex.EncodeToString(b[:])
}

// proxyBaseURL returns the baseURL that should be written into the opencode
// provider config, i.e. the proxy's own OpenAI endpoint.
func (c *Config) proxyBaseURL() string {
	return "http://" + c.ListenAddr + "/v1"
}

// virtualModelInfos synthesizes the catalog of a virtual meta-model provider:
// one model entry per configured strategy, named by the strategy ID. Virtual
// providers have no real upstream, so their catalog can never be fetched —
// it is derived purely from the strategy configuration.
func (c *Config) virtualModelInfos(prov Provider) []ModelInfo {
	infos := make([]ModelInfo, 0, len(c.Strategies))
	for _, s := range c.Strategies {
		label := s.ID
		if s.Description != "" {
			label = s.Description
		}
		infos = append(infos, ModelInfo{
			ID:            s.ID,
			Object:        "model",
			Output:        s.EffectiveLimit,
			OwnedBy:       prov.ID,
			Label:         label,
			Context:       s.EffectiveLimit,
			ContextWindow: s.EffectiveLimit,
			Caps:          []string{"toolcall", "temperature"},
		})
	}
	return infos
}

// modelInfoFor returns the full model metadata (with label/context/caps) one
// provider serves, best-effort: first via the running local proxy, falling
// back to a direct upstream query. Mirrors modelListFor but keeps metadata.
// For virtual meta-model providers the catalog is synthesized from the
// strategies — no upstream query is possible or needed.
// For direct providers (Direct=true), skip the proxy query entirely.
func (c *Config) modelInfoFor(prov Provider, registry *BackendRegistry) ([]ModelInfo, error) {
	if prov.isVirtual() {
		return c.virtualModelInfos(prov), nil
	}
	if prov.Direct {
		return fetchModelInfoFromRegistry(prov, registry)
	}
	if infos, ok := proxyModelInfosViaLocal(c, prov); ok {
		return infos, nil
	}
	return fetchModelInfoFromRegistry(prov, registry)
}

func fetchModelInfoFromRegistry(prov Provider, registry *BackendRegistry) ([]ModelInfo, error) {
	backend := registry.Get(prov.ID)
	if backend == nil {
		if err := registry.InitError(prov.ID); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("provider %s has no backend adapter", prov.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return fetchModelInfoWithBackend(ctx, prov, backend)
}

// The local proxy may populate a cold model cache by querying the upstream,
// whose own HTTP timeout is 15 seconds. Keep this slightly longer so callers
// do not abandon that request and immediately issue a duplicate direct query.
const modelCatalogProxyTimeout = 16 * time.Second

// ModelListFor returns the model IDs served by one provider, best-effort:
// first via the running local proxy (its /v1/models query), falling back to a
// direct upstream query so config generation still works before the daemon
// has been started. For direct providers (Direct=true), skip the proxy query
// entirely since they bypass the local proxy.
func (c *Config) ModelListFor(prov Provider) []string {
	if prov.isVirtual() {
		ids := make([]string, 0, len(c.Strategies))
		for _, s := range c.Strategies {
			ids = append(ids, s.ID)
		}
		sort.Strings(ids)
		return ids
	}
	// Direct providers bypass the proxy — query upstream directly.
	if prov.Direct {
			ids := c.modelListFromBackend(prov)
		if len(ids) == 0 {
			return nil
		}
		sort.Strings(ids)
		return ids
	}
	client := &http.Client{Timeout: modelCatalogProxyTimeout}
	// Prefer the local proxy: it has fresher data and shares the code path
	// ships actually use. Query is per-provider, so no cross-talk.
	resp, err := client.Get(c.proxyBaseURL() + "/models?provider=" + prov.ID)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var out struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if decodeErr := jsonDecode(resp, &out); decodeErr == nil {
				var ids []string
				for _, m := range out.Data {
					if m.ID != "" {
						ids = append(ids, m.ID)
					}
				}
				// Apply the provider's model filter to local-proxy results.
				infos := make([]ModelInfo, len(ids))
				for i, id := range ids {
					infos[i] = ModelInfo{ID: id}
				}
				infos = applyModelFilter(prov, infos)
				ids = make([]string, len(infos))
				for i, m := range infos {
					ids[i] = m.ID
				}
				sort.Strings(ids)
				return ids
			}
		}
	}
	// Fallback: direct upstream query (no local proxy running).
	ids := c.modelListFromBackend(prov)
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	return ids
}
func (c *Config) modelListFromBackend(prov Provider) []string {
	infos, err := fetchModelInfoFromRegistry(prov, c.backendRegistryForUse())
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(infos))
	for _, info := range infos {
		if info.ID != "" {
			ids = append(ids, info.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// ProviderConfigs returns opencode provider entries for every configured
// model-proxy backend (e.g. {"nim-proxy": {...}, "zen-proxy": {...}}), each
// pointing at the local proxy and enumerating the discovered models. It
// returns nil when no model-proxy configuration exists. The returned map can
// be merged directly into a generated opencode config's "provider" section.
// shipID is embedded into each provider's apiKey (see ShipKey) so the proxy
// can attribute requests to the ship.
// For providers with Direct=true, the entry uses the upstream's actual
// BaseURL and APIKey (bypassing the local proxy).
func ProviderConfigs(root, shipID string) map[string]any {
	cfg, err := Load(root)
	if err != nil || len(cfg.Providers) == 0 {
		return nil
	}
	return cfg.ProviderConfigsFromCatalog(shipID, cfg.LoadProviderCatalog())
}

// ProviderConfigsFromCatalog builds the per-ship OpenCode provider map from an
// existing snapshot; it performs no network requests.
func (c *Config) ProviderConfigsFromCatalog(shipID string, catalog *ProviderCatalog) map[string]any {
	if len(c.Providers) == 0 {
		return nil
	}
	base := c.proxyBaseURL()
	key := ShipKey(shipID)
	out := map[string]any{}
	for i, prov := range c.Providers {
		// For direct providers, use upstream endpoint and key directly.
		var entryBaseURL, entryAPIKey string
		if prov.Direct {
			entryBaseURL = prov.BaseURL
			entryAPIKey = prov.APIKey
		} else {
			entryBaseURL = base
			entryAPIKey = key
		}
		entry := map[string]any{
			"npm":  "@ai-sdk/openai-compatible",
			"name": prov.Name,
			"options": map[string]any{
				"baseURL": entryBaseURL,
				"apiKey":  entryAPIKey,
			},
		}
		if catalog != nil && i < len(catalog.infos) {
			if infos := catalog.infos[i]; len(infos) > 0 {
				mm := map[string]any{}
				forced := prov.forcedModelCaps()
				for _, inf := range infos {
					mm[inf.ID] = modelEntryFor(inf, forced)
				}
				entry["models"] = mm
			}
		}
		out[prov.ID] = entry
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// modelEntryFor converts a proxy ModelInfo into an opencode provider "models"
// entry. opencode pulls per-model metadata (name, context limit, capability
// flags, modalities) from this map — the same surface it has for direct
// upstream providers via models.dev — so the injected config carries the
// proxy-enriched data instead of bare ids. forcedCaps are provider-level
// capability flags that are force-enabled regardless of what the catalog
// advertises (upstreams like Ollama serve no capability metadata at all).
func modelEntryFor(inf ModelInfo, forcedCaps []string) map[string]any {
	entry := map[string]any{"name": inf.ID}
	if inf.Label != "" {
		entry["name"] = inf.Label
	}
	if inf.Context > 0 && inf.Output > 0 {
		entry["limit"] = map[string]any{"context": inf.Context, "output": inf.Output}
	}
	caps := inf.Caps
	for _, f := range forcedCaps {
		if !contains(caps, f) {
			caps = append(caps, f)
		}
	}
	for _, c := range caps {
		switch c {
		case "reasoning":
			entry["reasoning"] = true
		case "attachment":
			entry["attachment"] = true
		case "temperature":
			entry["temperature"] = true
		case "toolcall":
			entry["tool_call"] = true
		}
	}
	if in, out := modalitiesFromCaps(inf.Caps); in != nil || out != nil {
		m := map[string]any{}
		if in != nil {
			m["input"] = in
		}
		if out != nil {
			m["output"] = out
		}
		entry["modalities"] = m
	}
	return entry
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// modalitiesFromCaps maps the proxy capability tags to the opencode
// modalities.input/output arrays.
func modalitiesFromCaps(caps []string) ([]string, []string) {
	var in, out []string
	for _, c := range caps {
		switch {
		case strings.HasSuffix(c, "-in"):
			in = append(in, strings.TrimSuffix(c, "-in"))
		case strings.HasSuffix(c, "-out"):
			out = append(out, strings.TrimSuffix(c, "-out"))
		}
	}
	return in, out
}

// ProxyModelInfos returns the full model catalog (with label/context/caps)
// for every configured model-proxy backend. The data is sourced from the
// running local proxy's /v1/models when reachable (the same code path ships
// use), otherwise from a direct upstream query. It backs the web console model
// dropdown and the model health check.
func ProxyModelInfos(root string) []ModelInfo {
	cfg, err := Load(root)
	if err != nil || len(cfg.Providers) == 0 {
		return nil
	}
	return cfg.ModelInfosFromCatalog(cfg.LoadProviderCatalog())
}

// proxyModelInfosViaLocal queries the running local proxy for one provider's
// model catalog (enriched with label/context/caps).
func proxyModelInfosViaLocal(cfg *Config, prov Provider) ([]ModelInfo, bool) {
	client := &http.Client{Timeout: modelCatalogProxyTimeout}
	resp, err := client.Get(cfg.proxyBaseURL() + "/models?provider=" + prov.ID)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var out struct {
		Data []ModelInfo `json:"data"`
	}
	if err := jsonDecode(resp, &out); err != nil {
		return nil, false
	}
	return out.Data, true
}

// checkModels prints the model catalog the proxy knows for each configured
// provider (diagnostics for `model-proxy models`).
func checkModels(root string) error {
	cfg, err := Load(root)
	if err != nil {
		return err
	}
	if len(cfg.Providers) == 0 {
		fmt.Println("model-proxy: no providers configured in model-proxy.yaml")
		return nil
	}
	catalog := cfg.LoadProviderCatalog()
	for i, prov := range cfg.Providers {
		var models []string
		if i < len(catalog.infos) {
			for _, info := range catalog.infos[i] {
				if info.ID != "" {
					models = append(models, info.ID)
				}
			}
		}
		sort.Strings(models)
		fmt.Printf("%s (%s): %d models\n", prov.ID, prov.BaseURL, len(models))
		for _, id := range models {
			fmt.Printf("  %s\n", id)
		}
	}
	return nil
}

// ProviderCatalog is one bounded, parallel snapshot of every configured
// provider's model metadata. Keep it scoped to one startup operation so
// validation and config generation share exactly the same discovery results.
type ProviderCatalog struct {
	infos [][]ModelInfo
	errs  []error
}

const maxConcurrentProviderCatalogRequests = 8

// LoadProviderCatalog queries independent provider catalogs concurrently while
// preserving configuration order in the returned snapshot.
func (c *Config) LoadProviderCatalog() *ProviderCatalog {
	registry := c.backendRegistryForUse()
	catalog := &ProviderCatalog{
		infos: make([][]ModelInfo, len(c.Providers)),
		errs:  make([]error, len(c.Providers)),
	}
	sem := make(chan struct{}, maxConcurrentProviderCatalogRequests)
	var wg sync.WaitGroup
	for i := range c.Providers {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			provider := c.Providers[index]
			startID := os.Getenv("STARFLEET_START_ID")
			shipID := os.Getenv("STARFLEET_SHIP_ID")
			started := time.Now()
			if startID != "" {
				fmt.Fprintf(os.Stderr, "starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=provider_catalog provider=%q event=begin direct=%t\n",
					time.Now().UTC().Format(time.RFC3339Nano), startID, shipID, os.Getpid(), provider.ID, provider.Direct)
			}
			infos, lookupErr := c.modelInfoFor(provider, registry)
			catalog.infos[index] = infos
			catalog.errs[index] = lookupErr
			if startID != "" {
				fmt.Fprintf(os.Stderr, "starfleet-startup at=%s start_id=%q ship=%q pid=%d phase=provider_catalog provider=%q event=end elapsed=%s models=%d\n",
					time.Now().UTC().Format(time.RFC3339Nano), startID, shipID, os.Getpid(), provider.ID, time.Since(started), len(infos))
			}
		}(i)
	}
	wg.Wait()
	return catalog
}

// FindProviderForModelInCatalog returns the first configured provider that
// serves model, along with that provider's already-discovered model metadata.
func (c *Config) ModelInfosFromCatalog(catalog *ProviderCatalog) []ModelInfo {
	if catalog == nil {
		return nil
	}
	var infos []ModelInfo
	for i, provider := range c.Providers {
		if i >= len(catalog.infos) {
			break
		}
		for _, info := range catalog.infos[i] {
			info.OwnedBy = provider.ID
			info.Caps = append([]string(nil), info.Caps...)
			infos = append(infos, info)
		}
	}
	return infos
}

// ProviderErrorFromCatalog returns the discovery error recorded for provider.
func (c *Config) ProviderErrorFromCatalog(catalog *ProviderCatalog, providerID string) error {
	if catalog == nil {
		return nil
	}
	for i, provider := range c.Providers {
		if provider.ID == providerID && i < len(catalog.errs) {
			return catalog.errs[i]
		}
	}
	return nil
}

func (c *Config) FindProviderForModelInCatalog(model string, catalog *ProviderCatalog) (string, []ModelInfo) {
	if model == "" || catalog == nil {
		return "", nil
	}
	baseModel := model
	if i := strings.IndexByte(model, '/'); i >= 0 {
		baseModel = model[i+1:]
	}
	for i, prov := range c.Providers {
		if i >= len(catalog.infos) {
			break
		}
		infos := catalog.infos[i]
		for _, inf := range infos {
			if inf.ID == model || inf.ID == baseModel {
				return prov.ID, infos
			}
		}
	}
	return "", nil
}

// FindProviderForModel returns the provider ID that serves the given model,
// or "" if not found. Independent provider lookups run concurrently.
func (c *Config) FindProviderForModel(model string) string {
	provider, _ := c.FindProviderForModelInCatalog(model, c.LoadProviderCatalog())
	return provider
}
