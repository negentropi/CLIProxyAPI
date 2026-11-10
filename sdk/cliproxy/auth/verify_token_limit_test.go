package auth

import "testing"

func TestVerificationStoppedAtTokenLimit(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{"responses stream truncated by budget", "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n", true},
		{"non-stream response object truncated", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`, true},
		{"claude native max_tokens stop", "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"}}", true},
		{"content filter is a real failure", "data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"content_filter\"}}}", false},
		{"error event is a real failure", "data: {\"type\":\"error\",\"error\":{\"message\":\"overloaded\"}}", false},
		{"truncation alongside upstream error", "data: {\"type\":\"response.incomplete\",\"response\":{\"error\":{\"code\":\"x\"},\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}", false},
		{"completed response", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}", false},
	}
	for _, tc := range cases {
		if got := verificationStoppedAtTokenLimit([]byte(tc.payload)); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
