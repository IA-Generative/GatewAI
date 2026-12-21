package service

import (
	"encoding/json"
	"strings"
)

const (
	PrefixKeySystemPlusFirstUser = "system_plus_first_user"
	PrefixKeyFirstNTokens        = "first_n_tokens"

	defaultPrefixDepth = 512 // characters, proxy for tokens
)

type chatPrefixEnvelope struct {
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// PrefixKey returns "" when no key can be extracted.
func PrefixKey(body []byte, mode string, depth int) string {
	var env chatPrefixEnvelope
	if err := json.Unmarshal(body, &env); err != nil || len(env.Messages) == 0 {
		return ""
	}

	if mode == PrefixKeyFirstNTokens {
		if depth <= 0 {
			depth = defaultPrefixDepth
		}
		var sb strings.Builder
		for _, m := range env.Messages {
			sb.WriteString(m.Role)
			sb.WriteByte(':')
			sb.WriteString(contentText(m.Content))
			sb.WriteByte('\n')
			if sb.Len() >= depth {
				break
			}
		}
		s := sb.String()
		if len(s) > depth {
			s = s[:depth]
		}
		return strings.TrimSpace(s)
	}

	var sb strings.Builder
	for _, m := range env.Messages {
		if m.Role == "system" || m.Role == "developer" {
			sb.WriteString(contentText(m.Content))
			sb.WriteByte('\n')
		}
	}
	for _, m := range env.Messages {
		if m.Role == "user" {
			sb.WriteString(contentText(m.Content))
			break
		}
	}
	return strings.TrimSpace(sb.String())
}

// contentText handles content as a string or an array of parts.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return ""
}
