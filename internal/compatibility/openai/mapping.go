package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/akz142857/Halro/internal/compatibility"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/semantic"
)

// Revision 2 preserves authenticated encrypted reasoning state in both directions.
const MappingRevision uint64 = 2

func DecodeGenerate(request openaiapi.ChatCompletionRequest) (semantic.GenerateRequest, error) {
	result := semantic.GenerateRequest{
		Operation: semantic.OperationGenerate,
		Source:    compatibility.SourceOf(compatibility.ProfileOpenAIChatCompletions),
		Mode:      semantic.ModePortable, RequestedModel: request.Model,
		Temperature: request.Temperature, TopP: request.TopP, Candidates: request.N,
		Seed: request.Seed, ReasoningEffort: request.ReasoningEffort, EndUserRef: request.User,
		Stream: request.Stream, IncludeUsage: request.StreamOptions != nil && request.StreamOptions.IncludeUsage,
		ParallelTools: cloneBool(request.ParallelToolCalls),
	}
	result.VisibleOutputTokenLimit = cloneInt64(request.MaxTokens)
	result.CompletionTokenLimit = cloneInt64(request.MaxCompletionTokens)
	stop, err := decodeStop(request.Stop)
	if err != nil {
		return semantic.GenerateRequest{}, err
	}
	result.Stop = stop
	for _, message := range request.Messages {
		converted, err := decodeMessage(message)
		if err != nil {
			return semantic.GenerateRequest{}, err
		}
		result.Messages = append(result.Messages, converted)
	}
	for _, tool := range request.Tools {
		if tool.Type != "function" {
			return semantic.GenerateRequest{}, errors.New("unsupported tool type")
		}
		result.Tools = append(result.Tools, semantic.Tool{Name: tool.Function.Name, Description: tool.Function.Description, Schema: bytes.Clone(tool.Function.Parameters), Strict: cloneBool(tool.Function.Strict)})
	}
	result.ToolChoice, err = decodeToolChoice(request.ToolChoice)
	if err != nil {
		return semantic.GenerateRequest{}, err
	}
	result.OutputFormat, err = decodeOutputFormat(request.ResponseFormat)
	if err != nil {
		return semantic.GenerateRequest{}, err
	}
	result.Requirements = result.DeriveRequirements()
	if err := result.Validate(); err != nil {
		return semantic.GenerateRequest{}, err
	}
	return result, nil
}

func RenderGenerateRequest(request semantic.GenerateRequest, providerModel string) (openaiapi.ChatCompletionRequest, error) {
	if err := request.Validate(); err != nil {
		return openaiapi.ChatCompletionRequest{}, err
	}
	result := openaiapi.ChatCompletionRequest{
		Model: providerModel, Stream: request.Stream, Temperature: cloneFloat(request.Temperature), TopP: cloneFloat(request.TopP),
		MaxTokens: cloneInt64(request.VisibleOutputTokenLimit), MaxCompletionTokens: cloneInt64(request.CompletionTokenLimit), N: cloneInt(request.Candidates), Seed: cloneInt64(request.Seed),
		ParallelToolCalls: cloneBool(request.ParallelTools), ReasoningEffort: request.ReasoningEffort, User: request.EndUserRef,
	}
	if request.Stream && request.IncludeUsage {
		result.StreamOptions = &openaiapi.StreamOptions{IncludeUsage: true}
	}
	for _, message := range request.Messages {
		converted, err := renderMessage(message)
		if err != nil {
			return openaiapi.ChatCompletionRequest{}, err
		}
		result.Messages = append(result.Messages, converted)
	}
	for _, tool := range request.Tools {
		result.Tools = append(result.Tools, openaiapi.Tool{Type: "function", Function: openaiapi.ToolFunction{Name: tool.Name, Description: tool.Description, Parameters: bytes.Clone(tool.Schema), Strict: cloneBool(tool.Strict)}})
	}
	result.ToolChoice = renderToolChoice(request.ToolChoice)
	result.ResponseFormat = renderOutputFormat(request.OutputFormat)
	result.Stop = renderStop(request.Stop)
	if err := result.Validate(); err != nil {
		return openaiapi.ChatCompletionRequest{}, err
	}
	return result, nil
}

func DecodeGenerateResult(response openaiapi.ChatCompletionResponse) (semantic.GenerateResult, error) {
	result := semantic.GenerateResult{ID: response.ID, Created: response.Created, Model: response.Model, Translation: semantic.TranslationNone, MappingRevision: MappingRevision}
	for _, choice := range response.Choices {
		messageSource := openaiapi.Message{Role: "assistant"}
		if choice.Message != nil {
			messageSource = *choice.Message
		}
		message, err := decodeMessage(messageSource)
		if err != nil {
			return semantic.GenerateResult{}, err
		}
		native := ""
		if choice.FinishReason != nil {
			native = *choice.FinishReason
		}
		result.Choices = append(result.Choices, semantic.GenerateChoice{Index: choice.Index, Message: message, Termination: normalizeTermination(native), NativeTermination: native})
	}
	result.Usage = decodeUsage(response.Usage)
	if err := result.Validate(); err != nil {
		return semantic.GenerateResult{}, err
	}
	return result, nil
}

func RenderGenerateResult(result semantic.GenerateResult) (openaiapi.ChatCompletionResponse, error) {
	if err := result.Validate(); err != nil {
		return openaiapi.ChatCompletionResponse{}, err
	}
	response := openaiapi.ChatCompletionResponse{ID: result.ID, Object: "chat.completion", Created: result.Created, Model: result.Model, Usage: renderUsage(result.Usage)}
	for _, choice := range result.Choices {
		message, err := renderMessage(choice.Message)
		if err != nil {
			return openaiapi.ChatCompletionResponse{}, err
		}
		finish := openAIFinishReason(choice.NativeTermination, choice.Termination)
		response.Choices = append(response.Choices, openaiapi.Choice{Index: choice.Index, Message: &message, FinishReason: stringPointer(finish)})
	}
	return response, nil
}

func DecodeEmbedding(request openaiapi.EmbeddingRequest) (semantic.EmbeddingRequest, error) {
	result := semantic.EmbeddingRequest{Operation: semantic.OperationEmbed, Source: semantic.Source{ProfileID: string(compatibility.ProfileOpenAIEmbeddings), ProfileRevision: 1}, Mode: semantic.ModePortable, RequestedModel: request.Model, Input: bytes.Clone(request.Input), Encoding: request.EncodingFormat, Dimensions: cloneInt64(request.Dimensions), EndUserRef: request.User}
	result.Requirements = result.DeriveRequirements()
	if err := result.Validate(); err != nil {
		return semantic.EmbeddingRequest{}, err
	}
	return result, nil
}

func RenderEmbeddingRequest(request semantic.EmbeddingRequest, providerModel string) (openaiapi.EmbeddingRequest, error) {
	if err := request.Validate(); err != nil {
		return openaiapi.EmbeddingRequest{}, err
	}
	result := openaiapi.EmbeddingRequest{Model: providerModel, Input: bytes.Clone(request.Input), EncodingFormat: request.Encoding, Dimensions: cloneInt64(request.Dimensions), User: request.EndUserRef}
	if err := result.Validate(); err != nil {
		return openaiapi.EmbeddingRequest{}, err
	}
	return result, nil
}

func DecodeEmbeddingResult(response openaiapi.EmbeddingResponse) (semantic.EmbeddingResult, error) {
	result := semantic.EmbeddingResult{Model: response.Model, Usage: decodeUsage(response.Usage), Translation: semantic.TranslationNone, MappingRevision: MappingRevision}
	for _, item := range response.Data {
		result.Data = append(result.Data, semantic.Embedding{Index: item.Index, Value: bytes.Clone(item.Embedding)})
	}
	if err := result.Validate(); err != nil {
		return semantic.EmbeddingResult{}, err
	}
	return result, nil
}

func DecodeUsage(usage *openaiapi.Usage) *semantic.Usage { return decodeUsage(usage) }

func RenderUsage(usage *semantic.Usage) *openaiapi.Usage { return renderUsage(usage) }

func RenderEmbeddingResult(result semantic.EmbeddingResult) (openaiapi.EmbeddingResponse, error) {
	if err := result.Validate(); err != nil {
		return openaiapi.EmbeddingResponse{}, err
	}
	response := openaiapi.EmbeddingResponse{Object: "list", Model: result.Model, Usage: renderUsage(result.Usage)}
	for _, item := range result.Data {
		response.Data = append(response.Data, openaiapi.EmbeddingData{Object: "embedding", Index: item.Index, Embedding: bytes.Clone(item.Value)})
	}
	return response, nil
}

func DecodeEvent(chunk openaiapi.ChatCompletionResponse) (semantic.Event, error) {
	revision := chunk.SemanticMappingRevision
	if revision == 0 {
		revision = MappingRevision
	}
	translation := semantic.TranslationLoss(chunk.SemanticTranslation)
	if translation == "" {
		translation = semantic.TranslationNone
	}
	event := semantic.Event{ID: chunk.ID, Created: chunk.Created, Model: chunk.Model, MappingRevision: revision, Translation: translation}
	if len(chunk.Choices) > 0 {
		event.Kind = semantic.EventDelta
		for _, source := range chunk.Choices {
			if source.Delta == nil {
				return semantic.Event{}, errors.New("streaming choice is missing delta")
			}
			output := semantic.OutputDelta{Index: source.Index, Role: semantic.Role(source.Delta.Role)}
			if len(source.Delta.Content) > 0 {
				text, ok := openaiapi.DecodeTextContent(source.Delta.Content)
				if !ok {
					return semantic.Event{}, errors.New("streaming content delta is not text")
				}
				output.Content = append(output.Content, semantic.ContentDelta{Kind: semantic.ContentText, Text: text})
			}
			if source.Delta.ReasoningContent != "" || source.Delta.EncryptedContent != "" {
				output.Content = append(output.Content, semantic.ContentDelta{Kind: semantic.ContentReasoning, Text: source.Delta.ReasoningContent, EncryptedContent: source.Delta.EncryptedContent})
			}
			for _, call := range source.Delta.ToolCalls {
				output.Content = append(output.Content, semantic.ContentDelta{Kind: semantic.ContentToolCall, ToolIndex: cloneInt(call.Index), CallID: call.ID, Name: call.Function.Name, ArgumentsFragment: call.Function.Arguments})
			}
			if source.FinishReason != nil {
				output.NativeTermination = *source.FinishReason
				output.Termination = normalizeTermination(*source.FinishReason)
			}
			event.Outputs = append(event.Outputs, output)
		}
	} else if chunk.Usage != nil {
		event.Kind = semantic.EventUsage
	}
	event.Usage = decodeUsage(chunk.Usage)
	if err := event.Validate(); err != nil {
		return semantic.Event{}, err
	}
	return event, nil
}

func RenderEvent(event semantic.Event) (openaiapi.ChatCompletionResponse, error) {
	if err := event.Validate(); err != nil {
		return openaiapi.ChatCompletionResponse{}, err
	}
	chunk := openaiapi.ChatCompletionResponse{ID: event.ID, Object: "chat.completion.chunk", Created: event.Created, Model: event.Model, Usage: renderUsage(event.Usage), SemanticMappingRevision: event.MappingRevision, SemanticTranslation: string(event.Translation)}
	for _, source := range event.Outputs {
		delta := &openaiapi.Message{Role: string(source.Role)}
		for _, content := range source.Content {
			switch content.Kind {
			case semantic.ContentText:
				delta.Content = openaiapi.TextContent(content.Text)
			case semantic.ContentReasoning:
				delta.ReasoningContent = content.Text
				delta.EncryptedContent = content.EncryptedContent
			case semantic.ContentToolCall:
				delta.ToolCalls = append(delta.ToolCalls, openaiapi.ToolCall{Index: cloneInt(content.ToolIndex), ID: content.CallID, Type: "function", Function: openaiapi.ToolCallFunction{Name: content.Name, Arguments: content.ArgumentsFragment}})
			}
		}
		finish := openAIFinishReason(source.NativeTermination, source.Termination)
		chunk.Choices = append(chunk.Choices, openaiapi.Choice{Index: source.Index, Delta: delta, FinishReason: stringPointer(finish)})
	}
	return chunk, nil
}

func decodeMessage(message openaiapi.Message) (semantic.Message, error) {
	result := semantic.Message{Role: semantic.Role(message.Role), Name: message.Name}
	if len(message.Content) > 0 && !bytes.Equal(bytes.TrimSpace(message.Content), []byte("null")) {
		if text, ok := openaiapi.DecodeTextContent(message.Content); ok {
			kind := semantic.ContentText
			if message.Role == "tool" {
				kind = semantic.ContentToolResult
			}
			result.Content = append(result.Content, semantic.Content{Kind: kind, Text: text, CallID: message.ToolCallID})
		} else {
			var parts []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL    string `json:"url"`
					Detail string `json:"detail"`
				} `json:"image_url"`
				URL    string `json:"url"`
				Detail string `json:"detail"`
			}
			if err := json.Unmarshal(message.Content, &parts); err != nil {
				return semantic.Message{}, errors.New("unsupported message content")
			}
			for _, part := range parts {
				switch part.Type {
				case "text", "input_text":
					kind := semantic.ContentText
					if message.Role == "tool" {
						kind = semantic.ContentToolResult
					}
					result.Content = append(result.Content, semantic.Content{Kind: kind, Text: part.Text, CallID: message.ToolCallID})
				case "image", "image_url", "input_image":
					url, detail := part.ImageURL.URL, part.ImageURL.Detail
					if url == "" {
						url, detail = part.URL, part.Detail
					}
					result.Content = append(result.Content, semantic.Content{Kind: semantic.ContentInputImage, URL: url, Detail: detail})
				default:
					return semantic.Message{}, fmt.Errorf("unsupported message content type %q", part.Type)
				}
			}
		}
	}
	if message.ReasoningContent != "" || message.EncryptedContent != "" {
		result.Content = append(result.Content, semantic.Content{Kind: semantic.ContentReasoning, Text: message.ReasoningContent, EncryptedContent: message.EncryptedContent})
	}
	for _, call := range message.ToolCalls {
		result.Content = append(result.Content, semantic.Content{Kind: semantic.ContentToolCall, CallID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments})
	}
	if err := result.Validate(); err != nil {
		return semantic.Message{}, err
	}
	return result, nil
}

func renderMessage(message semantic.Message) (openaiapi.Message, error) {
	if err := message.Validate(); err != nil {
		return openaiapi.Message{}, err
	}
	result := openaiapi.Message{Role: string(message.Role), Name: message.Name}
	var textParts []string
	var rich []map[string]any
	var toolResults []string
	for _, part := range message.Content {
		switch part.Kind {
		case semantic.ContentText:
			// Citations are attribution, not decoration: the Chat wire has no
			// member for them, and a cited answer rendered without its sources
			// reads as the model's own knowledge. Refuse rather than strip.
			if len(part.Citations) > 0 {
				return openaiapi.Message{}, errors.New("cited text is not portable to Chat Completions")
			}
			textParts = append(textParts, part.Text)
			rich = append(rich, map[string]any{"type": "text", "text": part.Text})
		case semantic.ContentInputImage:
			image := map[string]any{"url": part.URL}
			if part.Detail != "" {
				image["detail"] = part.Detail
			}
			rich = append(rich, map[string]any{"type": "image_url", "image_url": image})
		case semantic.ContentReasoning:
			result.ReasoningContent = part.Text
			result.EncryptedContent = part.EncryptedContent
		case semantic.ContentToolCall:
			result.ToolCalls = append(result.ToolCalls, openaiapi.ToolCall{ID: part.CallID, Type: "function", Function: openaiapi.ToolCallFunction{Name: part.Name, Arguments: part.Arguments}})
		case semantic.ContentToolResult:
			result.ToolCallID = part.CallID
			toolResults = append(toolResults, part.Text)
		default:
			// Silence here used to mean "dropped": a content kind this renderer
			// did not know about produced a message without it, and the caller
			// was answered as though they had never sent it. A kind the Chat wire
			// cannot carry is a request this profile cannot serve.
			return openaiapi.Message{}, errors.New("content kind is not portable to Chat Completions")
		}
	}
	if len(toolResults) == 1 {
		result.Content = openaiapi.TextContent(toolResults[0])
	}
	if len(toolResults) > 1 {
		parts := make([]map[string]string, 0, len(toolResults))
		for _, text := range toolResults {
			parts = append(parts, map[string]string{"type": "text", "text": text})
		}
		result.Content, _ = json.Marshal(parts)
	}
	if len(result.Content) == 0 && len(rich) > 0 {
		if len(rich) == len(textParts) && len(textParts) == 1 {
			result.Content = openaiapi.TextContent(textParts[0])
		} else {
			result.Content, _ = json.Marshal(rich)
		}
	}
	return result, nil
}

func decodeStop(raw json.RawMessage) ([]string, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var many []string
	if json.Unmarshal(raw, &many) != nil {
		return nil, errors.New("stop must be a string or string array")
	}
	return many, nil
}
func renderStop(values []string) json.RawMessage {
	if len(values) == 0 {
		return nil
	}
	if len(values) == 1 {
		v, _ := json.Marshal(values[0])
		return v
	}
	v, _ := json.Marshal(values)
	return v
}
func decodeToolChoice(raw json.RawMessage) (*semantic.ToolChoice, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var mode string
	if json.Unmarshal(raw, &mode) == nil {
		choice := &semantic.ToolChoice{Mode: semantic.ToolChoiceMode(mode)}
		if mode != "auto" && mode != "none" && mode != "required" {
			return nil, errors.New("unsupported tool choice")
		}
		return choice, nil
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &obj) != nil || obj.Type != "function" || obj.Function.Name == "" {
		return nil, errors.New("unsupported tool choice")
	}
	return &semantic.ToolChoice{Mode: semantic.ToolChoiceNamed, Name: obj.Function.Name}, nil
}
func renderToolChoice(choice *semantic.ToolChoice) json.RawMessage {
	if choice == nil {
		return nil
	}
	if choice.Mode != semantic.ToolChoiceNamed {
		v, _ := json.Marshal(string(choice.Mode))
		return v
	}
	v, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]string{"name": choice.Name}})
	return v
}
func decodeOutputFormat(raw json.RawMessage) (*semantic.OutputFormat, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var obj struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Schema      json.RawMessage `json:"schema"`
			Strict      bool            `json:"strict"`
		} `json:"json_schema"`
	}
	if strictUnmarshal(raw, &obj) != nil {
		return nil, errors.New("invalid response format")
	}
	f := &semantic.OutputFormat{Kind: semantic.OutputFormatKind(obj.Type)}
	if obj.Type == "json_schema" {
		f.Name = obj.JSONSchema.Name
		f.Description = obj.JSONSchema.Description
		f.Schema = bytes.Clone(obj.JSONSchema.Schema)
		f.Strict = obj.JSONSchema.Strict
	}
	return f, nil
}
func renderOutputFormat(format *semantic.OutputFormat) json.RawMessage {
	if format == nil {
		return nil
	}
	var value any = map[string]any{"type": format.Kind}
	if format.Kind == semantic.OutputJSONSchema {
		schema := map[string]any{"name": format.Name, "schema": json.RawMessage(format.Schema), "strict": format.Strict}
		if format.Description != "" {
			schema["description"] = format.Description
		}
		value = map[string]any{"type": "json_schema", "json_schema": schema}
	}
	raw, _ := json.Marshal(value)
	return raw
}

func strictUnmarshal(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("multiple JSON values")
	}
	return nil
}
func decodeUsage(usage *openaiapi.Usage) *semantic.Usage {
	if usage == nil {
		return nil
	}
	// PromptTokens already counts the cached span on this wire shape, so the
	// tiers map straight onto the subset convention semantic.Usage documents.
	decoded := &semantic.Usage{
		InputTokens:               usage.PromptTokens,
		CachedInputTokens:         usage.CachedPromptTokens(),
		CacheWriteInputTokens:     usage.CacheWritePromptTokens(),
		CacheWriteLongInputTokens: usage.CacheWriteLongTokens,
		CacheWriteTTLPair:         semantic.CacheWriteTTLPair(usage.CacheWriteTTLPair),
		InputIncomplete:           usage.InputIncomplete,
		OutputIncomplete:          usage.OutputIncomplete,
		OutputTokens:              usage.CompletionTokens,
		ReasoningTokens:           usage.ReasoningTokens(),
		AudioTokens:               usage.AudioTokens(),
		TotalTokens:               usage.TotalTokens,
		Source:                    semantic.UsageProviderReported,
	}
	if usage.LocallyEstimated {
		decoded.Source = semantic.UsageLocallyEstimated
	}
	// DeepSeek partitions the prompt into hit and miss counters instead of
	// nesting the read tier in prompt_tokens_details, and documents
	// prompt_tokens = hit + miss — already the subset convention above, so the
	// tiers map straight across. The one shape that would mis-price silently is
	// the other reading of the same two numbers: a prompt_tokens counting only
	// the misses, the way Anthropic reports input_tokens. That reading is
	// detectable, because it is the only one where the partition overruns the
	// prompt it belongs to, and under it InputTokens has to be the sum for
	// "every prompt token the provider processed" to stay true.
	if partition := usage.PromptCacheHitTokens + usage.PromptCacheMissTokens; partition > decoded.InputTokens {
		decoded.InputTokens = partition
	}
	retainUsageSubsets(decoded)
	// The cache tiers partition InputTokens rather than adding to it, and
	// semantic validation refuses a sum that overruns it — which would cost the
	// attempt its provider-reported usage entirely. Clamping instead settles the
	// disputed span at the ordinary input rate, the more expensive of the two
	// readings, rather than dropping to an estimate.
	if room := decoded.InputTokens - decoded.CacheWriteInputTokens; decoded.CachedInputTokens > room {
		decoded.CachedInputTokens = max(room, 0)
	}
	// A provider that under-reports its own total would otherwise fail semantic
	// validation, which costs the request its provider-reported usage entirely
	// and silently downgrades the attempt to an estimate.
	if sum := decoded.InputTokens + decoded.OutputTokens; decoded.TotalTokens < sum {
		decoded.TotalTokens = sum
	}
	return decoded
}

// A missing parent counter must not erase observed cache or reasoning tokens.
func retainUsageSubsets(u *semantic.Usage) {
	if u.InputIncomplete {
		u.InputTokens = max(u.InputTokens, u.CachedInputTokens+u.CacheWriteInputTokens)
	}
	if u.ReasoningTokens > u.OutputTokens {
		// Reasoning is an observed lower bound, never an extra charge
		// on top of the output total.
		u.Inconsistent = !u.OutputIncomplete
		u.OutputTokens = u.ReasoningTokens
	}
	if !u.InputIncomplete && !u.OutputIncomplete && u.TotalTokens > 0 && u.TotalTokens != u.InputTokens+u.OutputTokens {
		u.Inconsistent = true
	}
	// A reported total fully accounted for by those subsets leaves
	// nothing to estimate. Check before normalizing a missing total.
	if u.InputIncomplete && u.OutputIncomplete && u.TotalTokens > 0 &&
		u.TotalTokens-u.InputTokens == u.OutputTokens {
		u.InputIncomplete, u.OutputIncomplete = false, false
	}
}

// MergeStreamUsage combines cumulative counters. Replace a side when it is reported,
// otherwise retain the previous observation without summing frames.
func MergeStreamUsage(prev, next *semantic.Usage) *semantic.Usage {
	if prev == nil {
		return next
	}
	if next == nil || (next.InputIncomplete && next.OutputIncomplete && next.TotalTokens == 0) {
		return prev
	}
	if !next.InputIncomplete && !next.OutputIncomplete {
		return next
	}
	merged := *next
	if next.InputIncomplete && !prev.InputIncomplete && prev.InputTokens >= next.InputTokens {
		merged.InputIncomplete = false
		merged.InputTokens = prev.InputTokens
		if next.CachedInputTokens == 0 && next.CacheWriteInputTokens == 0 {
			merged.CachedInputTokens = prev.CachedInputTokens
			merged.CacheWriteInputTokens = prev.CacheWriteInputTokens
			merged.CacheWriteLongInputTokens = prev.CacheWriteLongInputTokens
			merged.CacheWriteTTLPair = prev.CacheWriteTTLPair
		}
	}
	if next.InputIncomplete && next.OutputIncomplete && !merged.InputIncomplete && next.TotalTokens > next.InputTokens+next.OutputTokens && next.TotalTokens-merged.InputTokens >= next.OutputTokens {
		merged.OutputTokens = next.TotalTokens - merged.InputTokens
		merged.OutputIncomplete = false
	} else if next.OutputIncomplete && prev.OutputTokens > next.OutputTokens {
		merged.OutputTokens = prev.OutputTokens
		merged.ReasoningTokens = prev.ReasoningTokens
	}
	merged.TotalTokens = max(merged.TotalTokens, merged.InputTokens+merged.OutputTokens)
	return &merged
}

// MergeChatUsage preserves the original provider fields for complete frames.
func MergeChatUsage(prev, next *openaiapi.Usage) *openaiapi.Usage {
	if next == nil {
		return prev
	}
	if prev == nil || (!next.InputIncomplete && !next.OutputIncomplete) {
		return next
	}
	return renderUsage(MergeStreamUsage(decodeUsage(prev), decodeUsage(next)))
}

func renderUsage(usage *semantic.Usage) *openaiapi.Usage {
	if usage == nil {
		return nil
	}
	rendered := &openaiapi.Usage{
		LocallyEstimated:     usage.Source == semantic.UsageLocallyEstimated,
		PromptTokens:         usage.InputTokens,
		CompletionTokens:     usage.OutputTokens,
		TotalTokens:          usage.TotalTokens,
		CacheWriteTokens:     usage.CacheWriteInputTokens,
		CacheWriteLongTokens: usage.CacheWriteLongInputTokens,
		CacheWriteTTLPair:    string(usage.CacheWriteTTLPair),
		InputIncomplete:      usage.InputIncomplete,
		OutputIncomplete:     usage.OutputIncomplete,
	}
	rendered.SetCachedPromptTokens(usage.CachedInputTokens)
	if usage.CacheWriteInputTokens != 0 {
		if rendered.PromptTokensDetails == nil {
			rendered.PromptTokensDetails = &openaiapi.PromptTokenDetails{}
		}
		rendered.PromptTokensDetails.CacheWriteTokens = usage.CacheWriteInputTokens
	}
	rendered.SetReasoningTokens(usage.ReasoningTokens)
	return rendered
}

// openAIFinishReason decides what goes in an OpenAI-shaped finish_reason.
//
// The provider's own word is preferred when it is already one this wire format
// defines, which keeps an OpenAI upstream's exact answer intact — including
// legacy values this mapping does not otherwise model. For every other upstream
// it is the wrong vocabulary for the field: Anthropic ends a turn with
// "end_turn", Bedrock with "end_turn", Gemini with "STOP", and none of those are
// values an OpenAI client can read. Emitting them produced a finish_reason no
// SDK recognized, and made /v1/responses refuse its own gateway's answer as
// unrepresentable — a 502 for a request the upstream had completed normally.
func openAIFinishReason(native, termination string) string {
	switch native {
	case "stop", "length", "tool_calls", "content_filter", "function_call":
		return native
	}
	return renderTermination(termination)
}

func normalizeTermination(value string) string {
	switch value {
	case "":
		return ""
	case "stop":
		return "complete"
	case "length":
		return "max_output"
	case "tool_calls":
		return "tool_call"
	case "content_filter":
		return "refusal"
	default:
		return "unknown"
	}
}
func renderTermination(value string) string {
	switch value {
	case "complete":
		return "stop"
	case "max_output":
		return "length"
	case "tool_call":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	case "unknown":
		return "unknown"
	default:
		return ""
	}
}
func cloneBool(v *bool) *bool {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}
func cloneInt(v *int) *int {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}
func cloneInt64(v *int64) *int64 {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}
func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}
func cloneString(v *string) *string {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}
func stringPointer(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
