// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

type openAIChatRequest struct {
	Model               string          `json:"model"`
	Messages            []openAIMessage `json:"messages"`
	Tools               []openAITool    `json:"tools,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	MaxTokens           int             `json:"max_tokens,omitempty"`
	MaxCompletionTokens int             `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                openAIStop        `json:"stop,omitempty"`
	Seed                *int64          `json:"seed,omitempty"`
	N                   *int            `json:"n,omitempty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty     *float64        `json:"presence_penalty,omitempty"`
	LogitBias           map[string]int  `json:"logit_bias,omitempty"`
	User                string          `json:"user,omitempty"`
	ResponseFormat      map[string]any  `json:"response_format,omitempty"`
	Logprobs            *bool           `json:"logprobs,omitempty"`
	TopLogprobs         *int            `json:"top_logprobs,omitempty"`
	StreamOptions       map[string]any  `json:"stream_options,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	ToolChoice          any             `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
	ServiceTier         string          `json:"service_tier,omitempty"`
	Store               *bool           `json:"store,omitempty"`
	Metadata            map[string]any  `json:"metadata,omitempty"`
}


type openAIStop []string

func (s *openAIStop) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		*s = nil
		return nil
	}
	var values []string
	if err := json.Unmarshal(data, &values); err == nil {
		*s = openAIStop(values)
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err == nil {
		*s = openAIStop{value}
		return nil
	}
	return fmt.Errorf("stop must be a string or an array of strings")
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Name       string           `json:"name,omitempty"`
	Content    any              `json:"content,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	Extensions ExtensionBag     `json:"-"`
}

func (m openAIMessage) MarshalJSON() ([]byte, error) {
	type plain openAIMessage
	body, err := json.Marshal(plain(m))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, m.Extensions)
}

type openAIContentPart struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	ImageURL   *openAIImageURL `json:"image_url,omitempty"`
	Extensions ExtensionBag    `json:"-"`
}

func (p openAIContentPart) MarshalJSON() ([]byte, error) {
	type plain openAIContentPart
	body, err := json.Marshal(plain(p))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, p.Extensions)
}

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAITool struct {
	Type       string              `json:"type"`
	Function   openAIToolDefinition `json:"function"`
	Extensions ExtensionBag        `json:"-"`
}

func (t openAITool) MarshalJSON() ([]byte, error) {
	type plain openAITool
	body, err := json.Marshal(plain(t))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, t.Extensions)
}

type openAIToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Extensions  ExtensionBag   `json:"-"`
}

func (t openAIToolDefinition) MarshalJSON() ([]byte, error) {
	type plain openAIToolDefinition
	body, err := json.Marshal(plain(t))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, t.Extensions)
}

type openAIToolCall struct {
	ID         string             `json:"id,omitempty"`
	Type       string             `json:"type,omitempty"`
	Index      int                `json:"index,omitempty"`
	Function   openAIFunctionCall `json:"function"`
	Extensions ExtensionBag       `json:"-"`
}

func (c openAIToolCall) MarshalJSON() ([]byte, error) {
	type plain openAIToolCall
	body, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, c.Extensions)
}

func (c *openAIToolCall) UnmarshalJSON(data []byte) error {
	type plain openAIToolCall
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extensions, err := decodeOpenAIExtensions(data, "id", "type", "index", "function")
	if err != nil {
		return err
	}
	*c = openAIToolCall(decoded)
	c.Extensions = extensions
	return nil
}

type openAIFunctionCall struct {
	Name       string       `json:"name,omitempty"`
	Arguments  string       `json:"arguments,omitempty"`
	Extensions ExtensionBag `json:"-"`
}

func (f openAIFunctionCall) MarshalJSON() ([]byte, error) {
	type plain openAIFunctionCall
	body, err := json.Marshal(plain(f))
	if err != nil {
		return nil, err
	}
	return mergeOpenAIExtensionObject(body, f.Extensions)
}

func (f *openAIFunctionCall) UnmarshalJSON(data []byte) error {
	type plain openAIFunctionCall
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extensions, err := decodeOpenAIExtensions(data, "name", "arguments")
	if err != nil {
		return err
	}
	*f = openAIFunctionCall(decoded)
	f.Extensions = extensions
	return nil
}

func mergeOpenAIExtensionObject(body []byte, extensions ExtensionBag, reservedKeys ...string) ([]byte, error) {
	values := extensions[ExtensionNamespaceOpenAICompatible]
	if len(values) == 0 {
		return body, nil
	}
	reserved := make(map[string]struct{}, len(reservedKeys))
	for _, key := range reservedKeys {
		reserved[key] = struct{}{}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	for key, value := range values {
		if _, blocked := reserved[key]; blocked {
			continue
		}
		if _, exists := fields[key]; exists {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("modelproxy: encode OpenAI extension %q: %w", key, err)
		}
		fields[key] = encoded
	}
	return json.Marshal(fields)
}

func encodeOpenAIToolChoice(choice *ToolChoice) (any, error) {
	if choice == nil {
		return nil, nil
	}
	switch choice.Mode {
	case "auto", "none", "required":
		if choice.Name != "" {
			return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "tool choice name is only valid for function mode"}
		}
		return choice.Mode, nil
	case "function":
		if strings.TrimSpace(choice.Name) == "" {
			return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "function tool choice requires a name"}
		}
		return map[string]any{
			"type": "function",
			"function": map[string]string{"name": choice.Name},
		}, nil
	default:
		return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: fmt.Sprintf("unsupported tool choice mode %q", choice.Mode)}
	}
}

func openAIRequest(inv Invocation, stream bool) (openAIChatRequest, error) {
	if strings.TrimSpace(inv.Model) == "" {
		return openAIChatRequest{}, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "model is required"}
	}
	toolChoice, err := encodeOpenAIToolChoice(inv.Options.ToolChoice)
	if err != nil {
		return openAIChatRequest{}, err
	}
	out := openAIChatRequest{
		Model: inv.Model, Stream: stream, MaxTokens: inv.Options.MaxOutputTokens,
		MaxCompletionTokens: inv.Options.MaxCompletionTokens,
		Temperature: inv.Options.Temperature, TopP: inv.Options.TopP,
		Stop: openAIStop(append([]string(nil), inv.Options.Stop...)), Seed: inv.Options.Seed,
		N: inv.Options.N, FrequencyPenalty: inv.Options.FrequencyPenalty,
		PresencePenalty: inv.Options.PresencePenalty, LogitBias: inv.Options.LogitBias,
		User: inv.Options.User, ResponseFormat: inv.Options.ResponseFormat,
		Logprobs: inv.Options.Logprobs, TopLogprobs: inv.Options.TopLogprobs,
		StreamOptions: inv.Options.StreamOptions, ReasoningEffort: inv.Options.ReasoningEffort,
		ToolChoice: toolChoice, ParallelToolCalls: inv.Options.ParallelToolCalls,
		ServiceTier: inv.Options.ServiceTier, Store: inv.Options.Store, Metadata: inv.Options.Metadata,
	}
	for _, message := range inv.Messages {
		wire := openAIMessage{Role: message.Role, Name: message.Name, ToolCallID: message.ToolCallID, Extensions: message.Extensions}
		for _, call := range message.ToolCalls {
			wire.ToolCalls = append(wire.ToolCalls, openAIToolCall{
				ID: call.ID, Type: "function", Extensions: call.Extensions,
				Function: openAIFunctionCall{
					Name: call.Name, Arguments: call.Arguments, Extensions: call.FunctionExtensions,
				},
			})
		}
		content, err := encodeOpenAIInputParts(message.Parts)
		if err != nil {
			return openAIChatRequest{}, err
		}
		wire.Content = content
		out.Messages = append(out.Messages, wire)
	}
	for _, tool := range inv.Tools {
		typeName := tool.Type
		if typeName == "" {
			typeName = "function"
		}
		out.Tools = append(out.Tools, openAITool{
			Type: typeName, Extensions: tool.ToolExtensions,
			Function: openAIToolDefinition{
				Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters,
				Extensions: tool.Extensions,
			},
		})
	}
	return out, nil
}

func encodeOpenAIInputParts(parts []InputPart) (any, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	if len(parts) == 1 && parts[0].Kind == PartText && len(parts[0].Extensions[ExtensionNamespaceOpenAICompatible]) == 0 {
		return parts[0].Text, nil
	}
	encoded := make([]openAIContentPart, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case PartText:
			encoded = append(encoded, openAIContentPart{Type: "text", Text: part.Text, Extensions: part.Extensions})
		case PartImage:
			if _, ok := part.Extensions[ExtensionNamespaceOpenAICompatible]["image_url"]; ok {
				encoded = append(encoded, openAIContentPart{Type: "image_url", Extensions: part.Extensions})
				continue
			}
			imageURL := part.URI
			if imageURL == "" && len(part.Data) > 0 && part.MIMEType != "" {
				imageURL = "data:" + part.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(part.Data)
			}
			if imageURL == "" {
				return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: "image part requires a URI or data with MIME type"}
			}
			encoded = append(encoded, openAIContentPart{Type: "image_url", ImageURL: &openAIImageURL{URL: imageURL}, Extensions: part.Extensions})
		default:
			values := part.Extensions[ExtensionNamespaceOpenAICompatible]
			if len(values) == 0 {
				return nil, ProviderError{Kind: ProviderErrorInvalidRequest, Message: fmt.Sprintf("OpenAI-compatible adapter does not support input part kind %q without an extension payload", part.Kind)}
			}
			typeName := string(part.Kind)
			if value, ok := values["type"].(string); ok && value != "" {
				typeName = value
			}
			encoded = append(encoded, openAIContentPart{Type: typeName, Extensions: part.Extensions})
		}
	}
	return encoded, nil
}

