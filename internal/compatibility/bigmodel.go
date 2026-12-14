package compatibility

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/semantic"
)

// BigModelEffortLevels is the depth ladder exposed by the current GLM thinking
// contract. The exact per-model subset is enforced below.
var BigModelEffortLevels = []string{"low", "high", "max"}

type BigModelThinking struct {
	Type          string `json:"type"`
	ClearThinking *bool  `json:"clear_thinking,omitempty"`
}

// BigModelChatRequest is the documented common subset of the mainland
// BigModel and international Z.AI Chat Completions requests. It is intentionally
// not embedded from openaiapi.ChatCompletionRequest: doing that would put
// OpenAI-only members on the wire whenever that type grows.
type BigModelChatRequest struct {
	Model           string              `json:"model"`
	Messages        []openaiapi.Message `json:"messages"`
	Stream          bool                `json:"stream,omitempty"`
	ToolStream      bool                `json:"tool_stream,omitempty"`
	Thinking        *BigModelThinking   `json:"thinking,omitempty"`
	ReasoningEffort string              `json:"reasoning_effort,omitempty"`
	Temperature     *float64            `json:"temperature,omitempty"`
	TopP            *float64            `json:"top_p,omitempty"`
	MaxTokens       *int64              `json:"max_tokens,omitempty"`
	Tools           []openaiapi.Tool    `json:"tools,omitempty"`
	ToolChoice      json.RawMessage     `json:"tool_choice,omitempty"`
	Stop            json.RawMessage     `json:"stop,omitempty"`
	ResponseFormat  json.RawMessage     `json:"response_format,omitempty"`
	RequestID       string              `json:"request_id,omitempty"`
	UserID          string              `json:"user_id,omitempty"`
}

type bigModelReasoningMode int

const (
	bigModelReasoningUnknown bigModelReasoningMode = iota
	bigModelNoReasoning
	bigModelDefaultOnDisableable
	bigModelEffortReasoningDisableable
	bigModelForcedEffortReasoning
)

// bigModelReasoningFor is deliberately keyed by profile and exact model. The
// regional catalogues are different products, and treating every unknown name
// as a non-reasoning model was the bug this table replaces: thinking defaults
// on upstream, so an omitted switch inverted an explicit `none` request.
func bigModelReasoningFor(profileID domain.ProviderProfileID, model string) bigModelReasoningMode {
	if profileID == domain.ProfileBigModelCNCodingChat || profileID == domain.ProfileBigModelGlobalCodingChat {
		switch model {
		case "glm-5.4", "glm-5.3", "glm-5.3-flash":
			return bigModelForcedEffortReasoning
		default:
			return bigModelReasoningUnknown
		}
	}
	if profileID != domain.ProfileBigModelCNChatEmbeddings && profileID != domain.ProfileBigModelGlobalChat {
		return bigModelReasoningUnknown
	}
	if !bigModelReasoningModelKnownOnProfile(profileID, model) {
		return bigModelReasoningUnknown
	}
	switch model {
	case "glm-5.4", "glm-5.3", "glm-5.3-flash", "glm-5.3-flashx":
		return bigModelForcedEffortReasoning
	case "glm-5.2":
		return bigModelEffortReasoningDisableable
	case "glm-5.1", "glm-5-turbo", "glm-5",
		"glm-4.7", "glm-4.7-flash", "glm-4.7-flashx", "glm-4.6",
		"glm-4.5", "glm-4.5-air", "glm-4.5-x", "glm-4.5-airx", "glm-4.5-flash",
		"glm-5v-turbo", "glm-4.6v", "glm-4.6v-flash", "glm-4.6v-flashx", "glm-4.5v",
		"autoglm-phone", "autoglm-phone-multilingual",
		"glm-4.1v-thinking-flashx", "glm-4.1v-thinking-flash":
		return bigModelDefaultOnDisableable
	case "glm-4-flash-250414", "glm-4-flashx-250414", "glm-4v-flash", "glm-4-32b-0414-128k",
		"embedding-2", "embedding-3":
		return bigModelNoReasoning
	default:
		return bigModelReasoningUnknown
	}
}

func bigModelReasoningModelKnownOnProfile(profileID domain.ProviderProfileID, model string) bool {
	switch profileID {
	case domain.ProfileBigModelCNChatEmbeddings:
		switch model {
		case "glm-5.4", "glm-5.3", "glm-5.2", "glm-5.1", "glm-5-turbo", "glm-5",
			"glm-4.7", "glm-4.7-flash", "glm-4.7-flashx", "glm-4.6",
			"glm-4.5-air", "glm-4.5-airx", "glm-4.5-flash",
			"glm-4-flash-250414", "glm-4-flashx-250414",
			"glm-5.3-flash", "glm-5.3-flashx", "glm-5v-turbo", "glm-4.6v", "autoglm-phone",
			"glm-4.6v-flash", "glm-4.6v-flashx", "glm-4v-flash",
			"glm-4.1v-thinking-flashx", "glm-4.1v-thinking-flash",
			"embedding-2", "embedding-3":
			return true
		}
	case domain.ProfileBigModelGlobalChat:
		switch model {
		case "glm-5.4", "glm-5.3", "glm-5.2", "glm-5.1", "glm-5", "glm-4.7",
			"glm-4.7-flash", "glm-4.7-flashx", "glm-4.6", "glm-4.5",
			"glm-4.5-air", "glm-4.5-x", "glm-4.5-airx", "glm-4.5-flash",
			"glm-4-32b-0414-128k", "glm-5.3-flash", "glm-5.3-flashx", "glm-4.6v",
			"autoglm-phone-multilingual", "glm-4.6v-flash", "glm-4.6v-flashx", "glm-4.5v":
			return true
		}
	}
	return false
}

func bigModelReasoningSupported(profileID domain.ProviderProfileID, model, effort string) bool {
	if effort == "" {
		return true
	}
	switch bigModelReasoningFor(profileID, model) {
	case bigModelForcedEffortReasoning:
		return effort == "low" || effort == "high" || effort == "max"
	case bigModelEffortReasoningDisableable:
		// GLM-5.2 maps low/medium to high, xhigh to max, and minimal to
		// disabled. Halro does not silently round a caller's requested rung.
		return effort == "none" || effort == "high" || effort == "max"
	case bigModelDefaultOnDisableable, bigModelNoReasoning:
		return effort == "none"
	default:
		return false
	}
}

// BigModelProbeEffort keeps capability detection on the same per-profile
// contract as admission and rendering. Boolean-only switches have no depth.
func BigModelProbeEffort(profile domain.ProviderProfileID, model string) (string, bool) {
	switch bigModelReasoningFor(profile, model) {
	case bigModelForcedEffortReasoning:
		return "low", true
	case bigModelEffortReasoningDisableable:
		return "high", true
	default:
		return "", false
	}
}

func bigModelThinkingWillBeOn(profileID domain.ProviderProfileID, model, effort string) bool {
	switch bigModelReasoningFor(profileID, model) {
	case bigModelForcedEffortReasoning:
		return true
	case bigModelDefaultOnDisableable, bigModelEffortReasoningDisableable:
		return effort != "none"
	case bigModelReasoningUnknown:
		// Unknown must not be credited with an answer-only limit: omission is
		// upstream's default-on switch, not evidence that thinking is absent.
		return true
	default:
		return false
	}
}

// BigModelReasonsUnasked is shared by the catalogue and the request renderer,
// so a model cannot be fixed on the wire while remaining incorrectly routable
// through a northbound endpoint that cannot preserve its reasoning answer.
func BigModelReasonsUnasked(profileID domain.ProviderProfileID, model string) bool {
	switch bigModelReasoningFor(profileID, model) {
	case bigModelForcedEffortReasoning, bigModelDefaultOnDisableable, bigModelEffortReasoningDisableable:
		return true
	default:
		return false
	}
}

// BigModelTargetUnsupportedGenerateFields contains constraints that require the
// invocation target's exact model identifier. Profile-only field rules cannot
// distinguish GLM-5.2's optional thinking from GLM-5.3's always-on contract.
func BigModelTargetUnsupportedGenerateFields(profileID domain.ProviderProfileID, model string, request semantic.GenerateRequest) []string {
	var fields []string
	if !bigModelReasoningSupported(profileID, model, request.ReasoningEffort) {
		fields = append(fields, "reasoning_effort")
	}
	if request.VisibleOutputTokenLimit != nil &&
		(bigModelThinkingWillBeOn(profileID, model, request.ReasoningEffort) || request.CompletionTokenLimit != nil) {
		fields = append(fields, "max_tokens")
	}
	return fields
}

// RenderBigModelChatRequest converts the OpenAI-shaped request into the exact
// subset both regional APIs document. Every unsupported member is refused or
// deliberately omitted only when omission is semantically identical.
func RenderBigModelChatRequest(profileID domain.ProviderProfileID, request openaiapi.ChatCompletionRequest, requestID string) (BigModelChatRequest, error) {
	if request.Temperature != nil && (*request.Temperature < 0 || *request.Temperature > 1) {
		return BigModelChatRequest{}, errors.New("BigModel temperature must be between 0 and 1")
	}
	if request.TopP != nil && (*request.TopP < 0.01 || *request.TopP > 1) {
		return BigModelChatRequest{}, errors.New("BigModel top_p must be between 0.01 and 1")
	}
	if request.N != nil && *request.N != 1 {
		return BigModelChatRequest{}, errors.New("BigModel Chat Completions accepts only n=1")
	}
	if request.Seed != nil {
		return BigModelChatRequest{}, errors.New("BigModel Chat Completions does not accept seed")
	}
	if request.ParallelToolCalls != nil && !*request.ParallelToolCalls {
		return BigModelChatRequest{}, errors.New("BigModel Chat Completions cannot disable parallel tool calls")
	}
	if len(request.Tools) > 128 {
		return BigModelChatRequest{}, errors.New("BigModel Chat Completions accepts at most 128 function tools")
	}
	if request.User != "" {
		length := utf8.RuneCountInString(request.User)
		if length < 6 || length > 128 {
			return BigModelChatRequest{}, errors.New("BigModel user_id must contain 6 to 128 characters")
		}
	}
	messages, err := renderBigModelMessages(request.Messages)
	if err != nil {
		return BigModelChatRequest{}, err
	}
	responseFormat, err := renderBigModelResponseFormat(request.ResponseFormat)
	if err != nil {
		return BigModelChatRequest{}, err
	}
	stop, err := renderBigModelStop(request.Stop)
	if err != nil {
		return BigModelChatRequest{}, err
	}
	toolChoice, err := renderBigModelToolChoice(request.ToolChoice)
	if err != nil {
		return BigModelChatRequest{}, err
	}
	if !bigModelReasoningSupported(profileID, request.Model, request.ReasoningEffort) {
		return BigModelChatRequest{}, fmt.Errorf("BigModel model %q cannot represent reasoning effort %q", request.Model, request.ReasoningEffort)
	}
	limit := request.MaxCompletionTokens
	if request.MaxTokens != nil {
		switch {
		case request.MaxCompletionTokens != nil:
			return BigModelChatRequest{}, errors.New("BigModel has one output limit and the request carries two")
		case bigModelThinkingWillBeOn(profileID, request.Model, request.ReasoningEffort):
			return BigModelChatRequest{}, errors.New("BigModel max_tokens cannot preserve an answer-only limit while this model reasons")
		default:
			limit = request.MaxTokens
		}
	}
	if limit != nil && (*limit < 1 || *limit > 131_072) {
		return BigModelChatRequest{}, errors.New("BigModel max_tokens must be between 1 and 131072")
	}
	result := BigModelChatRequest{
		Model: request.Model, Messages: messages, Stream: request.Stream,
		Temperature: request.Temperature, TopP: request.TopP, MaxTokens: limit,
		Tools: request.Tools, ToolChoice: toolChoice, Stop: stop,
		ResponseFormat: responseFormat, RequestID: requestID, UserID: request.User,
	}
	applyBigModelReasoning(&result, profileID, request.Model, request.ReasoningEffort)
	if bigModelReasoningFor(profileID, request.Model) == bigModelForcedEffortReasoning {
		result.ToolStream = request.Stream && len(request.Tools) > 0
		for _, message := range request.Messages {
			if message.ReasoningContent != "" {
				if result.Thinking == nil {
					result.Thinking = &BigModelThinking{Type: "enabled"}
				}
				result.Thinking.ClearThinking = new(bool)
				break
			}
		}
	}
	return result, nil
}

func applyBigModelReasoning(result *BigModelChatRequest, profileID domain.ProviderProfileID, model, effort string) {
	switch bigModelReasoningFor(profileID, model) {
	case bigModelForcedEffortReasoning:
		if effort != "" {
			result.Thinking = &BigModelThinking{Type: "enabled"}
			result.ReasoningEffort = effort
		}
	case bigModelEffortReasoningDisableable:
		if effort == "high" || effort == "max" {
			result.Thinking = &BigModelThinking{Type: "enabled"}
			result.ReasoningEffort = effort
		} else if effort == "none" {
			result.Thinking = &BigModelThinking{Type: "disabled"}
		}
	case bigModelDefaultOnDisableable:
		if effort == "none" {
			result.Thinking = &BigModelThinking{Type: "disabled"}
		}
	}
}

func renderBigModelMessages(messages []openaiapi.Message) ([]openaiapi.Message, error) {
	result := make([]openaiapi.Message, len(messages))
	for index, message := range messages {
		if message.Role == "developer" {
			return nil, errors.New("BigModel Chat Completions does not accept developer messages")
		}
		if message.Name != "" {
			return nil, errors.New("BigModel Chat Completions does not accept message names")
		}
		result[index] = message
		content := bytes.TrimSpace(message.Content)
		if len(content) == 0 || content[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(content, &parts); err != nil {
			return nil, fmt.Errorf("BigModel cannot read message content: %w", err)
		}
		changed := false
		for _, part := range parts {
			rawImage, ok := part["image_url"]
			if !ok {
				continue
			}
			var image map[string]json.RawMessage
			if err := json.Unmarshal(rawImage, &image); err != nil {
				return nil, fmt.Errorf("BigModel cannot read image_url content: %w", err)
			}
			raw, ok := image["detail"]
			if !ok {
				continue
			}
			var detail string
			if json.Unmarshal(raw, &detail) != nil || (detail != "" && detail != "auto") {
				return nil, errors.New("BigModel image content cannot represent a non-auto detail")
			}
			delete(image, "detail")
			encodedImage, err := json.Marshal(image)
			if err != nil {
				return nil, err
			}
			part["image_url"] = encodedImage
			changed = true
		}
		if changed {
			content, err := json.Marshal(parts)
			if err != nil {
				return nil, err
			}
			result[index].Content = content
		}
	}
	return result, nil
}

func renderBigModelResponseFormat(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var format struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &format); err != nil {
		return nil, fmt.Errorf("BigModel cannot read response_format: %w", err)
	}
	switch format.Type {
	case "text":
		return nil, nil
	case "json_object":
		return json.RawMessage(`{"type":"json_object"}`), nil
	default:
		return nil, fmt.Errorf("BigModel does not accept response_format type %q", format.Type)
	}
}

func renderBigModelToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err != nil || mode != "auto" {
		return nil, errors.New("BigModel tool_choice accepts only auto")
	}
	return json.RawMessage(`"auto"`), nil
}

func renderBigModelStop(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var single string
	if json.Unmarshal(raw, &single) == nil {
		encoded, err := json.Marshal([]string{single})
		return encoded, err
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, fmt.Errorf("BigModel cannot read stop: %w", err)
	}
	if len(many) > 4 {
		return nil, errors.New("BigModel accepts at most four stop sequences")
	}
	return raw, nil
}
