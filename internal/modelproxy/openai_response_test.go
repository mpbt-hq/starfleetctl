// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
)

func TestOpenAIBackendPreservesResponseMetadataAndAllChoices(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"resp-multi",
			"object":"chat.completion",
			"created":123,
			"model":"model-a",
			"system_fingerprint":"fp-1",
			"service_tier":"default",
			"provider_extra":{"large":9007199254740993},
			"choices":[
				{
					"index":0,
					"finish_reason":"stop",
					"logprobs":{"content":[]},
					"message":{
						"content":[
							{"type":"text","text":"first"},
							{"type":"image_url","image_url":{"url":"https://example.invalid/image.png"}},
							{"type":"audio","audio":{"id":"audio-1","transcript":"spoken"}}
						],
						"refusal":"policy refusal",
						"vendor_message":{"flag":true}
					}
				},
				{
					"index":1,
					"finish_reason":"length",
					"message":{
						"content":"second",
						"tool_calls":[{"id":"call-2","type":"function","function":{"name":"lookup","arguments":"{}"},"provider_call":{"trace":"call-extra"}}]
					},
					"vendor_choice":{"rank":2}
				}
			],
			"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}
		}`)
	}))
	response, err := backend.Invoke(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	if response.ID != "resp-multi" || response.Created != 123 || response.Object != "chat.completion" ||
		response.SystemFingerprint != "fp-1" || response.ServiceTier != "default" {
		t.Fatalf("response metadata = %+v", response)
	}
	if response.Metadata["system_fingerprint"] != "fp-1" || response.Metadata["service_tier"] != "default" {
		t.Fatalf("metadata map = %+v", response.Metadata)
	}
	if len(response.Choices) != 2 {
		t.Fatalf("choice count = %d, want 2", len(response.Choices))
	}
	first := response.Choices[0]
	if first.Index != 0 || first.FinishReason != "stop" || first.Refusal != "policy refusal" || len(first.Parts) != 3 {
		t.Fatalf("first choice = %+v", first)
	}
	if first.Parts[0].Kind != PartText || first.Parts[0].Text != "first" ||
		first.Parts[1].Kind != PartImage || first.Parts[1].URI != "https://example.invalid/image.png" ||
		first.Parts[2].Kind != PartAudio || first.Parts[2].Extensions[ExtensionNamespaceOpenAICompatible]["audio"] == nil {
		t.Fatalf("first choice parts = %+v", first.Parts)
	}
	if first.MessageExtensions[ExtensionNamespaceOpenAICompatible]["vendor_message"] == nil {
		t.Fatalf("message extension missing: %+v", first.MessageExtensions)
	}
	if _, ok := first.Logprobs.(map[string]any); !ok {
		t.Fatalf("logprobs = %#v, want object", first.Logprobs)
	}
	second := response.Choices[1]
	if second.Index != 1 || second.FinishReason != "length" || len(second.Parts) != 2 ||
		second.Parts[1].Kind != PartToolCall || second.Parts[1].ToolCall.Name != "lookup" ||
		second.Parts[1].ToolCall.Extensions[ExtensionNamespaceOpenAICompatible]["provider_call"] == nil {
		t.Fatalf("second choice = %+v", second)
	}
	if second.Extensions[ExtensionNamespaceOpenAICompatible]["vendor_choice"] == nil {
		t.Fatalf("choice extension missing: %+v", second.Extensions)
	}
	extra, ok := response.Extensions[ExtensionNamespaceOpenAICompatible]["provider_extra"].(map[string]any)
	if !ok || extra["large"] != json.Number("9007199254740993") {
		t.Fatalf("response extension = %#v, want lossless large number", response.Extensions)
	}
	if response.FinishReason != "stop" || len(response.Parts) != len(first.Parts) {
		t.Fatalf("single-choice compatibility aliases = %+v", response)
	}
}

func TestOpenAIBackendStreamPreservesChoiceIndicesAndSSEMetadata(t *testing.T) {
	backend := newTestOpenAIBackend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": keepalive\r\n")
		fmt.Fprint(w, "event: completion\r\nid: evt-1\r\nretry: 1500\r\n")
		fmt.Fprint(w, "data: {\"id\":\"stream-multi\",\"model\":\"model-a\",\"created\":456,\"object\":\"chat.completion.chunk\",\"system_fingerprint\":\"fp-stream\",\"service_tier\":\"flex\",\"provider_chunk\":{\"mode\":\"x\"},\"choices\":[{\"index\":2,\"delta\":{\"vendor_delta\":{\"phase\":\"delta\"},\"content\":[{\"type\":\"text\",\"text\":\"hi\"},{\"type\":\"image_url\",\"image_url\":{\"url\":\"https://example.invalid/frame.png\"}}],\"tool_calls\":[{\"index\":1,\"id\":\"call-2\",\"provider_call_delta\":{\"trace\":\"delta-call\"},\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]}},{\"index\":0,\"delta\":{\"content\":\"zero\"}}]}\r\n\r\n")
		fmt.Fprint(w, "event: finish\r\nid: evt-2\r\n")
		fmt.Fprint(w, "data: {\"provider_finish_chunk\":{\"mode\":\"last\"},\"choices\":[{\"index\":2,\"finish_reason\":\"tool_calls\",\"vendor_choice_finish\":{\"rank\":2},\"logprobs\":{\"content\":[{\"token\":\"hi\"}]}},{\"index\":0,\"finish_reason\":\"stop\"}]}\r\n\r\n")
		fmt.Fprint(w, "id: evt-done\r\ndata: [DONE]\r\n\r\n")
	}))
	stream, err := backend.Stream(context.Background(), Invocation{Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var started *StreamStarted
	var contents []StreamContentDelta
	var toolCalls []StreamToolCallDelta
	var completed *StreamCompleted
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch value := event.(type) {
		case StreamStarted:
			copy := value
			started = &copy
		case StreamContentDelta:
			contents = append(contents, value)
		case StreamToolCallDelta:
			toolCalls = append(toolCalls, value)
		case StreamCompleted:
			copy := value
			completed = &copy
		}
	}
	if started == nil || started.ID != "stream-multi" || started.Created != 456 ||
		started.SystemFingerprint != "fp-stream" || started.ServiceTier != "flex" {
		t.Fatalf("stream start metadata = %+v", started)
	}
	if started.Frame.Event != "completion" || started.Frame.ID != "evt-1" || started.Frame.Retry != "1500" ||
		started.Extensions[ExtensionNamespaceOpenAICompatible]["provider_chunk"] == nil {
		t.Fatalf("stream start frame/extensions = %+v", started)
	}
	if len(contents) != 3 || contents[0].Index != 2 || contents[1].Index != 2 ||
		contents[2].Index != 0 || contents[1].Part.Kind != PartImage ||
		contents[0].Extensions[ExtensionNamespaceOpenAICompatible]["vendor_delta"] == nil {
		t.Fatalf("content choice indices/parts/extensions = %+v", contents)
	}
	if len(toolCalls) != 1 || toolCalls[0].ChoiceIndex != 2 || toolCalls[0].Index != 1 ||
		toolCalls[0].Extensions[ExtensionNamespaceOpenAICompatible]["vendor_delta"] == nil ||
		toolCalls[0].Extensions[ExtensionNamespaceOpenAICompatible]["provider_call_delta"] == nil {
		t.Fatalf("tool-call indices/extensions = %+v", toolCalls)
	}
	if completed == nil || completed.FinishReason != "stop" || len(completed.Choices) != 2 ||
		completed.Choices[0].Index != 0 || completed.Choices[0].FinishReason != "stop" ||
		completed.Choices[1].Index != 2 || completed.Choices[1].FinishReason != "tool_calls" {
		t.Fatalf("stream completion choices = %+v", completed)
	}
	if completed.Choices[1].Extensions[ExtensionNamespaceOpenAICompatible]["vendor_choice_finish"] == nil ||
		completed.Choices[1].Extensions[ExtensionNamespaceOpenAICompatible]["logprobs"] == nil ||
		completed.Extensions[ExtensionNamespaceOpenAICompatible]["provider_finish_chunk"] == nil ||
		completed.Frame.ID != "evt-done" {
		t.Fatalf("completion extensions/frame = %+v", completed)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after completion = %v, want EOF", err)
	}
}
