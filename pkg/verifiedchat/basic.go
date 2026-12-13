package verifiedchat

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
)

type textMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type basicChat struct {
	Model       string        `json:"model"`
	Messages    []textMessage `json:"messages"`
	Stream      bool          `json:"stream,omitempty"`
	MaxTokens   *int          `json:"max_tokens,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
}

// BasicChat projects the one capability that the registration probe checks.
// Re-encode before forwarding so duplicate fields cannot acquire a second
// interpretation in the provider's parser.
func BasicChat(raw []byte) ([]byte, bool) {
	var req basicChat
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) || req.Stream || !ValidName(req.Model) || len(req.Messages) == 0 {
		return nil, false
	}
	for _, m := range req.Messages {
		if !slices.Contains([]string{"user", "assistant", "system"}, m.Role) || m.Content == "" {
			return nil, false
		}
	}
	body, err := json.Marshal(req)
	return body, err == nil
}
