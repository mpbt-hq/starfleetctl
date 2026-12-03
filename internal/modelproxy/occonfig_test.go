// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadProviderCatalogRunsLookupsConcurrentlyAndReusesSnapshot(t *testing.T) {
	const providerCount = 4
	arrived := make(chan string, providerCount)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider := r.URL.Query().Get("provider")
		arrived <- provider
		<-release
		modelID := "other-" + provider
		if provider == "p1" || provider == "p3" {
			modelID = "target"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": modelID}},
		})
	}))
	defer server.Close()

	cfg := &Config{
		ListenAddr: strings.TrimPrefix(server.URL, "http://"),
		Providers: []Provider{
			{ID: "p0", Name: "provider 0"},
			{ID: "p1", Name: "provider 1"},
			{ID: "p2", Name: "provider 2"},
			{ID: "p3", Name: "provider 3"},
		},
	}
	done := make(chan *ProviderCatalog, 1)
	go func() { done <- cfg.LoadProviderCatalog() }()

	seen := make(map[string]bool, providerCount)
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for len(seen) < providerCount {
		select {
		case provider := <-arrived:
			seen[provider] = true
		case <-timeout.C:
			close(release)
			t.Fatalf("provider catalog requests did not overlap; arrived=%v", seen)
		}
	}
	close(release)
	catalog := <-done
	provider, models := cfg.FindProviderForModelInCatalog("target", catalog)
	if provider != "p1" {
		t.Fatalf("provider = %q, want first matching configured provider p1", provider)
	}
	if len(models) != 1 || models[0].ID != "target" {
		t.Fatalf("matched provider models = %#v, want target model", models)
	}

	configs := cfg.ProviderConfigsFromCatalog("TestShip", catalog)
	if len(configs) != providerCount {
		t.Fatalf("provider configs = %d, want %d", len(configs), providerCount)
	}
	for _, id := range []string{"p0", "p1", "p2", "p3"} {
		if _, ok := configs[id]; !ok {
			t.Errorf("provider config %q missing", id)
		}
	}
	select {
	case provider := <-arrived:
		t.Fatalf("building provider configs repeated catalog lookup for %q", provider)
	default:
	}
}

func TestFindProviderForModelInCatalogHandlesProviderPrefix(t *testing.T) {
	cfg := &Config{Providers: []Provider{{ID: "nim-proxy"}}}
	catalog := &ProviderCatalog{infos: [][]ModelInfo{{{ID: "nvidia/model-x"}}}}
	provider, models := cfg.FindProviderForModelInCatalog("nim-proxy/nvidia/model-x", catalog)
	if provider != "nim-proxy" || len(models) != 1 {
		t.Fatalf("provider/models = %q/%#v, want nim-proxy and one model", provider, models)
	}
	if _, models := cfg.FindProviderForModelInCatalog("missing/model", catalog); models != nil {
		t.Fatalf("missing model returned catalog: %#v", models)
	}
}

func TestProviderCatalogConcurrencyIsBounded(t *testing.T) {
	const providerCount = maxConcurrentProviderCatalogRequests + 3
	var mu sync.Mutex
	active := 0
	maxActive := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		time.Sleep(25 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": r.URL.Query().Get("provider")}}})
	}))
	defer server.Close()
	cfg := &Config{ListenAddr: strings.TrimPrefix(server.URL, "http://")}
	for i := 0; i < providerCount; i++ {
		cfg.Providers = append(cfg.Providers, Provider{ID: fmt.Sprintf("p%d", i)})
	}
	cfg.LoadProviderCatalog()
	mu.Lock()
	gotMaxActive := maxActive
	mu.Unlock()
	if gotMaxActive > maxConcurrentProviderCatalogRequests {
		t.Fatalf("maximum concurrent requests = %d, limit %d", gotMaxActive, maxConcurrentProviderCatalogRequests)
	}
	if gotMaxActive < 2 {
		t.Fatalf("provider lookups did not run concurrently: max active %d", gotMaxActive)
	}
}

func TestProviderCatalogSnapshotPreservesErrorsAndProviderOwnership(t *testing.T) {
	lookupErr := errors.New("provider catalog unavailable")
	cfg := &Config{Providers: []Provider{{ID: "nim-proxy"}}}
	catalog := &ProviderCatalog{
		infos: [][]ModelInfo{{{ID: "nvidia/model-x"}}},
		errs:  []error{lookupErr},
	}
	infos := cfg.ModelInfosFromCatalog(catalog)
	if len(infos) != 1 || infos[0].OwnedBy != "nim-proxy" {
		t.Fatalf("model infos = %#v, want provider ownership attached", infos)
	}
	if got := cfg.ProviderErrorFromCatalog(catalog, "nim-proxy"); got != lookupErr {
		t.Fatalf("provider error = %v, want original error", got)
	}
}

func TestLoadProviderCatalogPreservesLocalProxyDiscoveryErrors(t *testing.T) {
	cfg := &Config{Providers: []Provider{{ID: "broken", BaseURL: "%"}}}
	cfg.backendRegistry = NewBackendRegistry(cfg.Providers)
	proxy := New(cfg)
	server := httptest.NewServer(proxy.Handler())
	defer server.Close()
	cfg.ListenAddr = strings.TrimPrefix(server.URL, "http://")

	catalog := cfg.LoadProviderCatalog()
	if err := cfg.ProviderErrorFromCatalog(catalog, "broken"); err == nil {
		t.Fatal("local proxy empty model list hid the provider discovery error")
	}
	if infos := cfg.ModelInfosFromCatalog(catalog); len(infos) != 0 {
		t.Fatalf("model infos = %#v, want no models from the failed provider", infos)
	}
}

func TestModelEntryForDoesNotMutateCatalogCapabilities(t *testing.T) {
	caps := make([]string, 1, 3)
	caps[0] = "vision-in"
	info := ModelInfo{ID: "model-a", Caps: caps}
	entry := modelEntryFor(info, []string{"toolcall"})
	if entry["tool_call"] != true {
		t.Fatalf("forced tool-call capability missing: %#v", entry)
	}
	if caps[:2][1] != "" {
		t.Fatalf("catalog capabilities were mutated by modelEntryFor: %#v", caps[:2])
	}
}
