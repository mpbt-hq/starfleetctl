// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"fmt"
	"sync"
)

// BackendRegistry keeps one stable adapter instance per provider ID. Its
// entries support concurrent lookup and are initialized lazily so catalog
// consumers that can use the local proxy do not create unused transports.
type BackendRegistry struct {
	entries map[string]*backendRegistryEntry
}

type backendRegistryEntry struct {
	provider Provider
	once     sync.Once
	backend  Backend
	err      error
}

// NewBackendRegistry creates one adapter entry for every non-virtual provider.
func NewBackendRegistry(providers []Provider) *BackendRegistry {
	registry := &BackendRegistry{entries: make(map[string]*backendRegistryEntry, len(providers))}
	for _, provider := range providers {
		if provider.isVirtual() {
			continue
		}
		providerCopy := provider
		registry.entries[provider.ID] = &backendRegistryEntry{provider: providerCopy}
	}
	return registry
}

// Get returns the provider's adapter, initializing it on first use.
func (r *BackendRegistry) Get(providerID string) Backend {
	if r == nil {
		return nil
	}
	entry := r.entries[providerID]
	if entry == nil {
		return nil
	}
	entry.once.Do(func() {
		entry.backend, entry.err = newProviderBackend(&entry.provider)
	})
	return entry.backend
}

// InitError returns the adapter initialization error, initializing the entry
// if necessary. A missing or virtual provider has no initialization error.
func (r *BackendRegistry) InitError(providerID string) error {
	if r == nil {
		return nil
	}
	entry := r.entries[providerID]
	if entry == nil {
		return nil
	}
	r.Get(providerID)
	return entry.err
}

func (c *Config) backendRegistryForUse() *BackendRegistry {
	if c == nil {
		return nil
	}
	if c.backendRegistry != nil {
		return c.backendRegistry
	}
	return NewBackendRegistry(c.Providers)
}

func (p *Proxy) backendForProvider(prov *Provider) (Backend, error) {
	if prov == nil {
		return nil, ProviderError{Kind: ProviderErrorInternal, Message: "provider is nil"}
	}
	if p.backends == nil {
		return nil, ProviderError{Kind: ProviderErrorInternal, Message: "provider backend registry is unavailable"}
	}
	backend := p.backends.Get(prov.ID)
	if backend != nil {
		return backend, nil
	}
	if err := p.backends.InitError(prov.ID); err != nil {
		return nil, ProviderError{
			Kind: ProviderErrorInternal, Message: fmt.Sprintf("provider %s backend initialization failed: %v", prov.ID, err), Cause: err,
		}
	}
	return nil, ProviderError{Kind: ProviderErrorInternal, Message: fmt.Sprintf("provider %s has no backend adapter", prov.ID)}
}
