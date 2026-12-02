// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchModelInfoUsesBackendCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/models" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q", got)
		}
		fmt.Fprint(w, \`{"data":[{"id":"model-a","object":"model","created":123,"owned_by":"vendor","display_name":"Model A","context_window":8192,"output":2048,"caps":["toolcall"]},{"id":""}]}\`)
	}))
	defer server.Close()

	infos, err := fetchModelInfo(Provider{ID: "test", BaseURL: server.URL, APIKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 {
		t.Fatalf("model count = %d, want 1", len(infos))
	}
	model := infos[0]
	if model.ID != "model-a" || model.Object != "model" || model.Created != 123 || model.OwnedBy != "vendor" {
		t.Fatalf("upstream identity fields = %+v", model)
	}
	if model.Label != "Model A" || model.Context != 8192 || model.ContextWindow != 8192 || model.Output != 2048 {
		t.Fatalf("catalog metadata fields = %+v", model)
	}
	if len(model.Caps) != 1 || model.Caps[0] != "toolcall" {
		t.Fatalf("capabilities = %v", model.Caps)
	}
}

func TestFetchModelInfoKeepsProviderFilterOutsideBackend(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, \`{"data":[{"id":"model-a"},{"id":"model-b"}]}\`)
	}))
	defer server.Close()

	infos, err := fetchModelInfo(Provider{ID: "test", BaseURL: server.URL, ModelFilter: "model-b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].ID != "model-b" {
		t.Fatalf("filtered models = %+v, want only model-b", infos)
	}
}
