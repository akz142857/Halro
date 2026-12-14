# Model compatibility review — 2026-12-14

These changes apply after v0.20.0. Refresh the provider's model list first.
The catalog supplies declared capabilities for exact IDs. Availability depends
on the account, region, deployment and plan. No model or price is automatically
substituted. Verification used local HTTP fixtures and contract tests. No paid
provider calls were made.

## Claude Messages

Use native Messages for Fable 5, 5.1 and 5.2, Opus 5.5 and Sonnet 5.5.
The portable bridge asks for disabled thinking because it cannot round-trip
signed thinking blocks. These models reject that switch. Halro removes them
from portable routing before budget reservation. Another compatible deployment
can still serve the alias. A route with no compatible target returns an error.
Portable capability probes cannot verify these native-only targets.

On native requests, omit thinking and sampling settings for the default behavior.
Explicit adaptive thinking remains available. Keep the signed blocks in tool
history and allow enough output tokens for thinking. The gateway checks the
following combinations per deployment, leaving token counting independent.

| Models | Accepted top-level thinking choices |
| --- | --- |
| Fable 5, 5.1, 5.2 and Opus 5.5 | Omitted or adaptive |
| Sonnet 5.5 | Omitted, adaptive, or between_tools up to high effort |
| Haiku 5.5 | Omitted, adaptive, or disabled up to high effort |

The provider still validates per-message changes to effort and other native
extensions. The Bedrock Mantle version check for `2026-10-21` additionally
recognizes `global.anthropic.claude-fable-5-2`, `anthropic.claude-opus-5-5`,
`anthropic.claude-sonnet-5-5` and `anthropic.claude-haiku-5-5`. This check
does not establish that a Bedrock region serves those IDs.

See [model IDs and limits](https://platform.claude.com/docs/en/models/overview),
[thinking errors](https://platform.claude.com/docs/en/api/errors) and
[API version migration](https://platform.claude.com/docs/en/api/migration-2026-10-21).

## MiniMax

On metered Chat, `MiniMax-M4` and `MiniMax-M4-Highspeed` use adaptive thinking
and separate reasoning content, like `MiniMax-M3.1-Flash`. Omitted effort leaves
the upstream default in effect. The explicit levels are low, medium, high,
xhigh and max. Use `max_completion_tokens` to bound the total. The adapter
rejects an answer-only limit, disabled thinking, and changes to the fixed
temperature 1 and top-p 0.95. M3 retains its on/off behavior.

No M4 output ceiling is inferred from M3. These entries cover the metered
Chat contract. Subscription entitlements and support for reasoning replay
on Responses are outside this review. See [MiniMax Chat](https://platform.minimax.io/docs/api-reference/text-openai-api)
and [text generation](https://platform.minimax.io/docs/guides/text-generation).

## BigModel and Z.AI

Both regional general APIs support `glm-5.4` and `glm-5.3-flashx`. Both
Coding Plan profiles gain `glm-5.4` only. The general entries include vision.
Plan entries retain conservative text and tool claims. The models accept
low, high or max effort and cannot turn thinking off. For streamed tool calls
the adapter sets `tool_stream`. It sends `clear_thinking=false` when replaying
reasoning history. The automatic depth probe uses low on eligible profiles.

See [GLM-5.4 in China](https://docs.bigmodel.cn/cn/guide/models/glm-5.4),
[Z.AI GLM-5.4](https://docs.z.ai/guides/llm/glm-5.4),
[FlashX in China](https://docs.bigmodel.cn/cn/guide/models/vlm/glm-5.3-flash)
and [Z.AI FlashX](https://docs.z.ai/guides/vlm/glm-5.3-flash).

## OpenAI

For `gpt-6.3-astra`, `gpt-6.2-astra` and `gpt-6.2-sol`, Halro offers tools
on Responses and text generation on Chat. Use low, medium, high, xhigh or max
for fixed effort. Omit temperature and top-p. Use the total output limit for
the selected API. The [configuration runbook](../runbooks/openai-api-compatibility.md)
covers tool replay and streaming. The media profile adds `gpt-image-2.6-sunburst`
and `gpt-image-2.6-flare` for existing image generation options only.

No new API surface is enabled for persistent reasoning, audio input, video tools,
image editing, SVG or GIF. See the [OpenAI changelog](https://developers.openai.com/api/docs/changelog),
[GPT-6.3 Astra](https://developers.openai.com/api/docs/models/gpt-6.3-astra),
[GPT-6.2 Astra](https://developers.openai.com/api/docs/models/gpt-6.2-astra)
and [GPT-6.2 Sol](https://developers.openai.com/api/docs/models/gpt-6.2-sol).
