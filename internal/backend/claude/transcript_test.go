package claude

import (
	"errors"
	"testing"

	"github.com/aresowj/freshayes/internal/review"
)

func TestParseTranscriptShapesAndFinalResult(t *testing.T) {
	single := []byte(`{"type":"result","subtype":"success","is_error":false,"result":"Review verdict: APPROVE"}`)
	tr, err := ParseTranscript(single)
	if err != nil || !tr.HasFinal {
		t.Fatalf("single object parse = %+v, %v", tr, err)
	}
	if tr.Final.Subtype != "success" || tr.Final.Result != "Review verdict: APPROVE" {
		t.Fatalf("single final = %+v", tr.Final)
	}

	array := []byte(`[
		{"type":"user","message":"tool result: HTTP 401 unauthorized"},
		{"type":"result","subtype":"success","is_error":false,"result":"first"},
		{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 429 rate limit exceeded"}
	]`)
	tr, err = ParseTranscript(array)
	if err != nil || !tr.HasFinal {
		t.Fatalf("array parse = %+v, %v", tr, err)
	}
	if tr.Final.Result != "API Error: 429 rate limit exceeded" || !tr.Final.IsError {
		t.Fatalf("array final = %+v, want last result", tr.Final)
	}

	ndjson := []byte("{\"type\":\"system\",\"subtype\":\"init\"}\n" +
		"{\"type\":\"user\",\"message\":\"ratelimit 401\"}\n" +
		"{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"ok\"}\n")
	tr, err = ParseTranscript(ndjson)
	if err != nil || !tr.HasFinal || tr.Final.Result != "ok" {
		t.Fatalf("ndjson parse = %+v, %v", tr, err)
	}

	bare := []byte(`{"subtype":"success","is_error":false,"result":"bare"}`)
	if rec, ok := FinalResult(bare); !ok || rec.Result != "bare" {
		t.Fatalf("bare object final = %+v, %v", rec, ok)
	}

	if _, err := ParseTranscript(nil); !errors.Is(err, ErrNoResult) {
		t.Fatalf("empty transcript error = %v, want ErrNoResult", err)
	}
	if _, err := ParseTranscript([]byte(`{"type":"user"}`)); !errors.Is(err, ErrNoResult) {
		t.Fatalf("missing result error = %v, want ErrNoResult", err)
	}
	if _, err := ParseTranscript([]byte(`{not json`)); err == nil {
		t.Fatal("malformed JSON must error")
	}
}

func TestProviderFailureClassificationUsesOnlyFinalResult(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{
			name: "tool result 401 ending in error_max_turns",
			data: `[
				{"type":"user","message":"tool result: HTTP 401 unauthorized"},
				{"type":"result","subtype":"error_max_turns","is_error":true,"result":""}
			]`,
			want: false,
		},
		{
			name: "successful result mentioning rate limit",
			data: `[{"type":"result","subtype":"success","is_error":false,"result":"rate limit discussed"}]`,
			want: false,
		},
		{
			name: "final error quota message",
			data: `[{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 429 rate limit exceeded"}]`,
			want: true,
		},
		{
			name: "final auth error",
			data: `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 401 unauthorized"}`,
			want: true,
		},
		{
			name: "max turns even with quota text",
			data: `{"type":"result","subtype":"error_max_turns","is_error":true,"result":"rate limit exceeded"}`,
			want: false,
		},
		{
			name: "error without quota text",
			data: `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"unknown internal failure"}`,
			want: false,
		},
		{
			name: "malformed",
			data: `{`,
			want: false,
		},
		{
			name: "no final result",
			data: `[{"type":"user","message":"rate limit 429"}]`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsProviderFailure([]byte(tc.data)); got != tc.want {
				t.Fatalf("IsProviderFailure = %v, want %v", got, tc.want)
			}
			if rec, ok := FinalResult([]byte(tc.data)); ok {
				if got := ProviderFailureEligible(rec); got != tc.want {
					t.Fatalf("ProviderFailureEligible = %v, want %v", got, tc.want)
				}
			}
		})
	}

	rec, ok := FinalResult([]byte(`{"type":"result","subtype":"error_max_turns","is_error":true,"result":""}`))
	if !ok {
		t.Fatal("missing final result")
	}
	kind, eligible := ClassifyFailure(rec)
	if kind != FailureMaxTurns || eligible {
		t.Fatalf("max turns class = %q/%v", kind, eligible)
	}
	rec, _ = FinalResult([]byte(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"429 quota"}`))
	kind, eligible = ClassifyFailure(rec)
	if kind != FailureQuota || !eligible {
		t.Fatalf("quota class = %q/%v", kind, eligible)
	}
}

func TestParseVerdictMatchesLegacyParserFixtures(t *testing.T) {
	cases := []struct {
		input   string
		verdict review.Verdict
		ok      bool
	}{
		{"Review verdict: APPROVE\n", review.VerdictPass, true},
		{"Review verdict: COMMENT\n", review.VerdictComment, true},
		{"Review verdict: REQUEST_CHANGES\n", review.VerdictChangesRequested, true},
		{"  **Review verdict: APPROVE**\r\n", review.VerdictPass, true},
		{"`Review verdict: REQUEST_CHANGES`.\n", review.VerdictChangesRequested, true},
		{"> Review verdict: COMMENT\n", review.VerdictComment, true},
		{"- **Review verdict: APPROVE**\n", review.VerdictPass, true},
		{"1. `Review verdict: COMMENT`\n", review.VerdictComment, true},
		{"No verdict was supplied.\n", review.VerdictComment, false},
		{"Review verdict: MAYBE\n", review.VerdictComment, false},
		{"Review verdict: APPROVE\nReview verdict: REQUEST_CHANGES\n", review.VerdictComment, false},
		{"Do not emit Review verdict: APPROVE until tests pass.\n", review.VerdictComment, false},
		{"The contract says Review verdict: APPROVE when clean.\n", review.VerdictComment, false},
		{"Review verdict: APPROVE because tests pass.\n", review.VerdictComment, false},
	}
	for _, tc := range cases {
		got, ok := ParseVerdict(tc.input)
		if got != tc.verdict || ok != tc.ok {
			t.Errorf("ParseVerdict(%q) = %q/%v, want %q/%v", tc.input, got, ok, tc.verdict, tc.ok)
		}
	}
}
