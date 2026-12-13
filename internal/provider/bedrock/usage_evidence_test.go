package bedrock

import (
	"encoding/json"
	"testing"

	wire "github.com/akz142857/Halro/internal/compatibility/openai"
)

func TestPartialUsagePreservesEvidence(t *testing.T) {
	for _, tc := range []struct {
		raw                   string
		input, output, total  int64
		missingIn, missingOut bool
	}{
		{`{"totalTokens":15}`, 0, 0, 15, true, true},
		{`{"inputTokens":10,"totalTokens":15}`, 10, 5, 15, false, false},
		{`{"inputTokens":null,"outputTokens":5,"totalTokens":15}`, 10, 5, 15, false, false},
		{`{"inputTokens":0,"outputTokens":0,"totalTokens":0}`, 0, 0, 0, false, false},
		{`{"inputTokens":10,"outputTokens":5,"totalTokens":15}`, 10, 5, 15, false, false},
		{`{"cacheReadInputTokens":7}`, 7, 0, 7, true, true},
	} {
		var native tokenUsage
		if err := json.Unmarshal([]byte(tc.raw), &native); err != nil {
			t.Fatal(err)
		}
		u, err := openAIUsage(native)
		if err != nil {
			t.Fatal(err)
		}
		got := wire.DecodeUsage(u)
		if got == nil || got.Validate() != nil || got.InputTokens != tc.input || got.OutputTokens != tc.output || got.TotalTokens != tc.total || got.InputIncomplete != tc.missingIn || got.OutputIncomplete != tc.missingOut {
			t.Errorf("%s: %+v", tc.raw, got)
		}
	}
}
