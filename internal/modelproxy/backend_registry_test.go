// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"sync"
	"testing"
)

func testBackendRegistry(backends map[string]Backend) *BackendRegistry {
	registry := &BackendRegistry{entries: make(map[string]*backendRegistryEntry, len(backends))}
	for id, backend := range backends {
		entry := &backendRegistryEntry{provider: Provider{ID: id}}
		entry.once.Do(func() { entry.backend = backend })
		registry.entries[id] = entry
	}
	return registry
}

func TestBackendRegistryInitializesAdaptersLazily(t *testing.T) {
	registry := NewBackendRegistry([]Provider{
		{ID: "openai", BaseURL: "https://example.invalid/v1"},
		{ID: "zen-provider", BaseURL: "https://example.invalid/v1"},
		{ID: "virtual", Type: "meta-model"},
	})
	if registry.entries["openai"].backend != nil {
		t.Fatal("OpenAI backend initialized before first lookup")
	}
	if _, ok := registry.Get("openai").(*OpenAIBackend); !ok {
		t.Fatalf("OpenAI backend type = %T", registry.Get("openai"))
	}
	if _, ok := registry.Get("zen-provider").(*OpenCodeZenBackend); !ok {
		t.Fatalf("Zen backend type = %T", registry.Get("zen-provider"))
	}
	if registry.Get("virtual") != nil {
		t.Fatal("virtual provider unexpectedly has a backend")
	}
}

func TestBackendRegistryConcurrentLookupReturnsOneAdapter(t *testing.T) {
	registry := NewBackendRegistry([]Provider{{ID: "openai", BaseURL: "https://example.invalid/v1"}})
	const workers = 16
	var wg sync.WaitGroup
	results := make(chan Backend, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- registry.Get("openai")
		}()
	}
	wg.Wait()
	close(results)
	var first Backend
	for backend := range results {
		if backend == nil {
			t.Fatal("registry returned nil backend")
		}
		if first == nil {
			first = backend
		} else if backend != first {
			t.Fatal("concurrent lookups returned different backend instances")
		}
	}
}

func TestBackendRegistryRetainsInitializationError(t *testing.T) {
	registry := NewBackendRegistry([]Provider{{ID: "invalid", BaseURL: "://invalid"}})
	if registry.Get("invalid") != nil {
		t.Fatal("invalid provider unexpectedly produced a backend")
	}
	if err := registry.InitError("invalid"); err == nil {
		t.Fatal("missing backend initialization error")
	}
}

func TestConfigUsesInitializedBackendRegistry(t *testing.T) {
	registry := NewBackendRegistry([]Provider{{ID: "openai", BaseURL: "https://example.invalid/v1"}})
	cfg := &Config{
		Providers:       []Provider{{ID: "openai", BaseURL: "https://example.invalid/v1"}},
		backendRegistry: registry,
	}
	if got := cfg.backendRegistryForUse(); got != registry {
		t.Fatal("config did not reuse its initialized backend registry")
	}
}
