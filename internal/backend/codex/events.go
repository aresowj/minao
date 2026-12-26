package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// EventItem is one item in a completed Codex JSONL event.
type EventItem struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type,omitempty"`
	Text    string `json:"text,omitempty"`
	Message string `json:"message,omitempty"`
	Content any    `json:"content,omitempty"`
}

// Events is the bounded, parsed summary of a codex exec --json stdout stream.
// Raw reasoning and tool traces are intentionally not retained.
type Events struct {
	ThreadID  string   `json:"thread_id,omitempty"`
	Started   bool     `json:"started,omitempty"`
	Completed bool     `json:"completed,omitempty"`
	Messages  []string `json:"messages,omitempty"`
	Errors    []string `json:"errors,omitempty"`
}

// FinalMessage returns the last non-empty agent_message text from the stream.
func (e Events) FinalMessage() string {
	for i := len(e.Messages) - 1; i >= 0; i-- {
		if strings.TrimSpace(e.Messages[i]) != "" {
			return e.Messages[i]
		}
	}
	return ""
}

type rawEvent struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Item     *rawEventItem   `json:"item"`
	Error    json.RawMessage `json:"error"`
	Message  string          `json:"message"`
}

type rawEventItem struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Message string          `json:"message"`
	Content json.RawMessage `json:"content"`
}

// ParseEvents parses codex exec --json JSONL stdout. Blank lines are ignored;
// malformed JSON, non-object events, missing types, invalid UTF-8, or streams
// with no events fail with ErrMalformedEvents. Unknown event types are ignored
// for forward compatibility.
func ParseEvents(data []byte) (Events, error) {
	if len(data) == 0 {
		return Events{}, fmt.Errorf("%w: empty event stream", ErrMalformedEvents)
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return Events{}, fmt.Errorf("%w: event stream is not valid text", ErrMalformedEvents)
	}

	var events Events
	seen := 0
	lines := bytes.Split(data, []byte("\n"))
	for i, rawLine := range lines {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 {
			continue
		}
		seen++
		var event rawEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return Events{}, fmt.Errorf("%w: line %d: %v", ErrMalformedEvents, i+1, err)
		}
		if strings.TrimSpace(event.Type) == "" {
			return Events{}, fmt.Errorf("%w: line %d: missing type", ErrMalformedEvents, i+1)
		}
		switch event.Type {
		case "thread.started":
			events.Started = true
			if events.ThreadID == "" {
				events.ThreadID = strings.TrimSpace(event.ThreadID)
			}
		case "turn.started":
			events.Started = true
		case "item.completed":
			if event.Item == nil {
				return Events{}, fmt.Errorf("%w: line %d: item.completed missing item", ErrMalformedEvents, i+1)
			}
			item := event.Item
			switch item.Type {
			case "agent_message":
				if text := eventItemText(item); text != "" {
					events.Messages = append(events.Messages, text)
				}
			case "error":
				if message := firstNonEmpty(item.Message, eventItemText(item)); message != "" {
					events.Errors = append(events.Errors, message)
				}
			}
		case "turn.completed":
			events.Completed = true
		case "turn.failed":
			message := errorMessage(event.Error, event.Message)
			if message == "" {
				message = "codex turn failed"
			}
			events.Errors = append(events.Errors, message)
		case "error":
			message := errorMessage(event.Error, event.Message)
			if message == "" {
				message = "codex reported an error"
			}
			events.Errors = append(events.Errors, message)
		}
	}
	if seen == 0 {
		return Events{}, fmt.Errorf("%w: event stream contains no events", ErrMalformedEvents)
	}
	return events, nil
}

func eventItemText(item *rawEventItem) string {
	if strings.TrimSpace(item.Text) != "" {
		return item.Text
	}
	if len(item.Content) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(item.Content, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(item.Content, &parts); err == nil {
		var builder strings.Builder
		for _, part := range parts {
			if part.Text == "" {
				continue
			}
			if builder.Len() > 0 {
				builder.WriteString("\n")
			}
			builder.WriteString(part.Text)
		}
		return builder.String()
	}
	return ""
}

func errorMessage(raw json.RawMessage, fallback string) string {
	if len(raw) > 0 {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil && strings.TrimSpace(text) != "" {
			return text
		}
		var object struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(raw, &object); err == nil && strings.TrimSpace(object.Message) != "" {
			return object.Message
		}
	}
	return fallback
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
