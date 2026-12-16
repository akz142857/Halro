package openai

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/akz142857/Halro/internal/compatibility"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/semantic"
)

// RenderProviderResponseRequest converts the canonical Generate subset to the
// stateless Responses wire used by Provider primitives such as Bedrock Mantle.
// Store is always explicit false so an upstream default can never create a
// provider-owned resource behind Halro's stateless facade.
func RenderProviderResponseRequest(request semantic.GenerateRequest, providerModel string) (openaiapi.ResponseRequest, error) {
	if err := request.Validate(); err != nil {
		return openaiapi.ResponseRequest{}, err
	}
	if request.Candidates != nil && *request.Candidates > 1 {
		return openaiapi.ResponseRequest{}, errors.New("multiple candidates are not portable to stateless Responses")
	}
	if len(request.Stop) > 0 {
		return openaiapi.ResponseRequest{}, errors.New("stop sequences are not portable to stateless Responses")
	}
	if request.Seed != nil {
		return openaiapi.ResponseRequest{}, errors.New("seed is not portable to stateless Responses")
	}
	store := false
	result := openaiapi.ResponseRequest{
		Model: providerModel, Stream: request.Stream, Store: &store,
		Temperature: cloneFloat(request.Temperature), TopP: cloneFloat(request.TopP),
		ParallelToolCalls: cloneBool(request.ParallelTools), User: request.EndUserRef,
	}
	if request.CompletionTokenLimit != nil {
		result.MaxOutputTokens = cloneInt64(request.CompletionTokenLimit)
	} else {
		result.MaxOutputTokens = cloneInt64(request.VisibleOutputTokenLimit)
	}
	items, err := renderProviderResponseItems(request.Messages)
	if err != nil {
		return openaiapi.ResponseRequest{}, err
	}
	result.Input, err = json.Marshal(items)
	if err != nil {
		return openaiapi.ResponseRequest{}, err
	}
	for _, tool := range request.Tools {
		if tool.ProviderExecuted() {
			if tool.Name != semantic.ProviderToolWebSearch {
				return openaiapi.ResponseRequest{}, errors.New("provider-executed tool is not portable to Responses")
			}
			result.Tools = append(result.Tools, openaiapi.ResponseTool{Type: openaiapi.ProviderExecutedToolWebSearch})
			continue
		}
		strict := cloneBool(tool.Strict)
		if strict == nil && request.Source.ProfileID == "openai.chat-completions.v1" {
			strict = new(bool)
		}
		result.Tools = append(result.Tools, openaiapi.ResponseTool{Type: "function", Name: tool.Name, Description: tool.Description, Parameters: bytes.Clone(tool.Schema), Strict: strict})
	}
	result.ToolChoice, err = renderProviderResponseToolChoice(request.ToolChoice)
	if err != nil {
		return openaiapi.ResponseRequest{}, err
	}
	if request.OutputFormat != nil {
		result.Text = &openaiapi.ResponseTextConfig{Format: openaiapi.ResponseTextFormat{Type: string(request.OutputFormat.Kind), Name: request.OutputFormat.Name, Description: request.OutputFormat.Description, Schema: bytes.Clone(request.OutputFormat.Schema), Strict: request.OutputFormat.Strict}}
	}
	if request.ReasoningEffort != "" || request.ReasoningSummary != "" {
		result.Reasoning = &openaiapi.ResponseReasoning{Effort: request.ReasoningEffort, Summary: request.ReasoningSummary}
	}
	return result, result.Validate()
}

func renderProviderResponseItems(messages []semantic.Message) ([]openaiapi.ResponseInputItem, error) {
	items := make([]openaiapi.ResponseInputItem, 0, len(messages))
	var pending responseReasoningState
	var consumed []bool
	appendReasoning := func(item openaiapi.ResponseOutputItem) {
		items = append(items, openaiapi.ResponseInputItem{Type: "reasoning", ID: item.ID, Summary: item.Summary, EncryptedContent: item.EncryptedContent})
	}
	flushReasoning := func(callID string) {
		for index, item := range pending.Items {
			if !consumed[index] && pending.BeforeCalls[index] == callID {
				appendReasoning(item)
				consumed[index] = true
			}
		}
	}
	pendingComplete := func() bool {
		for _, done := range consumed {
			if !done {
				return false
			}
		}
		return true
	}
	for _, message := range messages {
		parts := make([]openaiapi.ResponseInputContent, 0, len(message.Content))
		flush := func() error {
			if len(parts) == 0 {
				return nil
			}
			content, err := json.Marshal(parts)
			if err != nil {
				return err
			}
			items = append(items, openaiapi.ResponseInputItem{Type: "message", Role: string(message.Role), Content: content})
			parts = nil
			return nil
		}
		for _, content := range message.Content {
			switch content.Kind {
			case semantic.ContentText:
				kind := "input_text"
				if message.Role == semantic.RoleAssistant {
					kind = "output_text"
				}
				parts = append(parts, openaiapi.ResponseInputContent{Type: kind, Text: content.Text})
			case semantic.ContentInputImage:
				parts = append(parts, openaiapi.ResponseInputContent{Type: "input_image", ImageURL: content.URL, Detail: content.Detail})
			case semantic.ContentReasoning:
				if err := flush(); err != nil {
					return nil, err
				}
				state, err := decodeResponseReasoningState(content)
				if err != nil {
					return nil, err
				}
				if len(state.BeforeCalls) == 0 {
					for _, item := range state.Items {
						appendReasoning(item)
					}
				} else {
					if !pendingComplete() {
						return nil, errors.New("reasoning replay is missing its associated tool call")
					}
					pending = state
					consumed = make([]bool, len(state.Items))
				}

			case semantic.ContentToolCall:
				if err := flush(); err != nil {
					return nil, err
				}
				flushReasoning(content.CallID)
				items = append(items, openaiapi.ResponseInputItem{Type: "function_call", CallID: content.CallID, Name: content.Name, Arguments: content.Arguments})
			case semantic.ContentToolResult:
				if err := flush(); err != nil {
					return nil, err
				}
				output, _ := json.Marshal(content.Text)
				items = append(items, openaiapi.ResponseInputItem{Type: "function_call_output", CallID: content.CallID, Output: output})
			default:
				return nil, errors.New("content is not portable to Responses")
			}
		}
		if err := flush(); err != nil {
			return nil, err
		}
		flushReasoning("")
	}
	if !pendingComplete() {
		return nil, errors.New("reasoning replay is missing its associated tool call")
	}
	return items, nil
}

func renderProviderResponseToolChoice(choice *semantic.ToolChoice) (json.RawMessage, error) {
	if choice == nil {
		return nil, nil
	}
	if choice.Mode == semantic.ToolChoiceNamed {
		return json.Marshal(map[string]string{"type": "function", "name": choice.Name})
	}
	return json.Marshal(string(choice.Mode))
}

func DecodeProviderResponse(response openaiapi.Response) (semantic.GenerateResult, error) {
	return decodeProviderResponse(response, rejectReasoning, DecodeResponseUsage(response.Usage))
}

func DecodeOpenAIProviderResponse(response openaiapi.Response) (semantic.GenerateResult, error) {
	return DecodeOpenAIProviderResponseWithUsage(response, DecodeResponseUsage(response.Usage))
}

// DecodeOpenAIProviderResponseWithUsage also accepts the usage a stream has
// already normalized for settlement, even if the output fails validation.
func DecodeOpenAIProviderResponseWithUsage(response openaiapi.Response, usage *semantic.Usage) (semantic.GenerateResult, error) {
	return decodeProviderResponse(response, replayReasoning, usage)
}

type reasoningMode uint8

const (
	rejectReasoning reasoningMode = iota
	replayReasoning
	summaryOnly
)

// DecodeStatelessOpenAIResponse validates reasoning items without building a
// replay envelope. Mantle accepts no replay input, even for an empty summary.
func DecodeStatelessOpenAIResponse(response openaiapi.Response) (semantic.GenerateResult, error) {
	return decodeProviderResponse(response, summaryOnly, DecodeResponseUsage(response.Usage))
}

func decodeProviderResponse(response openaiapi.Response, reasoning reasoningMode, usage *semantic.Usage) (semantic.GenerateResult, error) {
	if response.ID == "" || response.Model == "" || (response.Status != "completed" && response.Status != "incomplete") {
		return semantic.GenerateResult{}, errors.New("provider Responses result identity is invalid")
	}
	message := semantic.Message{Role: semantic.RoleAssistant}
	var reasoningItems []openaiapi.ResponseOutputItem
	var beforeCalls []string
	toolCalls := false
	refused := false
	for outputIndex, item := range response.Output {
		switch item.Type {
		case "reasoning":
			if reasoning == rejectReasoning {
				return semantic.GenerateResult{}, errors.New("provider Responses reasoning is unsupported")
			}
			reasoningItems = append(reasoningItems, item)
			if reasoning == summaryOnly {
				continue
			}
			before := ""
			for _, later := range response.Output[outputIndex+1:] {
				if later.Type == "function_call" {
					before = later.CallID
					break
				}
			}
			beforeCalls = append(beforeCalls, before)
		case "message":
			for _, content := range item.Content {
				switch content.Type {
				case "output_text":
					citations, err := decodeProviderAnnotations(content)
					if err != nil {
						return semantic.GenerateResult{}, err
					}
					message.Content = append(message.Content, semantic.Content{Kind: semantic.ContentText, Text: content.Text, Citations: citations})
				case "refusal":
					refused = true
					if len(content.Annotations) > 0 {
						return semantic.GenerateResult{}, errors.New("provider Responses refusal carries annotations")
					}
					message.Content = append(message.Content, semantic.Content{Kind: semantic.ContentText, Text: content.Refusal})
				default:
					return semantic.GenerateResult{}, errors.New("provider Responses output content is unsupported")
				}
			}
		case "function_call":
			toolCalls = true
			if item.CallID == "" || item.Name == "" || (response.Status == "completed" && !json.Valid([]byte(item.Arguments))) {
				return semantic.GenerateResult{}, errors.New("provider Responses function call is invalid")
			}
			message.Content = append(message.Content, semantic.Content{Kind: semantic.ContentToolCall, CallID: item.CallID, Name: item.Name, Arguments: item.Arguments})
		case openaiapi.OutputItemWebSearchCall:
			// The upstream reporting a search it already ran. The query is kept
			// because it is the model's own words and the only part of the call a
			// reader can weigh against the answer; an action shape this mapping
			// does not know is refused rather than reported as a bare "a search
			// happened".
			if item.ID == "" || item.Status == "" {
				return semantic.GenerateResult{}, errors.New("provider Responses web search call is invalid")
			}
			query := ""
			if item.Action != nil {
				if item.Action.Type != openaiapi.ToolActionSearch {
					return semantic.GenerateResult{}, errors.New("provider Responses tool action is unsupported")
				}
				query = item.Action.Query
			}
			message.Content = append(message.Content, semantic.Content{
				Kind: semantic.ContentProviderToolCall, CallID: item.ID,
				Name: semantic.ProviderToolWebSearch, Status: item.Status, Text: query,
			})
		default:
			return semantic.GenerateResult{}, errors.New("provider Responses output item is unsupported")
		}
	}
	if reasoning == summaryOnly {
		summary, err := responseReasoningSummary(reasoningItems)
		if err != nil {
			return semantic.GenerateResult{}, err
		}
		if summary != "" {
			message.Content = append([]semantic.Content{{Kind: semantic.ContentReasoning, Text: summary}}, message.Content...)
		}
		// The model can exhaust its output budget before producing visible text.
		if len(message.Content) == 0 && response.Status == "incomplete" {
			message.Content = []semantic.Content{{Kind: semantic.ContentText}}
		}
	} else if len(reasoningItems) > 0 {
		part, err := responseReasoningContent(responseReasoningState{Items: reasoningItems, BeforeCalls: beforeCalls})
		if err != nil {
			return semantic.GenerateResult{}, err
		}
		message.Content = append([]semantic.Content{part}, message.Content...)
	}
	if len(message.Content) == 0 {
		return semantic.GenerateResult{}, errors.New("provider Responses result has no portable output")
	}
	termination := "complete"
	if refused {
		termination = "refusal"
	}
	if toolCalls {
		termination = "tool_call"
	}
	if response.Status == "incomplete" {
		termination = "max_output"
	}
	result := semantic.GenerateResult{ID: response.ID, Created: response.CreatedAt, Model: response.Model, Choices: []semantic.GenerateChoice{{Index: 0, Message: message, Termination: termination, NativeTermination: response.Status}}, Usage: usage, Translation: semantic.TranslationNone, MappingRevision: MappingRevision}
	return result, result.Validate()
}

// decodeProviderAnnotations converts the sources an upstream attributed spans of
// its answer to. An annotation kind this mapping does not model is refused: a
// citation dropped on the way through is an answer that looks like the model's
// own knowledge.
func decodeProviderAnnotations(content openaiapi.ResponseOutputContent) ([]semantic.Citation, error) {
	if len(content.Annotations) == 0 {
		return nil, nil
	}
	citations := make([]semantic.Citation, 0, len(content.Annotations))
	for _, annotation := range content.Annotations {
		if annotation.Type != openaiapi.AnnotationURLCitation || annotation.URL == "" {
			return nil, errors.New("provider Responses annotation is unsupported")
		}
		// A span that does not point into the text it annotates cannot be
		// rendered back, and a citation attached to the wrong words is worse than
		// none. Out-of-range spans are clamped away rather than carried: the
		// source is still reported, the false precision is not.
		start, end := annotation.StartIndex, annotation.EndIndex
		if start < 0 || end < start || end > len(content.Text) {
			start, end = 0, 0
		}
		citations = append(citations, semantic.Citation{
			URL: annotation.URL, Title: annotation.Title, StartIndex: start, EndIndex: end,
		})
	}
	return citations, nil
}

// DecodeResponseUsage retains provider-reported tiers even when a later stream
// validation fails, so accounting need not estimate a known bill.
func DecodeResponseUsage(usage *openaiapi.ResponseUsage) *semantic.Usage {
	if usage == nil {
		return nil
	}
	// input_tokens already counts the cached span on the Responses API, so the
	// cached detail is a subset and must not be added onto the total.
	decoded := &semantic.Usage{
		InputIncomplete: usage.InputIncomplete, OutputIncomplete: usage.OutputIncomplete,
		InputTokens:           usage.InputTokens,
		CachedInputTokens:     usage.InputTokensDetails.CachedTokens,
		CacheWriteInputTokens: usage.InputTokensDetails.CacheWriteTokens,
		OutputTokens:          usage.OutputTokens,
		ReasoningTokens:       usage.OutputTokensDetails.ReasoningTokens,
		AudioTokens:           usage.InputTokensDetails.AudioTokens + usage.OutputTokensDetails.AudioTokens,
		TotalTokens:           usage.TotalTokens,
		Source:                semantic.UsageProviderReported,
	}
	if detail := usage.InputTokensDetails.CacheWriteTokensDetails; detail != nil {
		var exact bool
		decoded.CacheWriteLongInputTokens, exact = compatibility.NormalizeCacheWriteLong(decoded.CacheWriteInputTokens, detail.TTL30mTokens, detail.TTL12hTokens)
		if exact {
			decoded.CacheWriteTTLPair = semantic.CacheWriteTTL30m12h
		}
	}
	retainUsageSubsets(decoded)
	if sum := decoded.InputTokens + decoded.OutputTokens; decoded.TotalTokens < sum {
		decoded.TotalTokens = sum
	}
	return decoded
}
