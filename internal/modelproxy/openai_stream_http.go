// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func flushBackendResponse(w http.ResponseWriter, flusher http.Flusher) error {
	if flusher != nil {
		flusher.Flush()
		return nil
	}
	err := http.NewResponseController(w).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	return err
}

func writeBackendSSEComment(w http.ResponseWriter, flusher http.Flusher, headersWritten *bool) error {
	if !*headersWritten {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusOK)
		*headersWritten = true
	}
	if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
		return err
	}
	return flushBackendResponse(w, flusher)
}

func writeBackendSSEFrame(w http.ResponseWriter, flusher http.Flusher, headersWritten *bool, frame StreamFrameMetadata, payload []byte) error {
	if !*headersWritten {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Del("Content-Length")
		w.WriteHeader(http.StatusOK)
		*headersWritten = true
	}
	writeField := func(name, value string) error {
		value = strings.NewReplacer("\r", " ", "\n", " ").Replace(value)
		_, err := io.WriteString(w, name+": "+value+"\n")
		return err
	}
	if frame.Event != "" {
		if err := writeField("event", frame.Event); err != nil {
			return err
		}
	}
	if frame.ID != "" {
		if err := writeField("id", frame.ID); err != nil {
			return err
		}
	}
	if frame.Retry != "" {
		if _, err := strconv.Atoi(frame.Retry); err == nil {
			if err := writeField("retry", frame.Retry); err != nil {
				return err
			}
		}
	}
	if _, err := io.WriteString(w, "data: "+string(payload)+"\n\n"); err != nil {
		return err
	}
	return flushBackendResponse(w, flusher)
}

func backendStreamRoot(start StreamStarted, model string) map[string]any {
	object := start.Object
	if object == "" {
		object = "chat.completion.chunk"
	}
	root := map[string]any{"object": object}
	if start.ID != "" {
		root["id"] = start.ID
	}
	if start.Model != "" {
		root["model"] = start.Model
	} else if model != "" {
		root["model"] = model
	}
	if start.Created != 0 {
		root["created"] = start.Created
	}
	if start.SystemFingerprint != "" {
		root["system_fingerprint"] = start.SystemFingerprint
	}
	if start.ServiceTier != "" {
		root["service_tier"] = start.ServiceTier
	}
	mergeOpenAIExtensionMap(root, start.Extensions)
	return root
}

func writeBackendStreamStarted(writeJSON func(StreamFrameMetadata, any) error, event StreamStarted, model string) error {
	root := backendStreamRoot(event, model)
	choice := map[string]any{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil}
	root["choices"] = []any{choice}
	return writeJSON(event.Frame, root)
}

func writeBackendStreamContent(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamContentDelta, includeRole bool) error {
	if event.Part.Kind == PartToolCall && event.Part.ToolCall != nil {
		return writeBackendStreamToolCall(writeJSON, start, model, StreamToolCallDelta{
			Index: 0, ChoiceIndex: event.Index, ID: event.Part.ToolCall.ID,
			Name: event.Part.ToolCall.Name, ArgumentsDelta: event.Part.ToolCall.Arguments,
			FunctionExtensions: event.Part.ToolCall.FunctionExtensions,
			ToolCallExtensions: event.Part.ToolCall.Extensions,
			DeltaExtensions: event.DeltaExtensions, Logprobs: event.Logprobs,
			Extensions: event.Extensions, Frame: event.Frame,
		}, includeRole)
	}
	delta := make(map[string]any)
	if includeRole {
		delta["role"] = "assistant"
	}
	content, err := encodeOpenAIOutputContent([]ResponsePart{event.Part})
	if err != nil {
		return err
	}
	if content != nil {
		delta["content"] = content
	}
	mergeOpenAIExtensionMap(delta, event.DeltaExtensions)
	choice := map[string]any{"index": event.Index, "delta": delta, "finish_reason": nil}
	if event.Logprobs != nil {
		choice["logprobs"] = event.Logprobs
	}
	mergeOpenAIExtensionMap(choice, event.Extensions)
	root := backendStreamRoot(start, model)
	root["choices"] = []any{choice}
	return writeJSON(event.Frame, root)
}

func writeBackendStreamToolCall(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamToolCallDelta, includeRole bool) error {
	function := make(map[string]any)
	if event.Name != "" {
		function["name"] = event.Name
	}
	if event.ArgumentsDelta != "" {
		function["arguments"] = event.ArgumentsDelta
	}
	mergeOpenAIExtensionMap(function, event.FunctionExtensions)
	toolCall := map[string]any{"index": event.Index, "type": "function", "function": function}
	if event.ID != "" {
		toolCall["id"] = event.ID
	}
	mergeOpenAIExtensionMap(toolCall, event.ToolCallExtensions)
	delta := make(map[string]any)
	if includeRole {
		delta["role"] = "assistant"
	}
	delta["tool_calls"] = []any{toolCall}
	mergeOpenAIExtensionMap(delta, event.DeltaExtensions)
	choice := map[string]any{"index": event.ChoiceIndex, "delta": delta, "finish_reason": nil}
	mergeOpenAIExtensionMap(choice, event.Extensions)
	if event.Logprobs != nil {
		choice["logprobs"] = event.Logprobs
	}
	root := backendStreamRoot(start, model)
	root["choices"] = []any{choice}
	return writeJSON(event.Frame, root)
}

func writeBackendStreamUsage(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamUsageUpdate) error {
	root := backendStreamRoot(start, model)
	totalTokens := event.Usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = event.Usage.InputTokens + event.Usage.OutputTokens
	}
	usage := map[string]any{
		"prompt_tokens": event.Usage.InputTokens,
		"completion_tokens": event.Usage.OutputTokens,
		"total_tokens": totalTokens,
	}
	mergeOpenAIExtensionMap(usage, event.Usage.Extensions)
	mergeOpenAIExtensionMap(root, event.Extensions)
	root["choices"] = []any{}
	root["usage"] = usage
	return writeJSON(event.Frame, root)
}

func writeBackendStreamNotice(writeJSON func(StreamFrameMetadata, any) error, event StreamNotice) error {
	return writeJSON(event.Frame, map[string]any{"error": backendProviderErrorObject(event.Error)})
}

func writeBackendStreamFailure(writeJSON func(StreamFrameMetadata, any) error, providerErr ProviderError, frame StreamFrameMetadata) error {
	return writeJSON(frame, map[string]any{"error": backendProviderErrorObject(providerErr)})
}

func backendProviderErrorObject(providerErr ProviderError) map[string]any {
	if isBackendStreamInterruption(providerErr) && providerErr.Metadata["provider_code"] == "" {
		if providerErr.Metadata == nil {
			providerErr.Metadata = make(map[string]string)
		}
		providerErr.Metadata["provider_type"] = "server_error"
		providerErr.Metadata["provider_code"] = "stream_interrupted"
	}
	message := providerErr.Message
	if message == "" {
		message = providerErr.Error()
	}
	value := map[string]any{"message": message}
	if providerType := providerErr.Metadata["provider_type"]; providerType != "" {
		value["type"] = providerType
	}
	if providerCode := providerErr.Metadata["provider_code"]; providerCode != "" {
		value["code"] = providerCode
	}
	mergeOpenAIExtensionMap(value, providerErr.Extensions)
	return value
}

func writeBackendStreamCompleted(writeJSON func(StreamFrameMetadata, any) error, start StreamStarted, model string, event StreamCompleted, choiceStarted map[int]bool) error {
	root := backendStreamRoot(start, model)
	if choiceStarted == nil {
		choiceStarted = make(map[int]bool)
	}
	choices := make([]any, 0, len(event.Choices))
	for _, completion := range event.Choices {
		delta := make(map[string]any)
		if !choiceStarted[completion.Index] {
			delta["role"] = "assistant"
			choiceStarted[completion.Index] = true
		}
		choice := map[string]any{"index": completion.Index, "delta": delta, "finish_reason": completion.FinishReason}
		if completion.Logprobs != nil {
			choice["logprobs"] = completion.Logprobs
		}
		mergeOpenAIExtensionMap(choice, completion.Extensions)
		choices = append(choices, choice)
	}
	if len(choices) == 0 {
		delta := make(map[string]any)
		if !choiceStarted[0] {
			delta["role"] = "assistant"
			choiceStarted[0] = true
		}
		choices = append(choices, map[string]any{"index": 0, "delta": delta, "finish_reason": event.FinishReason})
	}
	root["choices"] = choices
	if event.Usage.InputTokens != 0 || event.Usage.OutputTokens != 0 || event.Usage.TotalTokens != 0 || len(event.Usage.Extensions) > 0 {
		totalTokens := event.Usage.TotalTokens
		if totalTokens == 0 {
			totalTokens = event.Usage.InputTokens + event.Usage.OutputTokens
		}
		usage := map[string]any{
			"prompt_tokens": event.Usage.InputTokens,
			"completion_tokens": event.Usage.OutputTokens,
			"total_tokens": totalTokens,
		}
		mergeOpenAIExtensionMap(usage, event.Usage.Extensions)
		root["usage"] = usage
	}
	mergeOpenAIExtensionMap(root, event.Extensions)
	return writeJSON(event.Frame, root)
}
