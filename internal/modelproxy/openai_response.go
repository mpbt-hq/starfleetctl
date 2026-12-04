// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import "encoding/json"

// encodeOpenAIChatResponse converts a normalized backend response back into
// the OpenAI Chat Completions wire shape, preserving namespaced extensions.
func encodeOpenAIChatResponse(response BackendResponse) ([]byte, error) {
	root := make(map[string]any)
	if response.ID != "" {
		root["id"] = response.ID
	}
	if response.Object != "" {
		root["object"] = response.Object
	}
	if response.Created != 0 {
		root["created"] = response.Created
	}
	if response.Model != "" {
		root["model"] = response.Model
	}
	if response.SystemFingerprint != "" {
		root["system_fingerprint"] = response.SystemFingerprint
	}
	if response.ServiceTier != "" {
		root["service_tier"] = response.ServiceTier
	}
	choices := response.Choices
	if len(choices) == 0 && (len(response.Parts) > 0 || response.FinishReason != "") {
		choices = []BackendChoice{{Index: 0, Parts: response.Parts, FinishReason: response.FinishReason}}
	}
	wireChoices := make([]any, 0, len(choices))
	for _, choice := range choices {
		message := map[string]any{"role": "assistant"}
		content, err := encodeOpenAIOutputContent(choice.Parts)
		if err != nil {
			return nil, err
		}
		if content != nil {
			message["content"] = content
		}
		if choice.Refusal != "" {
			message["refusal"] = choice.Refusal
		}
		var toolCalls []any
		for _, part := range choice.Parts {
			if part.Kind != PartToolCall || part.ToolCall == nil {
				continue
			}
			toolCalls = append(toolCalls, encodeOpenAIToolCall(*part.ToolCall))
		}
		if len(toolCalls) > 0 {
			message["tool_calls"] = toolCalls
		}
		mergeOpenAIExtensionMap(message, choice.MessageExtensions)
		wireChoice := map[string]any{
			"index": choice.Index, "finish_reason": choice.FinishReason, "message": message,
		}
		if choice.Logprobs != nil {
			wireChoice["logprobs"] = choice.Logprobs
		}
		mergeOpenAIExtensionMap(wireChoice, choice.Extensions)
		wireChoices = append(wireChoices, wireChoice)
	}
	root["choices"] = wireChoices
	if response.Usage.InputTokens != 0 || response.Usage.OutputTokens != 0 ||
		response.Usage.TotalTokens != 0 || len(response.Usage.Extensions) > 0 {
		usage := map[string]any{
			"prompt_tokens": response.Usage.InputTokens,
			"completion_tokens": response.Usage.OutputTokens,
			"total_tokens": response.Usage.TotalTokens,
		}
		mergeOpenAIExtensionMap(usage, response.Usage.Extensions)
		root["usage"] = usage
	}
	mergeOpenAIExtensionMap(root, response.Extensions)
	return json.Marshal(root)
}

func encodeOpenAIOutputContent(parts []ResponsePart) (any, error) {
	var content []any
	for _, part := range parts {
		if part.Kind == PartToolCall {
			continue
		}
		item := make(map[string]any)
		switch part.Kind {
		case PartText:
			item["type"] = "text"
			item["text"] = part.Text
		case PartImage:
			item["type"] = "image_url"
			if imageURL, ok := part.Extensions[ExtensionNamespaceOpenAICompatible]["image_url"]; ok {
				item["image_url"] = imageURL
			} else {
				item["image_url"] = map[string]any{"url": part.URI}
			}
		case PartAudio, PartVideo, PartFile:
			typeName := string(part.Kind)
			if value, ok := part.Extensions[ExtensionNamespaceOpenAICompatible]["type"].(string); ok && value != "" {
				typeName = value
			}
			item["type"] = typeName
		default:
			item["type"] = string(part.Kind)
		}
		mergeOpenAIExtensionMap(item, part.Extensions)
		content = append(content, item)
	}
	if len(content) == 0 {
		return nil, nil
	}
	if len(content) == 1 {
		if text, ok := content[0].(map[string]any); ok && text["type"] == "text" && len(text) == 2 {
			return text["text"], nil
		}
	}
	return content, nil
}

func encodeOpenAIToolCall(call ToolCall) map[string]any {
	function := map[string]any{"name": call.Name, "arguments": call.Arguments}
	mergeOpenAIExtensionMap(function, call.FunctionExtensions)
	wire := map[string]any{"id": call.ID, "type": "function", "function": function}
	mergeOpenAIExtensionMap(wire, call.Extensions)
	return wire
}

func mergeOpenAIExtensionMap(destination map[string]any, extensions ExtensionBag) {
	for key, value := range extensions[ExtensionNamespaceOpenAICompatible] {
		if _, exists := destination[key]; !exists {
			destination[key] = value
		}
	}
}
