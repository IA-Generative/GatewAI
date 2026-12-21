package service

import "testing"

func TestPrefixKey(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		mode  string
		depth int
		want  string
	}{
		{
			name: "system plus first user",
			body: `{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello"},{"role":"assistant","content":"x"},{"role":"user","content":"second"}]}`,
			want: "sys\nhello",
		},
		{
			name: "array content parts",
			body: `{"messages":[{"role":"user","content":[{"type":"text","text":"ab"},{"type":"image_url"},{"type":"text","text":"cd"}]}]}`,
			want: "abcd",
		},
		{
			name:  "first_n_tokens truncates at depth",
			body:  `{"messages":[{"role":"user","content":"0123456789"}]}`,
			mode:  PrefixKeyFirstNTokens,
			depth: 8,
			want:  "user:012",
		},
		{name: "malformed", body: `{not json`, want: ""},
		{name: "empty body", body: ``, want: ""},
		{name: "no messages", body: `{"messages":[]}`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PrefixKey([]byte(tt.body), tt.mode, tt.depth); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}
