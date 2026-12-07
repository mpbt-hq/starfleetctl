// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
)

// Invoke performs one non-streaming chat completion.
func (b *OpenAIBackend) Invoke(ctx context.Context, inv Invocation) (BackendResponse, error) {
	body, err := b.marshalChatRequest(inv, false)
	if err != nil {
		return BackendResponse{}, err
	}
	req, err := b.newRequest(ctx, http.MethodPost, "/chat/completions", body, &inv)
	if err != nil {
		return BackendResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		return BackendResponse{}, normalizeTransportError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BackendResponse{}, readProviderHTTPError(resp)
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "read chat completion", Cause: err}
	}
	if providerErr, ok := normalizeOpenAIProviderError(resp.StatusCode, resp.Header, responseBody); ok {
		return BackendResponse{}, providerErr
	}
	var result openAIChatResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode chat completion", Cause: err}
	}
	extensions, err := decodeOpenAIExtensions(responseBody, "id", "model", "created", "object", "system_fingerprint", "service_tier", "choices", "usage")
	if err != nil {
		return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode chat completion extensions", Cause: err}
	}
	out := BackendResponse{
		ID: result.ID, Model: result.Model, Created: result.Created, Object: result.Object,
		SystemFingerprint: result.SystemFingerprint, ServiceTier: result.ServiceTier,
		Usage: normalizeOpenAIUsage(result.Usage), Extensions: extensions,
	}
	out.Metadata = make(map[string]string)
	if result.SystemFingerprint != "" {
		out.Metadata["system_fingerprint"] = result.SystemFingerprint
	}
	if result.ServiceTier != "" {
		out.Metadata["service_tier"] = result.ServiceTier
	}
	for _, rawChoice := range result.Choices {
		var choice openAIChatChoice
		if err := json.Unmarshal(rawChoice, &choice); err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion choice", Cause: err}
		}
		choiceExtensions, err := decodeOpenAIExtensions(rawChoice, "index", "finish_reason", "message", "logprobs")
		if err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion choice extensions", Cause: err}
		}
		var message openAIResponseMessage
		if len(choice.Message) > 0 && !bytes.Equal(choice.Message, []byte("null")) {
			if err := json.Unmarshal(choice.Message, &message); err != nil {
				return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion message", Cause: err}
			}
		}
		messageExtensions, err := decodeOpenAIExtensions(choice.Message, "content", "tool_calls", "refusal")
		if err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion message extensions", Cause: err}
		}
		parts, err := decodeOpenAIContent(message.Content)
		if err != nil {
			return BackendResponse{}, err
		}
		for _, call := range message.ToolCalls {
			parts = append(parts, ResponsePart{Kind: PartToolCall, ToolCall: &ToolCall{
				ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments,
				Extensions: call.Extensions, FunctionExtensions: call.Function.Extensions,
			}})
		}
		logprobs, err := decodeOpenAIValue(choice.Logprobs)
		if err != nil {
			return BackendResponse{}, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion logprobs", Cause: err}
		}
		out.Choices = append(out.Choices, BackendChoice{
			Index: choice.Index, Parts: parts, FinishReason: choice.FinishReason,
			Refusal: message.Refusal, Logprobs: logprobs,
			Extensions: choiceExtensions, MessageExtensions: messageExtensions,
		})
	}
	if len(out.Choices) > 0 {
		out.Parts = append(out.Parts, out.Choices[0].Parts...)
		out.FinishReason = out.Choices[0].FinishReason
	}
	return out, nil
}

type openAIChatResponse struct {
	ID                string            `json:"id"`
	Model             string            `json:"model"`
	Created           int64             `json:"created"`
	Object            string            `json:"object"`
	SystemFingerprint string            `json:"system_fingerprint"`
	ServiceTier       string            `json:"service_tier"`
	Choices           []json.RawMessage `json:"choices"`
	Usage             openAIUsage       `json:"usage"`
}

type openAIChatChoice struct {
	Index        int             `json:"index"`
	FinishReason string          `json:"finish_reason"`
	Message      json.RawMessage `json:"message"`
	Logprobs     json.RawMessage `json:"logprobs"`
}

type openAIResponseMessage struct {
	Content   json.RawMessage  `json:"content"`
	ToolCalls []openAIToolCall `json:"tool_calls"`
	Refusal   string           `json:"refusal"`
}

type openAIUsage struct {
	PromptTokens     int64        `json:"prompt_tokens"`
	CompletionTokens int64        `json:"completion_tokens"`
	TotalTokens      int64        `json:"total_tokens"`
	Extensions       ExtensionBag `json:"-"`
}

func (u *openAIUsage) UnmarshalJSON(data []byte) error {
	type plain openAIUsage
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extensions, err := decodeOpenAIExtensions(data, "prompt_tokens", "completion_tokens", "total_tokens")
	if err != nil {
		return err
	}
	*u = openAIUsage(decoded)
	u.Extensions = extensions
	return nil
}

func normalizeOpenAIUsage(usage openAIUsage) TokenUsage {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.PromptTokens + usage.CompletionTokens
	}
	return TokenUsage{
		InputTokens: usage.PromptTokens, OutputTokens: usage.CompletionTokens,
		TotalTokens: total, Extensions: usage.Extensions,
	}
}

func decodeOpenAIExtensions(raw []byte, knownFields ...string) (ExtensionBag, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return nil, err
	}
	for _, key := range knownFields {
		delete(fields, key)
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return ExtensionBag{ExtensionNamespaceOpenAICompatible: fields}, nil
}

func decodeOpenAIValue(raw json.RawMessage) (any, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func decodeOpenAIContent(raw json.RawMessage) ([]ResponsePart, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if text == "" {
			return nil, nil
		}
		return []ResponsePart{{Kind: PartText, Text: text}}, nil
	}
	var rawParts []json.RawMessage
	if err := json.Unmarshal(raw, &rawParts); err != nil {
		return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content", Cause: err}
	}
	out := make([]ResponsePart, 0, len(rawParts))
	for _, rawPart := range rawParts {
		var part struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Refusal  string `json:"refusal"`
			ImageURL *struct {
				URL string `json:"url"`
			} `json:"image_url"`
			VideoURL *struct {
				URL string `json:"url"`
			} `json:"video_url"`
			File *struct {
				FileID   string `json:"file_id"`
				FileData string `json:"file_data"`
				Filename string `json:"filename"`
			} `json:"file"`
		}
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content part", Cause: err}
		}
		extensions, err := decodeOpenAIExtensions(rawPart, "type", "text", "refusal")
		if err != nil {
			return nil, ProviderError{Kind: ProviderErrorProtocol, Message: "decode completion content-part extensions", Cause: err}
		}
		switch part.Type {
		case "text":
			out = append(out, ResponsePart{Kind: PartText, Text: part.Text, Extensions: extensions})
		case "refusal":
			out = append(out, ResponsePart{Kind: PartText, Text: part.Refusal, Extensions: extensions})
		case "image_url":
			responsePart := ResponsePart{Kind: PartImage, Extensions: extensions}
			if part.ImageURL != nil {
				responsePart.URI = part.ImageURL.URL
			}
			out = append(out, responsePart)
		case "video_url":
			responsePart := ResponsePart{Kind: PartVideo, Extensions: extensions}
			if part.VideoURL != nil {
				responsePart.URI = part.VideoURL.URL
			}
			out = append(out, responsePart)
		case "file":
			responsePart := ResponsePart{Kind: PartFile, Extensions: extensions}
			if part.File != nil {
				responsePart.URI = part.File.FileID
				if responsePart.URI == "" {
					responsePart.URI = part.File.FileData
				}
			}
			out = append(out, responsePart)
		case "audio", "input_audio":
			out = append(out, ResponsePart{Kind: PartAudio, Extensions: extensions})
		default:
			out = append(out, ResponsePart{Kind: PartKind(part.Type), Extensions: extensions})
		}
	}
	return out, nil
}
