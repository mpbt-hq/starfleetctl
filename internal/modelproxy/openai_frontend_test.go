// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestDecodeOpenAIChatRequestPreservesOptionsAndNestedExtensions(t *testing.T) {
	body := []byte(`{
		"model":"provider/model-a",
		"stream":true,
		"max_completion_tokens":256,
		"temperature":0.25,
		"n":2,
		"frequency_penalty":0.3,
		"response_format":{"type":"json_object"},
		"tool_choice":{"type":"function","function":{"name":"lookup"}},
		"vendor_root":{"large":9007199254740993},
		"messages":[
			{"role":"user","content":[
				{"type":"text","text":"hello","vendor_part":true},
				{"type":"image_url","image_url":{"url":"https://example.invalid/a.png","detail":"high"}},
				{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}
			],"vendor_message":"preserved"},
			{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{
				"name":"lookup","arguments":"{}","vendor_function":true
			}}]}
		],
		"tools":[{"type":"function","vendor_tool":"outer","function":{
			"name":"lookup","description":"lookup item","parameters":{"type":"object"},
			"vendor_function_definition":true
		}}]
	}`)
	inv, streaming, err := decodeOpenAIChatRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	if !streaming || inv.Model != "provider/model-a" || inv.Options.MaxCompletionTokens != 256 ||
		inv.Options.N == nil || *inv.Options.N != 2 || inv.Options.FrequencyPenalty == nil ||
		*inv.Options.FrequencyPenalty != 0.3 || inv.Options.ToolChoice == nil ||
		inv.Options.ToolChoice.Mode != "function" || inv.Options.ToolChoice.Name != "lookup" {
		t.Fatalf("decoded invocation = %+v, streaming=%v", inv, streaming)
	}
	rootExtra := inv.Extensions[ExtensionNamespaceOpenAICompatible]["vendor_root"].(map[string]any)
	if rootExtra["large"] != json.Number("9007199254740993") {
		t.Fatalf("root extension number = %#v", rootExtra["large"])
	}
	if len(inv.Messages) != 2 || inv.Messages[0].Extensions[ExtensionNamespaceOpenAICompatible]["vendor_message"] != "preserved" {
		t.Fatalf("decoded messages = %+v", inv.Messages)
	}
	parts := inv.Messages[0].Parts
	if len(parts) != 3 || parts[0].Kind != PartText || parts[1].Kind != PartImage ||
		parts[1].URI != "https://example.invalid/a.png" || parts[2].Kind != PartAudio {
		t.Fatalf("decoded input parts = %+v", parts)
	}
	imageURL := parts[1].Extensions[ExtensionNamespaceOpenAICompatible]["image_url"].(map[string]any)
	if imageURL["detail"] != "high" {
		t.Fatalf("image detail extension = %#v", imageURL)
	}
	if parts[2].Extensions[ExtensionNamespaceOpenAICompatible]["type"] != "input_audio" {
		t.Fatalf("audio type extension = %+v", parts[2].Extensions)
	}
	call := inv.Messages[1].ToolCalls[0]
	if call.FunctionExtensions[ExtensionNamespaceOpenAICompatible]["vendor_function"] != true {
		t.Fatalf("tool-call function extension = %+v", call.FunctionExtensions)
	}
	if len(inv.Tools) != 1 || inv.Tools[0].ToolExtensions[ExtensionNamespaceOpenAICompatible]["vendor_tool"] != "outer" ||
		inv.Tools[0].Extensions[ExtensionNamespaceOpenAICompatible]["vendor_function_definition"] != true {
		t.Fatalf("decoded tool definition = %+v", inv.Tools)
	}
}

func TestDecodeOpenAIChatRequestPreservesUnsupportedToolChoice(t *testing.T) {
	body := []byte(`{"model":"model-a","tool_choice":{"type":"vendor_mode","vendor":true}}`)
	inv, _, err := decodeOpenAIChatRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	choice := inv.Extensions[ExtensionNamespaceOpenAICompatible]["tool_choice"].(map[string]any)
	if choice["type"] != "vendor_mode" || choice["vendor"] != true {
		t.Fatalf("tool_choice extension = %#v", choice)
	}
}

func TestOpenAIInputContentRoundTripsImageDetailAndAudioPayload(t *testing.T) {
	parts, err := decodeOpenAIInputContent(json.RawMessage(`[
		{"type":"image_url","image_url":{"url":"https://example.invalid/image.png","detail":"high"}},
		{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeOpenAIInputParts(parts)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip []map[string]any
	if err := json.Unmarshal(body, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip[0]["image_url"].(map[string]any)["detail"] != "high" ||
		roundTrip[1]["type"] != "input_audio" ||
		roundTrip[1]["input_audio"].(map[string]any)["data"] != "AAAA" {
		t.Fatalf("round-tripped content = %s", body)
	}
}

func TestEncodeOpenAIChatResponsePreservesChoicesUsageAndExtensions(t *testing.T) {
	response := BackendResponse{
		ID: "resp-1", Object: "chat.completion", Created: 123, Model: "model-a",
		SystemFingerprint: "fp-1", ServiceTier: "flex",
		Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"vendor_root": "root"}},
		Usage: TokenUsage{
			InputTokens: 10, OutputTokens: 4, TotalTokens: 14,
			Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"prompt_tokens_details": map[string]any{"cached_tokens": 7}}},
		},
		Choices: []BackendChoice{
			{
				Index: 0, FinishReason: "stop", Refusal: "policy",
				Logprobs: map[string]any{"content": []any{}},
				Parts: []ResponsePart{
					{Kind: PartText, Text: "hello"},
					{Kind: PartImage, URI: "https://example.invalid/out.png"},
				},
				MessageExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"vendor_message": true}},
				Extensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"vendor_choice": "first"}},
			},
			{
				Index: 1, FinishReason: "tool_calls",
				Parts: []ResponsePart{{Kind: PartToolCall, ToolCall: &ToolCall{
					ID: "call-2", Name: "lookup", Arguments: "{}",
					FunctionExtensions: ExtensionBag{ExtensionNamespaceOpenAICompatible: {"vendor_function": true}},
				}}},
			},
		},
	}
	body, err := encodeOpenAIChatResponse(response)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var wire map[string]any
	if err := decoder.Decode(&wire); err != nil {
		t.Fatal(err)
	}
	if wire["vendor_root"] != "root" || wire["system_fingerprint"] != "fp-1" || wire["service_tier"] != "flex" {
		t.Fatalf("response root = %#v", wire)
	}
	usage := wire["usage"].(map[string]any)
	if usage["prompt_tokens_details"].(map[string]any)["cached_tokens"] != json.Number("7") {
		t.Fatalf("usage details = %#v", usage)
	}
	choices := wire["choices"].([]any)
	if len(choices) != 2 {
		t.Fatalf("choice count = %d", len(choices))
	}
	first := choices[0].(map[string]any)
	message := first["message"].(map[string]any)
	if first["vendor_choice"] != "first" || message["vendor_message"] != true ||
		message["refusal"] != "policy" || first["logprobs"] == nil {
		t.Fatalf("first choice = %#v", first)
	}
	second := choices[1].(map[string]any)
	toolCalls := second["message"].(map[string]any)["tool_calls"].([]any)
	function := toolCalls[0].(map[string]any)["function"].(map[string]any)
	if function["vendor_function"] != true {
		t.Fatalf("tool function = %#v", function)
	}
}

func TestDecodeOpenAIChatRequestAcceptsStopStringAndArray(t *testing.T) {
	cases := []struct {
		name string
		stop string
		want []string
	}{
		{name: "string", stop: `"END"`, want: []string{"END"}},
		{name: "array", stop: `["END","STOP"]`, want: []string{"END", "STOP"}},
		{name: "null", stop: `null`, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"model-a","messages":[{"role":"user","content":"hello"}],"stop":` + tc.stop + `}`)
			inv, _, err := decodeOpenAIChatRequest(body)
			if err != nil {
				t.Fatal(err)
			}
			if len(inv.Options.Stop) != len(tc.want) {
				t.Fatalf("stop values = %#v, want %#v", inv.Options.Stop, tc.want)
			}
			for i := range tc.want {
				if inv.Options.Stop[i] != tc.want[i] {
					t.Fatalf("stop values = %#v, want %#v", inv.Options.Stop, tc.want)
				}
			}
		})
	}
}

func TestDecodeOpenAIChatRequestPreservesToolSchemaNumbers(t *testing.T) {
	body := []byte(`{"model":"model-a","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993}}}}}]}`)
	inv, _, err := decodeOpenAIChatRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	properties := inv.Tools[0].Parameters["properties"].(map[string]any)
	limit := properties["limit"].(map[string]any)
	if limit["maximum"] != json.Number("9007199254740993") {
		t.Fatalf("tool schema maximum = %#v, want lossless json.Number", limit["maximum"])
	}
	request, err := openAIRequest(inv, false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var wire map[string]any
	if err := decoder.Decode(&wire); err != nil {
		t.Fatal(err)
	}
	tools := wire["tools"].([]any)
	function := tools[0].(map[string]any)["function"].(map[string]any)
	properties = function["parameters"].(map[string]any)["properties"].(map[string]any)
	limit = properties["limit"].(map[string]any)
	if limit["maximum"] != json.Number("9007199254740993") {
		t.Fatalf("encoded tool schema maximum = %#v, want lossless json.Number", limit["maximum"])
	}
}
