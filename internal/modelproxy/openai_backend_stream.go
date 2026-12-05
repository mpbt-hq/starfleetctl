// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

func normalizeOpenAIStreamError(message, providerType, code string) ProviderError {
	kind := ProviderErrorProtocol
	retryable := false
	switch providerType {
	case "rate_limit_error":
		kind, retryable = ProviderErrorRateLimited, true
	case "server_error":
		kind, retryable = ProviderErrorServerError, true
	case "timeout_error":
		kind, retryable = ProviderErrorTimeout, true
	case "authentication_error", "permission_error":
		kind = ProviderErrorAuthentication
	case "invalid_request_error":
		kind = ProviderErrorInvalidRequest
	}
	if strings.Contains(strings.ToLower(code), "not_found") || strings.Contains(strings.ToLower(message), "model not found") {
		kind = ProviderErrorNotFound
		retryable = false
	}
	if retryableErrorText(message) {
		kind, retryable = ProviderErrorRateLimited, true
	}
	if upstreamFaultText(message) {
		kind, retryable = ProviderErrorBackendFault, true
	}
	metadata := make(map[string]string)
	if providerType != "" {
		metadata["provider_type"] = providerType
	}
	if code != "" {
		metadata["provider_code"] = code
	}
	return ProviderError{Kind: kind, Message: message, Retryable: retryable, Metadata: metadata}
}

// Stream opens an OpenAI-compatible SSE completion. HTTP/setup errors are
// returned synchronously; subsequent provider and transport failures are
// delivered as terminal StreamFailed events.
func (b *OpenAIBackend) Stream(ctx context.Context, inv Invocation) (EventStream, error) {
	body, err := b.marshalChatRequest(inv, true)
	if err != nil {
		return nil, err
	}
	req, err := b.newRequest(ctx, http.MethodPost, "/chat/completions", body, &inv)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, normalizeTransportError(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		providerErr := readProviderHTTPError(resp)
		_ = resp.Body.Close()
		return nil, providerErr
	}
	return &openAIEventStream{body: resp.Body, scanner: newSSEScanner(resp.Body), ctx: ctx}, nil
}

func newSSEScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	return scanner
}

func mergeOpenAIExtensionBags(destination, source ExtensionBag) ExtensionBag {
	if len(source) == 0 {
		return destination
	}
	if destination == nil {
		destination = make(ExtensionBag)
	}
	for namespace, values := range source {
		if destination[namespace] == nil {
			destination[namespace] = make(map[string]any)
		}
		for key, value := range values {
			destination[namespace][key] = value
		}
	}
	return destination
}

type openAISSEFrame struct {
	Data     string
	Metadata StreamFrameMetadata
}

type openAIEventStream struct {
	body             io.ReadCloser
	scanner          *bufio.Scanner
	ctx              context.Context
	pending          []StreamEvent
	terminal         bool
	started          bool
	finishReasons    map[int]string
	finishExtensions map[int]ExtensionBag
	finishLogprobs   map[int]any
	extensions       ExtensionBag
	usage            TokenUsage
	lastEventID      string
	lastRetry        string
	closeOnce        sync.Once
}

func (s *openAIEventStream) Close() error {
	var err error
	s.closeOnce.Do(func() { err = s.body.Close() })
	return err
}

func (s *openAIEventStream) Recv() (StreamEvent, error) {
	for {
		if len(s.pending) > 0 {
			event := s.pending[0]
			s.pending = s.pending[1:]
			return event, nil
		}
		if s.terminal {
			return nil, io.EOF
		}
		frame, err := s.nextFrame()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil, s.ctx.Err()
			}
			s.terminal = true
			if errors.Is(err, io.EOF) {
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "stream ended before [DONE]", Retryable: true}}, nil
			}
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorUnavailable, Message: "read provider stream", Retryable: true, Cause: err}, Frame: frame.Metadata}, nil
		}
		if frame.Data == "" {
			continue
		}
		if frame.Data == "[DONE]" {
			s.terminal = true
			choices := s.completedChoices()
			finishReason := ""
			if len(choices) > 0 {
				finishReason = choices[0].FinishReason
			}
			return StreamCompleted{
				FinishReason: finishReason, Usage: s.usage,
				Choices: choices, Extensions: s.extensions, Frame: frame.Metadata,
			}, nil
		}
		if event, ok := s.decodeFrame(frame); ok {
			return event, nil
		}
	}
}

func (s *openAIEventStream) completedChoices() []StreamChoiceCompletion {
	indices := make([]int, 0, len(s.finishReasons))
	for index := range s.finishReasons {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	choices := make([]StreamChoiceCompletion, 0, len(indices))
	for _, index := range indices {
		choices = append(choices, StreamChoiceCompletion{
			Index: index, FinishReason: s.finishReasons[index],
			Logprobs: s.finishLogprobs[index], Extensions: s.finishExtensions[index],
		})
	}
	return choices
}

func (s *openAIEventStream) nextFrame() (openAISSEFrame, error) {
	var frame openAISSEFrame
	var data []string
	for s.scanner.Scan() {
		line := strings.TrimSuffix(s.scanner.Text(), "\r")
		if line == "" {
			if len(data) > 0 {
				frame.Data = strings.Join(data, "\n")
				frame.Metadata.ID = s.lastEventID
				frame.Metadata.Retry = s.lastRetry
				return frame, nil
			}
			if frame.Metadata.Event != "" {
				frame.Metadata.ID = s.lastEventID
				frame.Metadata.Retry = s.lastRetry
				return frame, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, hasValue := strings.Cut(line, ":")
		if hasValue {
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "data":
			data = append(data, value)
		case "event":
			frame.Metadata.Event = value
		case "id":
			if !strings.ContainsRune(value, '\x00') {
				s.lastEventID = value
			}
		case "retry":
			valid := value != ""
			for _, char := range value {
				if char < '0' || char > '9' {
					valid = false
					break
				}
			}
			if valid {
				s.lastRetry = value
			}
		}
	}
	if err := s.scanner.Err(); err != nil {
		return frame, err
	}
	if len(data) > 0 {
		frame.Data = strings.Join(data, "\n")
		frame.Metadata.ID = s.lastEventID
		frame.Metadata.Retry = s.lastRetry
		return frame, nil
	}
	return frame, io.EOF
}

func (s *openAIEventStream) decodeFrame(frame openAISSEFrame) (StreamEvent, bool) {
	var chunk struct {
		ID                string            `json:"id"`
		Model             string            `json:"model"`
		Created           int64             `json:"created"`
		Object            string            `json:"object"`
		SystemFingerprint string            `json:"system_fingerprint"`
		ServiceTier       string            `json:"service_tier"`
		Error             *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
		Choices []json.RawMessage `json:"choices"`
		Usage   *openAIUsage      `json:"usage"`
	}
	if err := json.Unmarshal([]byte(frame.Data), &chunk); err != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream event", Cause: err}, Frame: frame.Metadata}, true
	}
	chunkExtensions, err := decodeOpenAIExtensions([]byte(frame.Data), "id", "model", "created", "object", "system_fingerprint", "service_tier", "error", "choices", "usage")
	if err != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream extensions", Cause: err}, Frame: frame.Metadata}, true
	}
	s.extensions = mergeOpenAIExtensionBags(s.extensions, chunkExtensions)
	if chunk.Error != nil {
		s.pending = nil
		s.terminal = true
		return StreamFailed{Error: normalizeOpenAIStreamError(chunk.Error.Message, chunk.Error.Type, chunk.Error.Code), Frame: frame.Metadata}, true
	}
	if !s.started && (chunk.ID != "" || chunk.Model != "" || chunk.Created != 0 || chunk.Object != "" || chunk.SystemFingerprint != "" || chunk.ServiceTier != "" || len(chunkExtensions) > 0) {
		s.started = true
		metadata := make(map[string]string)
		if chunk.SystemFingerprint != "" {
			metadata["system_fingerprint"] = chunk.SystemFingerprint
		}
		if chunk.ServiceTier != "" {
			metadata["service_tier"] = chunk.ServiceTier
		}
		s.pending = append(s.pending, StreamStarted{
			ID: chunk.ID, Model: chunk.Model, Created: chunk.Created, Object: chunk.Object,
			SystemFingerprint: chunk.SystemFingerprint, ServiceTier: chunk.ServiceTier,
			Metadata: metadata, Extensions: chunkExtensions, Frame: frame.Metadata,
		})
	}
	for _, rawChoice := range chunk.Choices {
		var choice struct {
			Index        int             `json:"index"`
			FinishReason *string         `json:"finish_reason"`
			Logprobs     json.RawMessage `json:"logprobs"`
			Delta        json.RawMessage `json:"delta"`
		}
		if err := json.Unmarshal(rawChoice, &choice); err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream choice", Cause: err}, Frame: frame.Metadata}, true
		}
		choiceExtensions, err := decodeOpenAIExtensions(rawChoice, "index", "finish_reason", "delta", "logprobs")
		if err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream choice extensions", Cause: err}, Frame: frame.Metadata}, true
		}
		logprobs, err := decodeOpenAIValue(choice.Logprobs)
		if err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream logprobs", Cause: err}, Frame: frame.Metadata}, true
		}
		if logprobs != nil {
			if s.finishLogprobs == nil {
				s.finishLogprobs = make(map[int]any)
			}
			s.finishLogprobs[choice.Index] = logprobs
		}
		if choice.FinishReason != nil {
			if s.finishReasons == nil {
				s.finishReasons = make(map[int]string)
				s.finishExtensions = make(map[int]ExtensionBag)
			}
			s.finishReasons[choice.Index] = *choice.FinishReason
			s.finishExtensions[choice.Index] = choiceExtensions
			if s.finishLogprobs == nil {
				s.finishLogprobs = make(map[int]any)
			}
		}
		deltaExtensions, err := decodeOpenAIExtensions(choice.Delta, "content", "tool_calls")
		if err != nil {
			s.pending = nil
			s.terminal = true
			return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream delta extensions", Cause: err}, Frame: frame.Metadata}, true
		}
		var delta struct {
			Content   json.RawMessage   `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if len(choice.Delta) > 0 && !bytes.Equal(choice.Delta, []byte("null")) {
			if err := json.Unmarshal(choice.Delta, &delta); err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream delta", Cause: err}, Frame: frame.Metadata}, true
			}
		}
		if len(delta.Content) > 0 && !bytes.Equal(delta.Content, []byte("null")) {
			parts, err := decodeOpenAIContent(delta.Content)
			if err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode streamed content delta", Cause: err}, Frame: frame.Metadata}, true
			}
			for _, part := range parts {
				s.pending = append(s.pending, StreamContentDelta{
					Index: choice.Index, Part: part, Logprobs: logprobs,
					Extensions: choiceExtensions, DeltaExtensions: deltaExtensions, Frame: frame.Metadata,
				})
			}
		}
		for _, rawCall := range delta.ToolCalls {
			var call struct {
				Index    int                `json:"index"`
				ID       string             `json:"id"`
				Function openAIFunctionCall `json:"function"`
			}
			if err := json.Unmarshal(rawCall, &call); err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream tool-call delta", Cause: err}, Frame: frame.Metadata}, true
			}
			callExtensions, err := decodeOpenAIExtensions(rawCall, "index", "id", "function")
			if err != nil {
				s.pending = nil
				s.terminal = true
				return StreamFailed{Error: ProviderError{Kind: ProviderErrorProtocol, Message: "decode provider stream tool-call extensions", Cause: err}, Frame: frame.Metadata}, true
			}
			s.pending = append(s.pending, StreamToolCallDelta{
				Index: call.Index, ChoiceIndex: choice.Index, ID: call.ID,
				Name: call.Function.Name, ArgumentsDelta: call.Function.Arguments,
				FunctionExtensions: call.Function.Extensions, ToolCallExtensions: callExtensions,
				DeltaExtensions: deltaExtensions, Logprobs: logprobs,
				Extensions: choiceExtensions, Frame: frame.Metadata,
			})
		}
	}
	if chunk.Usage != nil {
		s.usage = normalizeOpenAIUsage(*chunk.Usage)
		s.pending = append(s.pending, StreamUsageUpdate{Usage: s.usage, Extensions: chunkExtensions, Frame: frame.Metadata})
	}
	if len(s.pending) > 0 {
		event := s.pending[0]
		s.pending = s.pending[1:]
		return event, true
	}
	return nil, false
}
