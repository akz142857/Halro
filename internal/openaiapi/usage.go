package openaiapi

import "encoding/json"

// Missing counters and explicit zero have different accounting meanings.
// Keep the existing value types for callers constructing complete usage in Go.
// Only a reported total and one side can determine the other side exactly.
func usageCounts(input, output, total *int64) (in, out, sum int64, missingIn, missingOut bool) {
	if input != nil {
		in = *input
	}
	if output != nil {
		out = *output
	}
	if total != nil {
		sum = *total
		switch {
		case input == nil && output == nil && sum == 0:
			return 0, 0, 0, false, false
		case input == nil && output != nil && out >= 0 && sum >= out:
			return sum - out, out, sum, false, false
		case output == nil && input != nil && in >= 0 && sum >= in:
			return in, sum - in, sum, false, false
		}
	}
	return in, out, sum, input == nil, output == nil
}

func (u *Usage) UnmarshalJSON(data []byte) error {
	type fields Usage
	var wire struct {
		fields
		Input  *int64 `json:"prompt_tokens"`
		Output *int64 `json:"completion_tokens"`
		Total  *int64 `json:"total_tokens"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*u = Usage(wire.fields)
	u.PromptTokens, u.CompletionTokens, u.TotalTokens, u.InputIncomplete, u.OutputIncomplete = usageCounts(wire.Input, wire.Output, wire.Total)
	return nil
}

func (u *ResponseUsage) UnmarshalJSON(data []byte) error {
	type fields ResponseUsage
	var wire struct {
		fields
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
		Total  *int64 `json:"total_tokens"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*u = ResponseUsage(wire.fields)
	u.InputTokens, u.OutputTokens, u.TotalTokens, u.InputIncomplete, u.OutputIncomplete = usageCounts(wire.Input, wire.Output, wire.Total)
	return nil
}

// NewUsage preserves presence when translating non-OpenAI counters. A nil
// total is different from a measured zero, even when both sides are absent.
func NewUsage(input, output, total *int64) *Usage {
	u := &Usage{}
	u.PromptTokens, u.CompletionTokens, u.TotalTokens, u.InputIncomplete, u.OutputIncomplete = usageCounts(input, output, total)
	u.TotalTokens = max(u.TotalTokens, u.PromptTokens+u.CompletionTokens)
	return u
}
