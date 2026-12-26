package codex

import (
	"errors"
	"strings"
	"testing"
)

func TestParseEvents(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"thread-123"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"reasoning","text":"hidden reasoning"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"first message"}}`,
		`{"type":"item.completed","item":{"id":"item_3","type":"command_execution","text":"ls"}}`,
		`{"type":"item.completed","item":{"id":"item_4","type":"agent_message","content":[{"type":"output_text","text":"second"},{"type":"output_text","text":"message"}]}}`,
		`{"type":"future.event","extra":{"anything":true}}`,
		``,
		`{"type":"turn.completed","usage":{"input_tokens":3}}`,
	}, "\n")

	events, err := ParseEvents([]byte(stream))
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	if !events.Started || !events.Completed {
		t.Fatalf("started/completed = %v/%v", events.Started, events.Completed)
	}
	if events.ThreadID != "thread-123" {
		t.Fatalf("thread = %q", events.ThreadID)
	}
	if len(events.Messages) != 2 {
		t.Fatalf("messages = %#v", events.Messages)
	}
	if events.FinalMessage() != "second\nmessage" {
		t.Fatalf("final message = %q", events.FinalMessage())
	}
	if len(events.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", events.Errors)
	}
}

func TestParseEventsErrors(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"error","message":"item failed"}}`,
		`{"type":"turn.failed","error":"string error"}`,
		`{"type":"error","error":{"message":"object error"}}`,
		`{"type":"error","message":"top level error"}`,
	}, "\r\n")
	events, err := ParseEvents([]byte(stream))
	if err != nil {
		t.Fatalf("ParseEvents: %v", err)
	}
	if events.Completed {
		t.Fatal("events should not be completed")
	}
	want := []string{"item failed", "string error", "object error", "top level error"}
	if len(events.Errors) != len(want) {
		t.Fatalf("errors = %v, want %v", events.Errors, want)
	}
	for i, message := range want {
		if events.Errors[i] != message {
			t.Fatalf("errors[%d] = %q, want %q", i, events.Errors[i], message)
		}
	}
}

func TestParseEventsRejectsMalformedStreams(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"whitespace only", "\n\t\n"},
		{"invalid json", "not-json\n"},
		{"json array", "[]\n"},
		{"missing type", `{"item":{}}`},
		{"missing item", `{"type":"item.completed"}`},
		{"invalid utf8", string([]byte{'"', 0xff, '"'})},
		{"contains nul", "{\"type\":\"turn.completed\"}\x00"},
		{"trailing garbage", `{"type":"turn.completed"} trailing`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseEvents([]byte(tc.input))
			if !errors.Is(err, ErrMalformedEvents) {
				t.Fatalf("error = %v, want ErrMalformedEvents", err)
			}
		})
	}
}

func TestVersionParsingAndOrdering(t *testing.T) {
	valid := map[string]string{
		"codex-cli 0.50.0\n":     "0.50.0",
		"codex 1.2.3":            "1.2.3",
		"0.30.0":                 "0.30.0",
		"codex-cli v0.51.0-rc.1": "0.51.0-rc.1",
		"codex-cli 0.52.0+build": "0.52.0+build",
	}
	for input, want := range valid {
		version, err := ParseVersion([]byte(input))
		if err != nil {
			t.Fatalf("ParseVersion(%q): %v", input, err)
		}
		if version.String() != want {
			t.Fatalf("ParseVersion(%q) = %q, want %q", input, version.String(), want)
		}
	}
	for _, input := range []string{"", " \n", "codex-cli banana", "1.2"} {
		if _, err := ParseVersion([]byte(input)); err == nil {
			t.Fatalf("ParseVersion(%q) succeeded, want error", input)
		}
	}

	minimum, _ := ParseVersion([]byte(MinimumVersion))
	older, _ := ParseVersion([]byte("codex-cli 0.29.9"))
	newer, _ := ParseVersion([]byte("codex-cli 0.50.0"))
	prerelease, _ := ParseVersion([]byte("codex-cli 0.30.0-alpha.1"))
	if compareVersions(older, minimum) >= 0 {
		t.Fatal("0.29.9 should be older than minimum")
	}
	if compareVersions(newer, minimum) <= 0 {
		t.Fatal("0.50.0 should be newer than minimum")
	}
	if compareVersions(prerelease, minimum) >= 0 {
		t.Fatal("prerelease should sort before release")
	}
}
