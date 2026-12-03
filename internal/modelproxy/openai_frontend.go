// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// decodeOpenAIChatRequest converts the public Chat Completions request into the
// transport-independent backend invocation. Unknown OpenAI-compatible fields
// are retained in namespaced extension bags at their original nesting level.
func decodeOpenAIChatRequest(body []byte) (Invocation, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var wire openAIChatRequest
	if err := decoder.Decode(&wire); err != nil {
		return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat request", Cause: err}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat request: multiple JSON values"}
		}
		return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat request trailer", Cause: err}
	}
	if strings.TrimSpace(wire.Model) == "" {
		return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "model is required"}
	}

	var raw struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat request fields", Cause: err}
	}
	known := []string{
		"model", "messages", "tools", "stream", "max_tokens", "max_completion_tokens",
		"temperature", "top_p", "stop", "seed", "n", "frequency_penalty",
		"presence_penalty", "logit_bias", "user", "response_format", "logprobs",
		"top_logprobs", "stream_options", "reasoning_effort", "parallel_tool_calls",
		"service_tier", "store", "metadata",
	}
	extensions, err := decodeOpenAIExtensions(body, known...)
	if err != nil {
		return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat request extensions", Cause: err}
	}
	inv := Invocation{
		Model: wire.Model,
		Options: GenerationOptions{
			MaxOutputTokens: wire.MaxTokens, MaxCompletionTokens: wire.MaxCompletionTokens,
			Temperature: wire.Temperature, TopP: wire.TopP, Stop: append([]string(nil), wire.Stop...),
			Seed: wire.Seed, N: wire.N, FrequencyPenalty: wire.FrequencyPenalty,
			PresencePenalty: wire.PresencePenalty, LogitBias: wire.LogitBias, User: wire.User,
			ResponseFormat: wire.ResponseFormat, Logprobs: wire.Logprobs, TopLogprobs: wire.TopLogprobs,
			StreamOptions: wire.StreamOptions, ReasoningEffort: wire.ReasoningEffort,
			ParallelToolCalls: wire.ParallelToolCalls, ServiceTier: wire.ServiceTier,
			Store: wire.Store, Metadata: wire.Metadata,
		},
		Extensions: extensions,
	}
	if choice, ok := decodeOpenAIToolChoice(wire.ToolChoice); ok {
		inv.Options.ToolChoice = choice
		delete(inv.Extensions[ExtensionNamespaceOpenAICompatible], "tool_choice")
	}

	for _, rawMessage := range raw.Messages {
		var message struct {
			Role       string            `json:"role"`
			Name       string            `json:"name"`
			Content    json.RawMessage   `json:"content"`
			ToolCallID string            `json:"tool_call_id"`
			ToolCalls  []openAIToolCall  `json:"tool_calls"`
		}
		if err := json.Unmarshal(rawMessage, &message); err != nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat message", Cause: err}
		}
		messageExtensions, err := decodeOpenAIExtensions(rawMessage, "role", "name", "content", "tool_call_id", "tool_calls")
		if err != nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat message extensions", Cause: err}
		}
		parts, err := decodeOpenAIInputContent(message.Content)
		if err != nil {
			return Invocation{}, false, err
		}
		backendMessage := BackendMessage{
			Role: message.Role, Name: message.Name, ToolCallID: message.ToolCallID,
			Parts: parts, Extensions: messageExtensions,
		}
		for _, call := range message.ToolCalls {
			backendMessage.ToolCalls = append(backendMessage.ToolCalls, ToolCall{
				ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments,
				Extensions: call.Extensions, FunctionExtensions: call.Function.Extensions,
			})
		}
		inv.Messages = append(inv.Messages, backendMessage)
	}

	for _, rawTool := range raw.Tools {
		var tool struct {
			Type     string          `json:"type"`
			Function json.RawMessage `json:"function"`
		}
		if err := json.Unmarshal(rawTool, &tool); err != nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat tool", Cause: err}
		}
		if tool.Type != "" && tool.Type != "function" {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: fmt.Sprintf("unsupported chat tool type %q", tool.Type)}
		}
		var function openAIToolDefinition
		functionDecoder := json.NewDecoder(bytes.NewReader(tool.Function))
		functionDecoder.UseNumber()
		if err := functionDecoder.Decode(&function); err != nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat tool function", Cause: err}
		}
		functionExtensions, err := decodeOpenAIExtensions(tool.Function, "name", "description", "parameters")
		if err != nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat tool function extensions", Cause: err}
		}
		toolExtensions, err := decodeOpenAIExtensions(rawTool, "type", "function")
		if err != nil {
			return Invocation{}, false, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat tool extensions", Cause: err}
		}
		inv.Tools = append(inv.Tools, ToolDefinition{
			Type: "function", Name: function.Name, Description: function.Description,
			Parameters: function.Parameters, Extensions: functionExtensions, ToolExtensions: toolExtensions,
		})
	}
	return inv, wire.Stream, nil
}

func decodeOpenAIToolChoice(value any) (*ToolChoice, bool) {
	switch choice := value.(type) {
	case string:
		switch choice {
		case "auto", "none", "required":
			return &ToolChoice{Mode: choice}, true
		}
	case map[string]any:
		typeName, _ := choice["type"].(string)
		function, _ := choice["function"].(map[string]any)
		name, _ := function["name"].(string)
		if (typeName == "" || typeName == "function") && name != "" {
			return &ToolChoice{Mode: "function", Name: name}, true
		}
	}
	return nil, false
}

func decodeOpenAIInputContent(raw json.RawMessage) ([]InputPart, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []InputPart{{Kind: PartText, Text: text}}, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(raw, &rawParts); err != nil {
		return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat message content", Cause: err}
	}
	parts := make([]InputPart, 0, len(rawParts))
	for _, rawPart := range rawParts {
		var part struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			ImageURL json.RawMessage `json:"image_url"`
		}
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat content part", Cause: err}
		}
		extensions, err := decodeOpenAIExtensions(rawPart, "type", "text")
		if err != nil {
			return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode chat content-part extensions", Cause: err}
		}
		switch part.Type {
		case "text":
			parts = append(parts, InputPart{Kind: PartText, Text: part.Text, Extensions: extensions})
		case "image_url":
			var imageURL struct {
				URL string `json:"url"`
			}
			if len(part.ImageURL) > 0 {
				if err := json.Unmarshal(part.ImageURL, &imageURL); err != nil {
					return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "decode image URL", Cause: err}
				}
			}
			parts = append(parts, InputPart{Kind: PartImage, URI: imageURL.URL, Extensions: extensions})
		default:
			if part.Type == "" {
				return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "content part type is required"}
			}
			kind := PartKind(part.Type)
			switch part.Type {
			case "audio", "input_audio":
				kind = PartAudio
			case "video", "video_url":
				kind = PartVideo
			case "file":
				kind = PartFile
			}
			if extensions == nil {
				extensions = make(ExtensionBag)
			}
			if extensions[ExtensionNamespaceOpenAICompatible] == nil {
				extensions[ExtensionNamespaceOpenAICompatible] = make(map[string]any)
			}
			extensions[ExtensionNamespaceOpenAICompatible]["type"] = part.Type
			parts = append(parts, InputPart{Kind: kind, Extensions: extensions})
		}
	}
	return parts, nil
}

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
