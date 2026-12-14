package compatibility

import (
	"slices"

	"github.com/akz142857/Halro/internal/domain"
)

// A portable Messages request disables thinking because the portable result
// cannot round-trip signed blocks. Sonnet's between_tools still returns those
// blocks. Route these models to native Messages before reserving a budget.
// https://platform.claude.com/docs/en/api/errors (2026-12-14)
func RequiresNativeThinking(profile domain.ProviderProfileID, model string) bool {
	if profile == domain.ProfileMiniMaxAnthropicMessages {
		return MiniMaxAlwaysReasons(model)
	}
	if !slices.Contains(anthropicSamplingProfiles, profile) {
		return false
	}
	switch normalizeClaudeModel(model) {
	case "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5":
		return true
	}
	return false
}

// Native requests preserve the caller's chosen thinking mode. Reject only
// known conflicts for this target, leaving other deployments eligible.
func AnthropicThinkingUnsupportedFields(profile domain.ProviderProfileID, model, mode, effort string) []string {
	if profile == domain.ProfileMiniMaxAnthropicMessages && MiniMaxAlwaysReasons(model) {
		if mode == "disabled" {
			return []string{"thinking.type"}
		}
		if !miniMaxEffortSupported(effort) {
			return []string{"output_config.effort"}
		}
		return nil
	}
	if !slices.Contains(anthropicSamplingProfiles, profile) {
		return nil
	}
	name := normalizeClaudeModel(model)
	haiku := name == "claude-haiku-5-5"
	if !haiku && !RequiresNativeThinking(profile, model) {
		return nil
	}
	switch mode {
	case "", "adaptive":
		return nil
	case "disabled":
		if !haiku {
			return []string{"thinking.type"}
		}
	case "between_tools":
		if name != "claude-sonnet-5-5" {
			return []string{"thinking.type"}
		}
	default:
		return []string{"thinking.type"}
	}
	if effort == "max" || effort == "xhigh" {
		return []string{"output_config.effort"}
	}
	return nil
}
