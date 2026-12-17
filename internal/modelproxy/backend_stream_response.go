// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"encoding/json"
	"net/http"
)

// backendStreamResponse owns downstream SSE state for one backend stream.
// It keeps response commitment, buffered pre-content events and usage
// accounting together so the event loop only coordinates provider events.
type backendStreamResponse struct {
	writer         http.ResponseWriter
	flusher        http.Flusher
	stream         *EventStream
	headersWritten bool
	sawContent     bool
	usage          *Usage
	usageSent      bool
	started        StreamStarted
	preContent     []StreamEvent
	choiceStarted  map[int]bool
}

func newBackendStreamResponse(w http.ResponseWriter, stream *EventStream) *backendStreamResponse {
	flusher, _ := w.(http.Flusher)
	return &backendStreamResponse{
		writer:        w,
		flusher:       flusher,
		stream:        stream,
		choiceStarted: make(map[int]bool),
	}
}

func (s *backendStreamResponse) commit() {
	if aware, ok := (*s.stream).(CommitAwareEventStream); ok {
		aware.Commit()
	}
}

func (s *backendStreamResponse) writeFrame(frame StreamFrameMetadata, payload []byte) error {
	s.commit()
	return writeBackendSSEFrame(s.writer, s.flusher, &s.headersWritten, frame, payload)
}

func (s *backendStreamResponse) writeJSON(frame StreamFrameMetadata, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.writeFrame(frame, payload)
}

func (s *backendStreamResponse) writeKeepalive() error {
	s.commit()
	return writeBackendSSEComment(s.writer, s.flusher, &s.headersWritten)
}

func (s *backendStreamResponse) flushPreContent(model string) error {
	for _, buffered := range s.preContent {
		switch event := buffered.(type) {
		case StreamStarted:
			if err := writeBackendStreamStarted(s.writeJSON, event, model); err != nil {
				return err
			}
			s.choiceStarted[0] = true
		case StreamNotice:
			if err := writeBackendStreamNotice(s.writeJSON, event); err != nil {
				return err
			}
		case StreamUsageUpdate:
			s.usage = backendUsage(event.Usage)
			if err := writeBackendStreamUsage(s.writeJSON, s.started, model, event); err != nil {
				return err
			}
			s.usageSent = true
		}
	}
	s.preContent = nil
	return nil
}
