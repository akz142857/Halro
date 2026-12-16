package bedrockmantle

import (
	"strings"
	"unicode/utf8"

	openaiwire "github.com/akz142857/Halro/internal/compatibility/openai"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/semantic"
)

// Only the /openai/v1 profile accepts reasoning output. A summary can be
// streamed or appear only in the final snapshot. Never emit the replay state.
type statelessStream struct {
	text, summary, refusal strings.Builder
}

func (s *statelessStream) consume(state *responseStreamState, e openaiapi.ResponseStreamEvent) (bool, error) {
	switch e.Type {
	case "response.output_item.added", "response.output_item.done":
		if e.Item != nil && e.Item.Type != "message" && e.Item.Type != "reasoning" {
			return true, malformed("unsupported Mantle streaming item", nil, true)
		}
		return true, nil
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done", "response.reasoning_summary_text.done", "response.refusal.done":
		return true, nil
	case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.refusal.delta":
		if s.text.Len()+s.summary.Len()+s.refusal.Len()+len(e.Delta) > maxResponseBytes {
			return true, malformed("Mantle Responses stream exceeds size limit", nil, true)
		}
		switch e.Type {
		case "response.reasoning_summary_text.delta":
			s.summary.WriteString(e.Delta)
			return true, state.emitText(semantic.ContentReasoning, e.Delta)
		case "response.refusal.delta":
			// The renderer needs the refusal text and termination in the same event.
			s.refusal.WriteString(e.Delta)
			return true, nil
		default:
			s.text.WriteString(e.Delta)
			return true, state.emitText(semantic.ContentText, e.Delta)
		}
	}
	return false, nil
}

// The terminal wire snapshot can be larger than a semantic event. Split any
// text recovered from it on UTF-8 boundaries, allowing for JSON escaping.
func (state *responseStreamState) emitText(kind semantic.ContentKind, text string) error {
	for text != "" {
		n := min(len(text), semantic.MaxEncodedEventBytes/8)
		for n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		delta := semantic.OutputDelta{Index: 0, Role: semantic.RoleAssistant, Content: []semantic.ContentDelta{{Kind: kind, Text: text[:n]}}}
		if err := state.emit(semantic.Event{Kind: semantic.EventDelta, ID: state.id, Model: state.model, Created: state.created, Outputs: []semantic.OutputDelta{delta}, Translation: semantic.TranslationNone, MappingRevision: openaiwire.MappingRevision}); err != nil {
			return err
		}
		text = text[n:]
	}
	return nil
}

func (s *statelessStream) finish(state *responseStreamState, e openaiapi.ResponseStreamEvent, termination string) (string, []semantic.ContentDelta, error) {
	response := *e.Response
	if response.Status == "" {
		response.Status = strings.TrimPrefix(e.Type, "response.")
	} else if response.Status != strings.TrimPrefix(e.Type, "response.") {
		return "", nil, malformed("Mantle Responses terminal status mismatch", nil, true)
	}
	// Some streams provide only usage and identity in the terminal event.
	text, summary, refusal := s.text.String(), s.summary.String(), s.refusal.String()
	if len(response.Output) > 0 {
		result, err := openaiwire.DecodeStatelessOpenAIResponse(response)
		if err != nil {
			return "", nil, malformed("invalid Mantle Responses terminal output", err, true)
		}
		var answer strings.Builder
		var reasoning string
		choice := result.Choices[0]
		for _, part := range choice.Message.Content {
			switch part.Kind {
			case semantic.ContentReasoning:
				reasoning = part.Text
			case semantic.ContentText:
				if len(part.Citations) > 0 {
					return "", nil, malformed("unsupported Mantle streaming citations", nil, true)
				}
				answer.WriteString(part.Text)
			default:
				return "", nil, malformed("unsupported Mantle streaming output", nil, true)
			}
		}
		if choice.Termination == "refusal" {
			if refusal != "" && refusal != answer.String() {
				return "", nil, malformed("Mantle Responses refusal differs from deltas", nil, true)
			}
			refusal = answer.String()
			termination = "refusal"
		} else {
			if refusal != "" || (text != "" && text != answer.String()) {
				return "", nil, malformed("Mantle Responses text differs from deltas", nil, true)
			}
			text = answer.String()
		}
		if summary != "" && summary != reasoning {
			return "", nil, malformed("Mantle Responses summary differs from deltas", nil, true)
		}
		summary = reasoning
	}
	if refusal != "" && (text != "" || termination == "max_output") {
		return "", nil, malformed("inconsistent Mantle Responses refusal", nil, true)
	}
	if termination == "complete" && text == "" && refusal == "" && summary == "" {
		return "", nil, malformed("empty completed Mantle Responses stream", nil, true)
	}
	if s.summary.Len() == 0 {
		if err := state.emitText(semantic.ContentReasoning, summary); err != nil {
			return "", nil, err
		}
	}
	if refusal != "" || termination == "refusal" {
		return "refusal", []semantic.ContentDelta{{Kind: semantic.ContentText, Text: refusal}}, nil
	}
	if s.text.Len() == 0 {
		if err := state.emitText(semantic.ContentText, text); err != nil {
			return "", nil, err
		}
	}
	return termination, nil, nil
}
