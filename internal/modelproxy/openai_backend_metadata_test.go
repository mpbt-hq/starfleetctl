// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestOpenAIBackendPreservesUsageDetailsAndToolFunctionExtensions(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				ToolCalls []struct {
					Function map[string]any `json:"function"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if len(request.Messages) != 1 || len(request.Messages[0].ToolCalls) != 1 ||
			request.Messages[0].ToolCalls[0].Function["vendor_function"] != "preserved" {
			t.Errorf("request tool function extension = %#v", request.Messages)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"resp-metadata",
			"model":"model-a",
			"choices":[{"index":0,"finish_reason":"tool_calls","message":{
				"tool_calls":[{"id":"call-1","type":"function","function":{
					"name":"lookup","arguments":"{}","vendor_function":{"flag":true}
				}}]
			}}],
			"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15,
				"prompt_tokens_details":{"cached_tokens":8},
				"completion_tokens_details":{"reasoning_tokens":2}}
		}`)
	}))
	response, err := backend.Invoke(context.Background(), Invocation{
		Model: "model-a",
		Messages: []BackendMessage{{Role: "assistant", ToolCalls: []ToolCall{{
			ID: "call-prev", Name: "lookup", Arguments: "{}",
			FunctionExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"vendor_function": "preserved"}},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Parts) != 1 || response.Parts[0].ToolCall == nil {
		t.Fatalf("response parts = %+v", response.Parts)
	}
	functionExtensions := response.Parts[0].ToolCall.FunctionExtensions[ExtensionNamespaceOpenAICompatible]
	if functionExtensions["vendor_function"] == nil {
		t.Fatalf("response function extensions = %+v", functionExtensions)
	}
	usageExtensions := response.Usage.Extensions[ExtensionNamespaceOpenAICompatible]
	if usageExtensions["prompt_tokens_details"] == nil || usageExtensions["completion_tokens_details"] == nil {
		t.Fatalf("usage extensions = %+v", usageExtensions)
	}
	promptDetails := usageExtensions["prompt_tokens_details"].(map[string]any)
	if promptDetails["cached_tokens"] != json.Number("8") {
		t.Fatalf("cached token details = %#v", promptDetails)
	}
}

func TestOpenAIBackendStreamPreservesUsageDetailsFunctionExtensionsAndLogprobs(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"stream-meta\",\"model\":\"model-a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"logprobs\":{\"content\":[{\"token\":\"hello\"}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\",\"vendor_function\":true}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var contentSeen, toolSeen, usageSeen bool
	for {
		event, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		switch value := event.(type) {
		case StreamContentDelta:
			contentSeen = true
			if value.Logprobs == nil {
				t.Fatal("stream content logprobs were lost")
			}
		case StreamToolCallDelta:
			toolSeen = true
			if value.FunctionExtensions[ExtensionNamespaceOpenAICompatible]["vendor_function"] != true {
				t.Fatalf("stream tool function extensions = %+v", value.FunctionExtensions)
			}
		case StreamUsageUpdate:
			usageSeen = true
			if value.Usage.Extensions[ExtensionNamespaceOpenAICompatible]["prompt_tokens_details"] == nil {
				t.Fatalf("stream usage extensions = %+v", value.Usage.Extensions)
			}
		case StreamCompleted:
			if !contentSeen || !toolSeen || !usageSeen {
				t.Fatalf("missing stream events: content=%v tool=%v usage=%v", contentSeen, toolSeen, usageSeen)
			}
			if len(value.Choices) != 1 || value.Choices[0].Logprobs == nil {
				t.Fatalf("terminal choice lost earlier stream logprobs: %+v", value.Choices)
			}
			return
		}
	}
}
