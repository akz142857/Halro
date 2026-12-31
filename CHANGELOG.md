# Changelog

All notable user-visible changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and releases use
semantic versioning.

## [Unreleased]

## [0.22.2] - 2026-12-31

### Changed

- Fresh local `halro start` installations keep their File master key outside
  the project. Existing paths stay in effect. Check startup, Doctor or the
  custody page for a location warning before copying a project.
- Before upgrading unattended backups, verify the existing Backup Key mount.
  The helper no longer creates a missing key by default. For the first backup
  only, specify an external `BACKUP_KEY_FILE` and `CREATE_BACKUP_KEY=1`.
  An empty or missing explicit path stops the job even if a legacy key exists.
  File `init --if-needed` now checks the mounted key offline and refuses to
  recreate an empty managed installation. Stop the service before running it.
  [Migration and recovery](https://github.com/akz142857/Halro/blob/v0.22.2/docs/guides/backup-restore.md#moving-an-existing-file-key)
  also covers legacy reset restrictions and container recreation.

### Upgrading

- Standalone can upgrade from v0.22.1 in place. Stop the writer and verify an
  encrypted backup first. Keep the archive, Backup Key and matching Master Key
  separately. Retain the service account, working directory and configuration.
  Existing Gateway Keys remain valid. Move legacy keys in a separate operation.
- In Docker, reuse the original data volume and read-only key mount. Recreate
  only the service. Do not initialize again. For rollback, use v0.22.1 and the
  saved configuration to restore the pre-upgrade archive to an empty directory
  with its original keys.

## [0.22.1] - 2026-12-31

### Fixed

- Apply the selected Chinese or English language consistently across the Admin
  Console and HA health page, including date controls, file selectors, chart
  labels, audit events, and errors. Preserve in-progress input when switching
  languages, and show a recovery prompt when a locale chunk cannot load.
- Return stable error codes for invalid Usage Summary ranges and include the
  granularity, limit, and requested bucket count for oversized ranges. Existing
  clients still receive the original `error` message.

### Upgrading

- Upgrade from v0.22.0 with the existing configuration and data directory.
  Verify a backup before upgrading. For rollback, restore the pre-upgrade
  backup into an empty directory using v0.22.0 and the matching Master Key.

## [0.22.0] - 2026-12-29

### Changed

- When callers omit an output limit, inference uses the Project's configured
  limit on the upstream request. Chat applies the limit to each candidate and
  reserves the combined output budget. Deferred requests recheck the Project
  limit when they run.
- Refresh Go and Admin Console dependencies, the official OpenAI and Anthropic
  SDK compatibility tests, and the GitHub App token action.

### Fixed

- Treat an invalid or truncated stream after upstream acceptance as an
  uncertain execution. Keep reported usage, estimate missing counts, and stop
  retry and fallback when the upstream may already have billed the request.
- Keep usage archive pruning aligned with Ledger sequence order, including
  delayed settlements across dates. Retry interrupted file cleanup and read
  request details and dashboard totals from consistent snapshots.
- Bind Admin Project drafts to their original revision and respect Project IDs
  in deep links. Bind deployment preflight results to the checked draft, scope
  model refresh results to the selected connection, and stop polling completed
  probes. Protect imported one-time Gateway Keys as soon as they are displayed.
- Preserve YAML values and types during `halro config migrate`, including
  flow-style maps. Validate the migrated document before replacing the file.

### Upgrading

- Upgrade from v0.21.2 in place using the existing configuration and data
  directory. Verify an encrypted backup before upgrading. Restore that backup
  into an empty directory with v0.21.2 to roll back.
- Upgrading does not backfill gaps left by earlier archive pruning. For an
  affected Standalone instance with an intact Ledger, follow the documented
  [offline archive recovery](https://github.com/akz142857/Halro/blob/v0.22.0/docs/contracts/usage-storage.md#recover-an-archive-with-a-gap-after-pruning).

## [0.21.2] - 2026-12-16

### Fixed

- Valid Bedrock Mantle `/openai/v1/responses` answers could still return HTTP
  502 through the gateway or Workbench when a model supplied reasoning on
  its own. Both streaming and non-streaming requests now preserve readable
  summaries without forwarding opaque replay state. This also covers answers
  that reach the output limit before producing visible text.
- Mantle OpenAI Responses streams now recover text and summaries supplied
  only in the final event and report refusals correctly. Conflicting final
  output and streamed text are rejected.

### Upgrading

- No reinitialization or schema migration is required from v0.21.1. Verify
  an encrypted backup before upgrading. To roll back, restore that backup
  into an empty directory with v0.21.1, the original configuration and the
  matching Master Key.

## [0.21.1] - 2026-12-15

### Fixed

- Halro now accepts reasoning items in non-streaming Bedrock Mantle
  `/openai/v1/responses` results. Previously a valid answer could return
  HTTP 502 even when the caller requested only text.
- The route list and editor now explain when a deployment or provider is
  disabled or missing. Follow the link to the affected resource or select a
  replacement. A disabled route can still be edited while its target is off.
  The Admin API returns a specific error code if target state changes.

### Changed

- After saving a disabled deployment, the console explains how to restore
  traffic. Confirm an effective price and a passing test for the current
  revision, then enable the deployment before enabling the route.
- Offline usage reconciliation checks retained Parquet rows and counts Ledger
  records in one pass over the attempt source. The integrity checks and
  on-disk formats are unchanged.

### Upgrading

- No reinitialization or schema migration is required from v0.21.0. Verify an
  encrypted backup before upgrading. To roll back, restore it into an empty
  directory with v0.21.0, the original configuration and the matching Master Key.

## [0.21.0] - 2026-12-14

### Changed

- Use Responses for tool calls on GPT-6.3 Astra and GPT-6.2 Astra/Sol. Halro
  now checks these models' reasoning and sampling parameters and recognizes
  GPT-Image 2.6 Sunburst and Flare on the image generation path.
- Use native Messages for Claude Fable 5 through 5.2, Opus 5.5 and Sonnet 5.5.
  Portable routing now skips deployments that cannot disable signed thinking.
  Native routing checks incompatible thinking settings before reserving a budget.
- Preserve reasoning depth on MiniMax M4 and M4 Highspeed Chat. Support
  GLM-5.4 on both regional APIs and Coding Plans, and GLM-5.3 FlashX on
  the general APIs. See the [model compatibility review](docs/verification/provider-api-review-2026-12.md).
- Refresh Go and console dependencies, the OpenAI and Anthropic SDK test
  matrix, and GitHub Actions used for builds, signing and SBOM generation.

### Upgrading

- Keep the existing data directory. No configuration or storage migration is
  required from v0.20.0. Take a verified backup before upgrading. For rollback,
  restore the pre-upgrade backup in an empty directory using v0.20.0.
- Refresh provider models and review alias targets. For the Claude models
  requiring native Messages, keep signed thinking blocks in tool history.
  Move tool calls on the GPT models listed above to Responses. Check deployment
  prices and entitlements before routing traffic to a new model.

## [0.20.0] - 2026-12-14

### Added

- Run `halro config reference` offline to print the annotated settings and
  HA example for the installed binary. New installations start with a
  compact version 2 configuration.

### Changed

- A restarting Primary in an established term can resume once one Replica
  confirms the recovered prefix. Starting a new term at startup requires
  all configured Replica sessions. Route writes to the sole member passing
  `GET /health/writable`. Losing the last Replica stops new mutations.
- Batch replicated metadata writes while keeping confirmation separate for
  each caller. With no explicit WAL interval, balanced HA can collect a
  burst for up to 12 ms. Existing explicit intervals still apply.
- Preserve usage history during replay and speed up console queries. Show
  estimated token counts and costs alongside the totals they contribute to.
  Keep Provider and policy filters across navigation. Admin usage endpoints
  now return HTTP 400 for duplicate parameters or malformed query encoding.

### Fixed

- Protect keyed inference before a billable attempt starts, settle accepted
  work before rendering a reply and prevent duplicate terminal Ledger writes.
  Restore interrupted requests without repricing completed attempts.
- Distinguish missing usage counters from explicit zero, preserve cache and
  reasoning evidence, and reserve output per Chat candidate. Stop retrying
  a Gemini embedding array after partial execution.
- Check duplicate JSON fields during pass-through inspection. Preserve large
  integers in tool arguments. Reject malformed model lists and paging loops.
- Limit concurrent Admin credential checks, discard late responses after
  session changes and offer retry when sign-out cannot be confirmed.
  Fix rate-limit accounting across clock changes and late reconciliations.

### Upgrading

- Back up the configuration, keys and data before upgrading. Standalone
  upgrades in place. Allow time for the first start to rebuild older state
  snapshots from the authenticated Ledger for snapshot version 3. The WAL
  format is unchanged. Keep existing configuration and run
  `halro config check --config ./config.yaml` before restarting.
- Upgrade HA members in one maintenance window. Verify the writable member
  and Replica progress before restoring traffic. To roll back, restore the
  verified pre-upgrade backup with its matching binary, configuration and keys.

### Security

- Build with Go 1.26.12 to address GO-2026-7037, GO-2026-7039,
  GO-2026-7049, GO-2026-7051 and GO-2026-7052 in the standard library.

## [0.19.0] - 2026-12-02

### Changed

- Accept optional `Idempotency-Key` on synchronous OpenAI Responses and
  Anthropic Messages, including streaming. The key protects execution for
  24 hours. Retried requests do not replay a stored answer.
- Reject oversized gateway request bodies with HTTP 413 and include
  `X-Request-ID` on inference resource responses. Reject a deferred response
  at submission if its estimated tokens cannot fit the Project or deployment.
- Enforce file upload limits of 1,000 files or 512 MiB per Project and 10,000
  files or 4 GiB per instance, using plaintext sizes. Local admission refusals
  release the upload reservation so callers can retry with the same key.
- Rate-limit Replica Admin MFA per account. Require step-up authentication
  for Project and Gateway Key edits, and require credential material again
  when its destination changes.
- Default the Developer Workbench to disabled when the setting is omitted
  and Admin listens on a non-loopback address. Honor explicit settings.
  Sparse YAML defaults Ledger sealing and compression to enabled and limits
  `usage.console_window_days` to 7–3650 days.
- Show actual Admin API connection status in the console. Preserve selected
  Project policies and Provider beta settings when editing, and guard
  navigation away from a one-time Gateway Key.

### Fixed

- Keep file downloads and failure captures within the configured data
  redaction policy. Bound pending stream inspection and apply inbound
  inspection to binary uploads.
- Keep local cancellation, downstream writes and redaction decisions out of
  upstream failure attribution. Preserve retryable rate-limit behavior for
  streaming generation and embeddings, and isolate deferred queue cooldown
  per Project.
- Keep journal appends on the published file after trimming, retain
  replication hooks, and stop writes if durable publication is uncertain.
  Apply a locally committed topology change even if the HA confirmation wait
  is canceled. Release unconfirmed budget holds for attempts that never ran.
- Cancel saturated active probes and bound alert shutdown. Fix Prometheus
  metric exposition and add rules for dropped events and accounting,
  pricing and snapshot failures.
- With an explicit `halro key rotate --purge-retained-ciphertext`, validate the
  replacement key before clearing retained failure captures and local
  provider objects under the offline rotation lock. This operation deletes
  those objects and their metadata.

### Upgrading

- v0.19.0 migrates metadata to schema 44 and records the existing Ledger v6
  minimum reader. Standalone can upgrade in place after a verified backup.
  For HA, take a verified offline backup, upgrade all members together and
  reseed Replicas from the upgraded Primary. Roll back by restoring the
  pre-upgrade backup with the previous binary and its corresponding key and
  configuration. The old binary cannot open schema 44.

## [0.18.0] - 2026-11-26

### Changed

- Budget Batch and asynchronous video jobs when submitted and settle once
  against the pinned price and accounting day. Batch generation items require
  an explicit output limit. Status polling does not charge the job's fixed fee.
- Keep terminal job outcomes and durations out of interactive request metrics.
- Refresh the AWS SDK, Go cryptography, console dependencies, and official
  compatibility-test SDKs. The dependency license review records exact versions.

### Fixed

- Report cache-write charges based on inherited rates or an unreported
  lifetime split as estimated. Preserve reported token counts and the charge
  calculated from the pinned rates.
- Estimate a Messages charge when the upstream omits its usage counters.
  Preserve reported output tokens across stream events that omit them.
- Compare Token Guard limits without integer overflow and keep very large
  budget pressure totals visible.
- Honor fixed-fee exemptions on resource polls, including recovered attempts.
- Estimate the missing output of interrupted streams while preserving reported
  tokens and cache tiers.
- Recover deferred settlements and release abandoned reservations after
  transient storage failures. Reconcile jobs the client never polls.
- Show the estimated token subsets in call details and label asynchronous video
  rates by duration. Preserve TLS setup errors when a handshake times out.

### Upgrading

- Upgrade all members of an HA cluster together. Resource settlements and
  mixed stream usage require the new peer accounting contract and Ledger
  epoch 6. Standalone keeps metadata schema 43 and the existing data directory.
  Restore a verified pre-upgrade backup when rolling back.

## [0.17.0] - 2026-11-19

### Changed

- Return `409 idempotency_outcome_unknown` when a previous keyed inference or
  resource creation may have reached the Provider and its outcome was lost.
  `409 idempotency_in_progress` identifies work still running. Clients that
  branch on these codes should treat the new code as an uncertain outcome.
- Interpret upstream `Retry-After` consistently across OpenAI, Anthropic,
  Bedrock, Bedrock Mantle and Gemini. Ordinary rate-limit hints can delay a
  probe by up to 15 minutes, including when restoring an older suspension.
  New hint-based suspensions are saved only when they exceed five minutes.

### Fixed

- Restart the 24-hour protection window when a definitive rate-limit refusal
  is reclaimed. If storage cannot record the reclaim, return
  `503 resource_store_unavailable` and leave the key eligible for retry.
- Preserve an earlier Provider failure when a later attempt returns 429.
  Skip revision conflicts inside standalone inference-claim batches without
  rolling back independent sibling writes.

### Upgrading

- From v0.16.0, reuse the existing data directory, configuration and metadata
  schema 43. Create and verify a pre-upgrade backup and use it with v0.16.0
  if rollback is required.

## [0.16.0] - 2026-11-19

### Changed

- Batch durable idempotency writes for independent inference requests on
  standalone Halro, reducing write contention under concurrency. Replicated
  deployments still wait for per-request dispatch confirmation.

### Fixed

- When temporary upstream rate limits exhaust a synchronous generation route,
  return `429 provider_rate_limit` with the earliest known `Retry-After`.
  Keep an explicitly rate-limited target in cooldown across restarts and let
  eligible fallback targets serve requests without waiting out its cooldown.
- Allow a non-streaming Chat Completions request to retry with the same
  `Idempotency-Key` and request body after a definitive rate-limit refusal
  once accounting and the refusal record are committed. Keep uncertain
  outcomes protected against repeat upstream execution.

### Upgrading

- Upgrading from v0.15.0 uses the existing data directory, configuration and
  metadata schema 43. Back up the data directory and keep the Master Key
  separately. Restore the pre-upgrade backup with v0.15.0 to roll back.

## [0.15.0] - 2026-11-16

### Added

- Set short- and long-lived prompt cache write prices for model deployments,
  including time-of-day windows. Usage details retain the long-lived write count.
- Review and apply typed AI configuration plans for deployment aliases and
  Project access in **Settings & Status → AI configuration**. An administrator
  previews and confirms each plan.

### Changed

- Use the first-request checklist to connect a Provider, validate a priced
  deployment and route, grant Project access, and retry verification for the
  selected Project and model. Project pages link to AI configuration and their
  Gateway Keys.
- Import a whole portable configuration or select Projects and model aliases.
  Review the included route groups and choose whether to issue Gateway Keys.
- Report cache-write usage by lifetime when a Provider supplies a compatible
  breakdown. Preserve the reported total through portable translations. Apply
  a configured fixed request fee to Anthropic token counting.
- Filter model deployments by Provider and use simplified deployment pricing
  and outbound proxy forms.
- Refresh the console and runtime dependencies, and test the SDK contracts
  against newer Go, Node, and Python SDKs.
- Verify Cosign signatures and release evidence in both rehearsal and formal
  release workflows.

### Fixed

- Publish complete Ledger append timing before a caller receives its result.

### Security

- Update OpenTelemetry API in the Python SDK test lock to address CVE-2026-126360.

### Upgrading

- Metadata schema 43 fills both write rates from each existing input rate.
  Keep the existing data directory. Historical settlements and the rounded
  charge for the same reported usage at backfilled rates are preserved.
  HA upgrades across this schema change use an offline verified backup, restore
  under a new incarnation, and Replica reseed.
- For configuration transfer, upgrade the source and re-export its bundle in
  version 2 to include both write rates.

## [0.14.0] - 2026-11-11

### Added

- Export portable configuration from **Settings → Configuration transfer**
  and import it into a fresh Halro instance. The JSON includes providers,
  model deployments and current prices, routes, security policies, projects,
  and gateway key settings. It excludes credentials, key material, logs,
  and usage history.
- Preview the import, bind credentials on the target, and review capability
  declarations and the resources to enable. Import issues new gateway keys
  for one-time download. Verify and enable deployments before enabling routes.

### Upgrading

- Upgrading from v0.13.0 does not require reinitializing data or changing
  configuration. Configuration transfer is for setting up a separate
  instance. Use the normal backup procedure for upgrade recovery.

### Security

- Build with Go 1.26.11 to address GO-2026-6859 in the HTTP standard library.

## [0.13.0] - 2026-11-10

### Upgrading

- No configuration or metadata-schema migration is required from v0.12.2.
  Existing projects, gateway keys, routes and accounting data retain their
  settings. Keep the usual consistent backup and separately stored Master Key.
- High availability remains experimental and is not supported in production.

### Changed

- Reorganize the console navigation into configuration, activity and system
  groups, with a compact account menu for settings and sign-out.
- Make deployment, activity, usage and Run governance lists easier to scan with
  quick views, visible filter chips and URL-backed filters. Usage adds Today
  and Last hour shortcuts while retaining accounting-time-zone semantics.
- Align primary tabs with the existing provider and credential pages, retain
  secondary status filters, and place Refresh beside list controls without
  redundant loaded-count and last-updated labels.
- Present gateway key permissions as grouped rows with translated names and
  descriptions. Model access remains visible, while optional Run governance
  permissions expand with a selected-count summary.
- Update the AWS SDK and console dependencies, and expand official SDK
  compatibility coverage to the reviewed OpenAI and Anthropic releases.
- Simplify the README and add an English console preview.

### Fixed

- Keep the sidebar account controls within the navigation layout, with outside
  click, focus and Escape dismissal for the account menu.
- Reject keyboard submission when no gateway key permissions are selected.
  Freeze permission changes while creation is pending and restore editing
  after a failed request, so displayed permissions match the submitted request.

### Security

- Upgrade Brotli to 1.2.7 and klauspost/compress to 1.20.2 to address
  GO-2026-6888 and GO-2026-6865 in the Parquet compression dependency chain.

## [0.12.2] - 2026-11-05

### Upgrading

- No configuration or metadata-schema migration is required from v0.12.1.
  Existing clock quarantines require an explicit review and recovery; restarting
  does not clear them. Correct host/VM time and retain a consistent backup before
  recovery. Older binaries may not understand the new recovery audit action;
  restore the pre-recovery backup when rolling back across that action.
- High availability remains experimental and is not supported in production.

### Added

- Review and restore clock-quarantined deployment pricing from the console.
  Confirmation shows server UTC time and the effective immutable price, binds
  the exact quarantine revision and price, expires after five minutes, and
  requires administrator access and password/MFA verification. Successful
  recovery is audited without changing historical prices, pins or bills.
- Offline `halro pricing recover-clock` inspection and explicit recovery for
  stopped Standalone instances with exclusive data-directory access and the
  configured Master Key. See `docs/runbooks/clock-pricing-recovery.md`.

### Fixed

- Prevent host/VM pause observation gaps from repeatedly isolating the exact
  same valid zero-cost price version. The exception requires `billing_mode=free`,
  all price components zero and no time-of-day schedule; metered prices,
  version changes, rollbacks and existing quarantines retain their guards.
  Accepted gaps are recorded in the attempt's price pin and diagnostic log.
- Capture wall and monotonic pricing readings from one clock sample, while
  retaining an independent elapsed-time witness for injected wall-only clocks.
- Show translated clock-quarantine reasons and the correct recovery action,
  with read-only restrictions and stale-review refresh in the console.

## [0.12.1] - 2026-11-04

### Upgrading

- No configuration or durable-schema migration is required from v0.12.0.
  Expired console sessions now require signing in again before continuing.
  Unsaved form values must be entered again; failed writes are never replayed
  automatically. The ordinary first-visit sign-in interface is unchanged.
- High availability remains experimental and is not supported in production.

### Fixed

- Handle confirmed Admin session expiry once across the console instead of
  showing repeated request errors, empty states or stale counters on each page.
  Clear protected query and mutation caches, notifications and CSRF state;
  pause protected requests until password or MFA sign-in succeeds, then return
  to the original URL.
- Keep incorrect passwords, MFA and step-up failures, permission errors,
  network failures and forwarded Gateway authentication failures in their own
  contexts. Delayed failures and session snapshots from an older sign-in no
  longer expire a newer session or replace its CSRF token.
- Provide a compact, bilingual session-recovery screen with focused sign-in
  controls and narrow-screen layouts, while retaining the existing first-visit
  sign-in design.

## [0.12.0] - 2026-11-04

### Upgrading

- No configuration or durable-schema migration is required from v0.11.0.
  Existing projects, Gateway Keys and model routes keep their settings. The
  sign-in page retains its existing interface.
- Project AI integration exports reference `HALRO_API_KEY` in the application's
  environment. They do not include or create a real key, execute model calls,
  or grant additional model, API or discovery permissions.
- High availability remains experimental and is not supported in production.

### Added

- Project-scoped **AI integration** with copyable instructions and downloadable
  `SKILL.md`. Choose an authorized public model alias, API and reachable gateway
  address; exports and the developer workbench share the request/code generator.
  Read-only administrators can export without executing requests.

### Changed

- Streamlined console navigation, page headers, forms and dialogs. Advanced
  settings use progressive disclosure with live summaries, while applicable
  risk, billing and access requirements remain visible. Chinese and English
  copy and narrow-screen layouts follow the same information hierarchy.
- Reorganized the developer workbench around request entry and response review,
  with optional connection settings, image input and code previews. Diagnostics
  and cluster status use compact, expandable results; routine refresh metadata
  is presented as secondary information.

### Fixed

- Sensitive-operation forms only ask for authenticator codes when the account
  has enrolled an authenticator. Submission waits for factor status to load and
  remains blocked if that read fails, rather than sending incomplete identity
  confirmation requests.
- Shared dialogs preserve autofocus, return focus to their trigger, and keep
  collapsed controls out of the focus trap. Invalid advanced fields reveal
  their containing sections. Error and status feedback has consistent spacing.
- JavaScript request examples preserve all JSON properties, including
  `__proto__` in JSON Schema, and Go examples no longer silently truncate large
  successful responses.
- Usage empty states and the default time-range label identify the console
  window instead of implying that all historical calls have been queried.

## [0.11.0] - 2026-11-04

### Upgrading

- No configuration or metadata-schema migration is required from v0.10.1.
  Existing OpenAI Chat connections keep their upstream protocol. To use
  Responses-only reasoning/tool combinations, create an OpenAI connection with
  **Responses** selected, validate a replacement deployment and switch the route.
- Chat clients using a Responses upstream must preserve the returned assistant
  `encrypted_content` when sending tool results. Native Responses clients can
  replay the complete output items. When reasoning precedes a function call,
  tool arguments are delivered after upstream completion so the replay state
  precedes its associated calls, including when no summary was requested.
- Exact-model parameter checks now reject unsupported reasoning efforts,
  sampling controls, output limits and prefilled turns before provider I/O.
  Use `max_completion_tokens` for a reasoning model's total output budget.
  Retired OpenAI identifiers no longer receive bundled capability evidence;
  choose a supported upstream identifier rather than expecting substitution.
- High availability remains experimental and is not supported in production.

### Added

- Volcengine Ark metered API Key connections, model discovery, Chat/SSE,
  function tools, image input, structured output and preserved readable/encrypted
  reasoning. Exact-model contracts distinguish Model IDs from Endpoint IDs and
  keep account availability separate from catalog capabilities. This integration
  remains experimental; see `docs/runbooks/volcengine-ark.md` for verified models
  and network/feature boundaries. Agent Plan/Coding Plan keys are separate.
- OpenAI Responses upstream streaming, function tools and stateless encrypted
  reasoning replay through Halro's Chat and Responses facades. The console now
  exposes the upstream Chat versus Responses choice; GPT-6 capability entries
  and model-specific effort/parameter validation reflect the reviewed APIs.
- Anthropic API date `2026-10-21` alongside `2023-06-01`, with version-aware
  payload validation and native forwarding. Native automatic cache controls and
  Kimi Messages cache TTLs are preserved; portable requests that cannot preserve
  their semantics are explicitly rejected.
- Updated OpenAI image, transcription and speech controls, including their
  validation, redaction and upstream mapping. Reviewed current-model contracts
  cover MiniMax M3.1 forced reasoning, Kimi K3.1 efforts, GLM max effort/tool
  history, DeepSeek effort placement and modern Gemini request restrictions.

### Fixed

- Responses-to-Chat streaming uses contiguous tool indices independent of
  Responses output indices, emits the assistant role once, and preserves
  encrypted reasoning before associated tools. Long and non-ASCII tool
  arguments survive redaction and can be replayed with their tool results.
- Initial Responses item snapshots share the stream's cumulative size budget,
  and already-present tool arguments obey the same bound as argument deltas,
  before they can enter deferred reasoning/tool replay buffers.
- OpenAI connections with only media capabilities can be created and edited
  without incorrectly selecting a Chat/Responses-only implementation.
- Deleted deployments' historical price-clock quarantines no longer block
  instance readiness. Historical prices and quarantine records remain intact;
  restoring a deployment restores its gate. Disabled or missing deployments
  still fail closed.
- MiniMax M3.1 rejects sampling values that upstream would silently ignore;
  modern Gemini prefill checks use the last non-empty conversation turn after
  system/developer instructions are separated.
- Official Python and Node SDK acceptance covers both supported Anthropic
  dates and rejection of unknown dates. Frontend builds reject stale dependency
  installations and the committed embedded console matches the locked build.

### Changed

- Updated runtime AWS SDK/Smithy modules, Admin UI dependencies and the official
  SDK compatibility harnesses, with dependency-license and security review
  records. New provider APIs that remain unimplemented are listed explicitly in
  `docs/verification/provider-api-review-2026-11.md`.

## [0.10.1] - 2026-10-24

### Upgrading

- **An existing `config.yaml` keeps `gateway.stream_max_duration: 10m0s`**,
  since the first start writes it out. Raise it to `30m` yourself to stop long
  reasoning streams being cut (see Changed). A Project created in the console
  before v0.10.0 also carries its own `600` second stream limit, which stays the
  smaller of the two; set it to `0` to follow the instance.
- A Debian package or the AWS KMS systemd unit: `systemctl daemon-reload` after
  upgrading so the new `TimeoutStopSec` takes effect (see Fixed).

### Changed

- A streaming request may now run for thirty minutes:
  `gateway.stream_max_duration` defaults to `30m` instead of `10m`. A reasoning
  stream keeps sending while it thinks, and the longest measured ran past the
  old limit on every platform measured — 921s on OpenAI Responses at
  `xhigh`, 756s on Anthropic at `max`, 971s on Kimi's kimi-k3 (cut at 32k
  tokens, so its real length is longer). At the limit Halro ends the stream
  while the upstream is still sending and billing it. `server.shutdown_timeout`
  stays `10m`: a stream still running when it expires is truncated and counted
  as before, so a restart does not wait half an hour.

### Fixed

- The Debian package's systemd unit and the AWS KMS example unit stopped Halro
  with `SIGKILL` after 150 seconds, while `server.shutdown_timeout` has
  defaulted to ten minutes since v0.10.0 — so a stop could kill in-flight
  requests mid-drain, before Halro recorded them as truncated. Both now wait
  `650s`, as the Kubernetes manifests already did.
- A sampling member the Claude model behind a route refuses is now refused by
  Halro before the request reaches Anthropic, instead of by Anthropic after the
  budget was reserved. Every Claude model since Opus 4.7 rejects `temperature`,
  `top_p` and `top_k`, and the earlier Claude 4 models reject `temperature` and
  `top_p` together. A route whose other deployment accepts the member is served
  by it; otherwise the caller gets `unsupported_feature` naming the member.
  This applies to the Anthropic, Anthropic Subscription and Bedrock Mantle
  Anthropic Messages profiles, natively and portably; a Claude model this build
  does not know is refused (fail-closed), Haiku 5.5 accepts its stated
  defaults, and `count_tokens` is not affected.
- MiniMax's metered API no longer offers the M2 line (M2, M2.1, M2.5, M2.7 and
  their `-highspeed` variants). MiniMax retired them — every face answers 404
  "no longer available" — while its model list still names them, so Halro
  offered seven deployments that failed every call. They now enumerate without
  capabilities and cannot be deployed; MiniMax-M3 is unchanged. **An existing
  deployment on one of them was already failing upstream** and should be moved
  to MiniMax-M3. Subscription Access keeps its M2.7 pair. MiniMax-M3.1-Flash,
  newly listed, is not offered: measured, it always thinks and refuses the
  thinking-disabled request Halro sends when a caller did not ask to think.

## [0.10.0] - 2026-10-23

### Upgrading from v0.9.2

**Take a backup before upgrading, and keep it: it is the only way back.** The
metadata schema moves to 42 and v0.9.2 refuses to open a data directory this
release has started (`metadata schema version 42 is newer than this build
supports (41)`); rolling back is restoring that backup with v0.9.2. No
re-initialisation is needed going forward: the upgrade migrates in place.

- The first start rebuilds the usage history (`data/history/history.db`) from
  the Ledger in the background, because its latency histograms changed format.
  The instance is ready within seconds; the console's usage views fill in as
  the rebuild runs (65–85 seconds for five million Ledger records in testing)
  and serve what is already indexed meanwhile.
- An existing `config.yaml` keeps its timeout values. To let reasoning models
  think for five minutes, raise `gateway.attempt_response_header_timeout`,
  `gateway.route_total_timeout` and `server.shutdown_timeout` yourself (see
  Changed), and a Kubernetes `terminationGracePeriodSeconds` with them.
- A Project's stream duration limit is now enforced. Projects created in the
  console before this release carry `600` seconds; check them if
  `gateway.stream_max_duration` is above ten minutes.
- Every metadata write now also goes to `data/metadata.journal` and is made
  durable first, including the price pin each Gateway attempt commits. On a
  Linux VM's disk that lowered the single-deployment attempt ceiling by about a
  quarter at one and eight concurrent attempts (62 → 48 and 416 → 299 per
  second) and left 64 unchanged; an instance far below those rates sees only
  the extra fsync's latency per attempt.
- HA is included but **not supported in production**: leave out the
  `replication` block and the instance is Standalone, as before.

### Added

- High-availability members are back on the current release line: the
  Primary/Replica replication runtime, `halro cluster` (establish, seed,
  status, promote, stepdown, maintenance, leave), Replica backups, the HA
  runbooks, the read-only Cluster status page in the Admin console, and the
  independent `halro-ha-health` service with its HA alert rules, as they were
  verified on the `ha` branch. On a member, the offline commands that append
  nothing (`ledger verify`, `audit verify`, `audit verify-anchor`,
  `route suspensions`) now run instead of being refused; the ones that write
  are still refused, with a message that no longer claims the build lacks a
  replication runtime. A Replica now opens its accounting state
  the way a Standalone start does — state snapshot, archive, replay of the
  suffix — through the prefix it has applied, keeps its usage history from the
  records it applies, and writes snapshots while it runs, so its memory stays
  bounded and a promotion does not replay from the first frame. A Replica never
  seals a Ledger generation; it compacts generations up to its usage history
  and applied prefix. Replicas report `halro_ledger_hot_state_estimated_bytes`
  and their limit, so `HalroLedgerHotStateHigh` warns before a promotion would
  take over a state already at its cap. A deployment without a `replication`
  block is Standalone and unchanged. HA is still not supported in production
  until the entry conditions in `docs/todo/halro-ha-architecture.zh-CN.md`
  §1.3 are met.

### Changed

- A reasoning model may now think for five minutes. It sends no response header
  until it has finished reasoning, so `gateway.attempt_response_header_timeout`
  is how long it may think, and at `1m` Halro cut it off — three times in three
  days on Bedrock Mantle in production (#343), and o3 at high effort answered a
  mid-sized problem in 47.5s when measured. The cut is ambiguous, so the
  upstream still billed it. New defaults: `attempt_response_header_timeout`
  `5m`, `gateway.route_total_timeout` `10m`, `server.shutdown_timeout` `10m`
  (it must cover the route), and the Kubernetes manifests'
  `terminationGracePeriodSeconds` `650`. Connection tests, the deployment
  health probe, invocation-target lookups, capability detection and the model
  catalog fetch no longer follow the header timeout: they wait at most a minute.
  **An existing `config.yaml` keeps the values written into it**, since `init`
  writes them out; raise those three keys, and a Kubernetes grace period,
  yourself to get the new behaviour. A longer route also means a restart may
  wait up to `shutdown_timeout` for requests in flight to drain.
- A Project's `max_stream_duration_seconds` is now enforced. It was accepted by
  the Admin API, stored, and read by nothing, so it limited no stream. A stream
  on a Project that sets it now ends at that limit or at
  `gateway.stream_max_duration`, whichever is shorter; zero follows the
  instance limit alone. The console form now shows it ("Stream duration limit"),
  and a project created there starts at zero rather than the `600` it used to
  write without showing it. **Projects created in the console before this
  carry that `600`**, which now applies: if `gateway.stream_max_duration` is
  above ten minutes, edit those projects to `0` or to the limit you want.
- The request and attempt latency histograms gain buckets at 180, 300 and
  600 seconds. They ended at 120s, so with the header deadline at 5m and the
  request deadline at 10m every reasoning request between two minutes and the
  deadline was counted as overflow. The usage history (`history.db`) changes
  format and is rebuilt from the Ledger on the first start, with no operator
  action; Prometheus starts new `le` series.
- `halro.db` is now a projection of `data/metadata.journal`: every metadata
  write is appended to the journal and made durable before the bbolt commit,
  and a start replays any frame the database has not applied. This is the
  first step of bringing high availability onto the current release line; a
  Standalone deployment configures nothing new and behaves the same.
  **The metadata schema moves to 42**, so v0.9.2 and earlier refuse a data
  directory this build has opened. Take a backup before upgrading; rolling
  back is a restore of that backup, as it was across schema 41.

### Fixed

- The first start after an upgrade no longer logs `usage history catch-up
  failed: context deadline exceeded` while it rebuilds the usage history. The
  minute tick's catch-up queued behind the rebuild, which is the same catch-up,
  ran out its ten-second timeout and reported a failure every minute until the
  rebuild finished; it now skips the tick while the rebuild runs.
- A usage history (`history.db`) that has to be rebuilt — another format
  version, another key, or a position past the Ledger — is now replaced by a
  new file instead of being emptied in place. Emptying it deleted its bbolt
  buckets, which walks every page: on a 3.3 GB index (5 million Ledger records)
  the first start after an upgrade spent about 13 seconds reading the whole
  file and the process held 3.2 GB of resident file pages, against a Go heap
  of about 120 MB.

## [0.9.2] - 2026-10-21

### Upgrading from v0.9.1

No configuration migration or data-directory re-initialisation is required.
This patch changes the Go toolchain and the Admin console, not any on-disk
format. Take a backup before upgrading. Upgrades from v0.8.5 or earlier still
need the steps in the v0.9.0 release notes below.

### Changed

- Admin console diagnostics lead each finding with a plain-language conclusion
  that quotes its numbers, show the parameters as labelled values with the
  configuration key beneath each, and keep the server's arithmetic as a
  footnote. A route suspension without a recorded reason points to the
  instance's own per-call timeout first.
- The Usage summary's granularity defaults to day: with no range set it shows
  the last 30 days, where the month default showed the last 12 months. The CSV
  export default follows.
- `configs/config.example.yaml` documents the shape of a `tls.certificates`
  entry, and the commented example in the generated configuration is aligned
  under `tls` instead of reading as nested under `tls.enabled`.

### Security

- Built with Go 1.26.10 (from 1.26.9), for a standard-library fix in
  `crypto/x509` (GO-2026-6809) that Provider TLS verification reaches.
- `github.com/klauspost/compress`, which the usage history's Parquet writer
  uses for zstd, moves from 1.17.9 to 1.18.7 for CVE-2026-63209. Parquet files
  written before and after the upgrade stay readable by both versions.

## [0.9.1] - 2026-10-20

### Upgrading from v0.9.0

No configuration migration or data-directory re-initialisation is required.
This patch changes how the history files are held open, not their on-disk
format. Take a backup before upgrading. Upgrades from v0.8.5 or earlier still
need the steps in the v0.9.0 release notes below.

### Fixed

- Halro periodically reclaims the bbolt freelist memory accumulated by writes
  to `data/history/history.db` and `data/history/archive.db`, when those files
  can be reopened between transactions. bbolt's freelist keeps an in-memory
  entry for each page it hands out again until that page is freed a second
  time, which in files that mostly grow is rarely; v0.9.0 shipped this as a
  known issue (about 44 MB over
  seven hours of a 150 request/s soak, given back only by a restart). Both files
  are now closed and opened again on the hourly maintenance tick, skipped while
  a read or a write is running. A reopen that fails leaves the file closed — the
  usage history stops taking records and replays them from the Ledger once a
  reopen succeeds, retried every minute — and is logged as an error. Bolt write
  counters exported as `halro_usage_history_page_writes_total` carry across
  reopens.

## [0.9.0] - 2026-10-19

### Upgrading from v0.8.5

Re-initialisation is not required, but the upgrade is one-way and asks three
things of the operator.

1. **Back up with v0.8.5 first.** The first start migrates `halro.db` from
   metadata schema 38 to 41, after which v0.8.5 refuses the directory
   (`metadata schema version 41 is newer than this build supports (38)`).
   Rolling back means restoring the backup taken before the upgrade.
2. **Migrate the configuration.** A v0.8.5 file says `version: 1` and still has
   `circuit_breaker`, and this release refuses it at start. `halro config
   migrate --config config.yaml` prints the edit; `--write` applies it and keeps
   the original as `config.yaml.before-migrate`.
3. **Turn Ledger sealing on.** A configuration copied from the v0.8.5 example
   sets `ledger.seal.enabled: false` and `max_active_bytes: 8589934592`
   explicitly, and `config migrate` keeps values the operator set. Set
   `enabled: true` and `max_active_bytes: 268435456`, or delete both keys to take
   the new defaults; otherwise every start still reads the whole active WAL.
   `halro start` warns once at startup when sealing is off and the active WAL is
   already past 256 MiB.

Also expect:

- The first start rebuilds the accounting state from the Ledger before the
  instance is ready — about 48 s at a million requests of history, measured —
  creates `data/history/archive.db`, and builds `data/history/history.db` in the
  background. Later starts resume from a snapshot in under a second.
- `halro doctor` run with this release before that first start reports the
  schema 38/41 mismatch, because it is read-only and does not migrate. Start
  once, then run it.
- Existing Gateway Keys have no `discovery` scope, so `GET /v1/models` answers
  403 `gateway_key_scope_denied` until an operator grants it.
- Dashboards and alerts that read `halro_usage_window_*` or
  `halro_usage_checkpoint_*` need the `halro_usage_history_*` series instead.
- Callers can see two new answers: 503 `accounting_capacity_exhausted` when the
  hot-state limit is reached, and 504 `provider_timeout` where a response-header
  timeout used to answer 502.
- `ledger.max_hot_state_bytes` bounds the accounting state, not the process.
  Writing the state snapshot briefly takes the heap to about six times the
  state (6.2× measured at the limit), so size a container memory limit for that
  multiple — roughly 800 MiB of heap at the default — not for the setting.
- Disk grows faster: `data/history/history.db` costs about as much as the
  Ledger, roughly 5.75 KB per request measured, and nothing expires its rows
  (`usage.retention_days` bounds the Parquet archive only).

### Added

- `ledger.max_hot_state_bytes` (default 128 MiB) bounds the accounting state
  held in memory. Past it, new requests, Work Units and Runs are refused with
  503 `accounting_capacity_exhausted` and a `Retry-After` while admitted work
  settles, instead of the process growing until it runs out of memory. The
  estimate, the limit and refusals are exported as metrics, with
  `HalroLedgerHotStateHigh` and `HalroLedgerHotStateRejecting` alerts. A
  deferred (background) Response refused this way goes back to the queue, like
  one refused at the Project's concurrency or rate limit, rather than failing:
  it was refused before the Ledger recorded it, so nothing was sent or billed,
  and the Project TPM its dequeue charged is refunded rather than spent again
  on every return.

- `halro start` can serve Go profiles on a loopback-only, opt-in listener
  (`HALRO_PPROF_LISTEN=127.0.0.1:6060`) so memory growth can be attributed in
  production. It is off unless the variable is set.

- Kimi Code and the operator-enabled Claude subscription product are available
  as explicit provider offerings, kept separate from their metered products so
  credentials cannot silently spend the wrong balance. Claude subscription
  credentials store their access/refresh-token JSON and carry the document's
  expiry into the durable credential record.

- The Admin Advisor compares request/attempt budgets, fallback fan-out,
  admission suspensions and related runtime limits, with deterministic CLI and
  Console findings rather than silently accepting combinations which cannot do
  what their individual fields suggest.

- Streaming metrics now report time to first response byte separately from
  total latency. Cost operations also gain alerts for Project and Run budget
  refusals and for a missing Provider-spend series; administrative audit intent
  backlog, unreadability and delivery failures have their own signals and
  runbooks.

- Release and configuration gates now verify stamped build identity, load every
  published configuration snapshot through migration, and require every
  configuration key to remain represented in the generated reference. Release
  preparation also enumerates every commit for an explicit CHANGELOG subsection
  or `no changelog` decision, and publication refuses an unfinished assessment.

- `halro config migrate` moves a retired configuration key to the key that
  replaced it, carrying the value the operator chose.

  Measured before it was written: every one of the fourteen published
  `default.yaml` files is refused by the current tree — thirteen on
  `circuit_breaker`, v0.3.0 also on `elevation_window`, and v0.1.0 and v0.2.0 on
  the flat TLS keypair and on `gateway.stream_idle_timeout` — and nothing
  noticed, because nothing in CI had ever loaded a released configuration. One snapshot
  per release now lives in `internal/config/testdata/releases/`, written by
  `tools/release/prepare_release.py`, and the test is one sentence: a released
  configuration, migrated, must load.

  It advances the file's `version` as part of the same edit, which is what that
  key is for and what it had never done.

  The command is deliberately not a compatibility layer and never runs on start.
  The runtime still reads no retired key; this edits the file so the retired key
  stops existing, at a moment the operator chose. It prints the edit and writes
  nothing unless `--write` is passed, keeps the original as
  `<config>.before-migrate`, and refuses as a whole rather than writing a file
  `config check` would then reject.

  What it may do is bounded: delete a retired key and write its value under the
  path that replaced it. It changes no value the operator set, and fills in
  nothing that is merely absent — an omitted key already takes its built-in
  default, which is why deleting `circuit_breaker` was already enough to make a
  released config load, and why the only thing a hand edit could lose was the
  tuning. It refuses where the name survived but the meaning did not:
  `elevation_window` became `admin.reauth_elevation_window`, which covers every
  step-up endpoint rather than capability detection alone, so inheriting the old
  value would widen a security window on the operator's behalf.

- `Idempotency-Key` on `POST /v1/chat/completions` and `POST /v1/embeddings`.

  A client that times out does not know whether the upstream ran. Retrying was
  a second billed call, because the gateway had no way to recognise the retry:
  the key was already honoured on files, batches, async invocations, deferred
  submissions and Run Governance, and on none of the endpoints most traffic
  actually uses.

  **The key buys at-most-once execution upstream. It does not buy response
  replay.** Replaying a completed answer means storing it, and this gateway
  keeps caller content in exactly two places, both because the caller asked it
  to. A generation nobody asked to be stored does not become the third — and a
  caller who wants an answer they can come back for already has
  `background: true`, which stores it because that is what it was asked to do.

  So a repeat is answered rather than awaited: a different request body under
  the same key is `409 idempotency_conflict`, a request still running or whose
  outcome nobody can determine is `409 idempotency_in_progress`, and one that
  finished is `409 idempotency_completed`. A streaming repeat is refused before
  the stream opens, as an HTTP error rather than an event inside a stream the
  caller has been told is starting.

  A failed request spends its key when the upstream was reached, because a retry
  after one is the second call the key exists to prevent. Whether the upstream
  was reached is recorded in the instruction before the Provider call and
  nowhere earlier, so everything that refuses a request on this side of it — a
  capability filter, a token limit, a Project budget, a per-attempt reservation
  — gives the key back instead, and the caller's retry is answered by the limit
  it broke rather than by a conflict about a call that was never made. A
  reservation left by a process that is gone is likewise reclaimable.

  A key that cannot be *checked* is `503`, not a free key: a store that will not
  say whether a key has been used has not said no. That applies to every keyed
  resource, not only the two new endpoints — a Files or Batch create whose
  lookup failed used to be admitted as though the key were free. A reservation that cannot be
  written says which of the two things happened — `409` for a key another
  request holds, `503` for a store that could not record it.

  The record holds the key's hash, the request's fingerprint, the route it was
  first sent to, and how far it got. It holds no part of the request and no part
  of the answer, and validation refuses one that acquires an object. It expires
  after 24 hours in every state it can be in, including the ambiguous one:
  alone among resource kinds it owns nothing upstream, so there is nothing for
  withholding an expired record to protect, and withholding it would refuse its
  key for the life of the install. **A request with no key writes nothing and
  behaves exactly as before.**

  It is the resource plane's own mechanism under a kind of its own, not a second
  implementation beside it — an earlier standalone lifecycle store was written,
  never reached, and removed for that reason. Keyed lookup moves to an index
  bucket keyed by Project, kind and key hash (**metadata schema 40**, built from
  the records already on disk on first start; no re-initialisation): this is the
  first kind whose population scales with inference traffic, and the full-bucket
  scan that served files and batches would have run on every keyed request,
  once inside the write transaction.

- `GET /v1/models` and `GET /v1/models/{id}` on the Gateway listener. An
  application had no way to find out which aliases its own Gateway Key may put
  in a request's `model` field, and `models.list()` — the first call many SDK
  clients make — answered a 404 whose whole remedy was a sentence telling the
  caller to ask their operator.

  The answer is the caller's Project's allowed aliases, kept to the ones the
  route table serves, and it is answered from Halro's own configuration: no
  upstream call, no ledger event. Nothing about the upstream is disclosed —
  `owned_by` is always `halro`, `created` is always `0`, and an alias the caller
  may not name answers 404 rather than 403, so the endpoint cannot be used to
  find out what another Project was granted.

  What an `id` is worth knowing about: it is a public alias, not a model
  identifier. An operator may repoint it at another deployment between two calls
  without the id changing, and listing an alias means only that it will not
  answer `404 model_not_found` — an alias whose deployments serve a different
  operation is listed and answers `400 unsupported_feature` on use, and one
  whose deployments are all unhealthy or suspended is listed and answers 503.
  The published manifests carry the full list.

  Marked `experimental`: the endpoint has gateway contract tests, and the
  official SDK black-box matrix does not yet call it.

- Long route suspensions now survive a restart, and an operator can clear one.

  The admission gate learns that an upstream will not serve a credential — a
  dead key, an exhausted quota — and stops sending it traffic. Until now that
  knowledge died with the process, so every restart handed the refusing upstream
  a request from every caller again, which is the exact tax the gate exists to
  remove.

  Only the long refusals are stored, in a new `route_suspensions` bucket
  (**metadata schema 39**): the indefinite credential suspensions, and windows
  longer than five minutes, which in practice means quota. Probe verdicts refill
  within one interval, an availability window is thirty seconds where a restart
  is longer, and counters resetting on restart is ordinary — none of those earn
  a write. Rows are written on state transition only, never on the request path:
  a request that merely fails against an already-suspended scope opens no
  transaction at all, and neither does a second concurrent failure against a
  scope that has already said everything its row will say.

  A credential replaced while the process was down still clears itself on the
  first resolve after start, because the registry stamps current revisions onto
  targets and the suspension records the revision it saw. Persistence composes
  with the healing that already existed rather than needing a reconciliation
  pass.

  The clear arrives with it, and that is why it waited: `DELETE
  /admin/api/v1/route-suspensions/{scope_id}` removes the stored row and commits
  its audit record (`route_suspension.clear`) in the same transaction, the way
  every administrative mutation here does, while the gate holds its own store
  writes still — so a failed attempt already in flight cannot land its row after
  the delete and hand the next start a suspension the operator has a record for
  having cleared. A clear that wrote nothing would have had nowhere to commit
  one. The listing gains `scope_id` — an opaque handle, because a scope is a
  pair and one half of one kind carries a NUL — and
  `clearable`, so an operator can tell the durable suspensions from the
  short-lived ones that end on their own.

  Offline, `halro route suspensions` lists what the gate would be restored from
  and `halro route clear-suspension --scope-id <id>` removes one, both holding
  the data lock and both writing the same audit action.

  Replacing the credential remains the first-choice remedy for a credential
  refusal — it is the action that also fixes what the upstream was refusing.

- A `discovery` scope on Gateway Keys, required alongside `inference` by
  `GET /v1/models` and `GET /v1/models/{id}`. A key without it calls the aliases
  it was given exactly as before and answers `403 gateway_key_scope_denied` when
  it tries to list them.

  The endpoint grants no authority a key did not already have — budget, RPM/TPM,
  concurrency and Token Guard still bound what it can spend, and nothing about
  the upstream is disclosed. What it changes is what a **stolen** key reveals.
  An application is handed one alias by its operator; before this endpoint
  existed, a key committed to a public repository had to guess a name to reach
  anything else its Project allows. Listing hands the finder the whole menu at
  once, including the expensive alias the application was never told about. That
  is an operator's decision per key rather than an implication of being able to
  call, so it is now one.

  The unset-scope default stays `inference` alone: a key that names no scopes is
  the narrowest key there is, and widening what that means would have granted
  enumeration to every existing key without anyone deciding to. The bootstrap
  key is granted `discovery` explicitly, so the first-run checklist still proves
  `models.list()` end to end. `halro key create` mints an inference-only key, as
  it already does for every other scope; scopes are chosen in the console's key
  dialog or through the Admin API.

- A built-in per-minute ceiling on the requests one authenticated caller may ask
  Halro to answer from its own state: 600 per Gateway Key and 5,000 per Project,
  refused as `429 rate_limit_exceeded` with a `Retry-After`. It has no
  configuration surface.

  Halro's two other bounds both leave this ground uncovered. The per-source
  limiter runs before authentication, counts addresses rather than callers, and
  `gateway.source_rate_limit.requests_per_minute: 0` is a supported setting an
  install behind a shedding proxy may legitimately choose. The Project limiter
  charges RPM, TPM and concurrency for work that is about to reach a provider —
  it is a bound on spending, which is why a Project may set RPM to `0` and mean
  it. A request Halro answers without a provider call spends nothing, so neither
  is the right budget to charge it against, and until now the two together could
  be configured down to nothing at all for model discovery, deferred polling, and
  the resource plane's `404` for an identifier that names nothing.

  It applies to discovery and to the whole resource plane — files, batches, async
  invocations and deferred responses — where a retrieval, a cancellation or a
  miss returns before any accounting is opened. A call on that plane that does go
  on to reach an upstream still passes the Project limiter, so a `429` there is
  now possible where the Project's own RPM is unlimited; the new
  `halro_policy_rejections_total{reason="key_rate"}` separates the two. The
  inference path is deliberately untouched: every request that proceeds on it
  reaches the Project limiter, and the refusals that come earlier are strictly
  less work than this bound would add to the hottest path in the gateway.

  The control plane has had a ceiling of exactly this shape since Run Governance
  shipped; it now shares the implementation (`internal/keylimit`) rather than
  owning a second copy of it.

- An alias with nothing left to try now says which kind of nothing. Where every
  candidate is suspended, the refusal is `all_candidates_suspended` (503) and its
  sentence separates an exhausted quota from an unusable credential from an
  ordinary outage — because those send an operator to the billing page, the
  credential store, and the status page respectively, and send a caller to
  different conclusions about whether waiting helps. A dead credential carries no
  `Retry-After` at all: nothing is scheduled to fix it, and a hint saying
  otherwise invites a retry loop that cannot succeed. The refusal names no
  upstream, credential or deployment — a Gateway key must not be able to
  enumerate an operator's accounts by reading error bodies.

- `halro_route_suspended{scope_kind, reason}`, plus
  `halro_route_suspension_transitions_total{reason}` and
  `halro_route_probe_admitted_total{reason, outcome}`. Three figures because they
  answer three questions: what is out now, how often it happens — which a gauge
  cannot show, since a suspension that begins and ends between two scrapes reads
  as a quiet period — and whether the windows are set anywhere near right, since
  a scope that recovers on nearly every probe is being held down too long.

- Two alerts with runbooks. `HalroCredentialUnusable` is critical because that
  suspension has no window: a dead key does not heal, so nothing in Halro ends
  it, and the alert is the only signal until somebody replaces the secret.
  `HalroProviderQuotaExhausted` is a warning.

- `GET /admin/api/v1/route-suspensions` is where identity lives. The
  caller-facing refusal names nothing and the metrics carry enumerations only,
  so an operator answering either alert has exactly one place to learn which
  credential — including the revision the refusal was recorded against, which is
  what they are comparing against when they wonder why it is still there.

- `halro_provider_failure_reason_total{reason, provider_status}` counts upstream
  refusals by the canonical reason Halro reached and the status it was looking at.
  The interesting cell is not a recognised reason, which only appears once
  something already classifies it; it is `{reason="unclassified",
  provider_status="402"}` — a refusal Halro took no meaning from. Only Kimi Code's
  402 has vendor-specific status semantics in the tree today, so for every other
  upstream "out of quota" and "subscription lapsed" currently arrive with no
  reason attached and nobody knows which status carries them. The five named
  reasons are published at zero until they happen, because an absent series and a
  series at zero read differently to an alert. The counter caps its own tracked
  label set and reports what it dropped as
  `halro_provider_failure_reason_dropped_total`.

- The usage history is reconciled against the Ledger every hour. Each
  accounting day older than 48 hours with no open lease has its total row
  compared with that day's balances (known cost, provider tokens and
  unknown-cost attempts), so a deleted history row — which fails no MAC — is
  noticed. A disagreement is counted in
  `halro_usage_history_reconcile_mismatches_total` and logged per day.

### Changed

- Usage history moved out of memory into an on-disk index,
  `data/history/history.db`. Every settled attempt and finished request is kept
  there, written in batches off the request path with a per-row HMAC, and
  rebuilt from the Ledger whenever it cannot be trusted. Memory for usage no
  longer grows with history: at one million requests of history the resident
  heap is about 1.3 GB smaller and a cold start no longer reloads the usage
  window. The first start after upgrading builds the index from the Ledger in
  the background; readiness does not wait for it. `halro.db` migrates to schema
  41, which drops the old usage checkpoint and daily rollup tables. A write to
  the index that fails stops it applying new records until the write succeeds
  again, then replays the gap from the Ledger; while it fails, memory does not
  grow with traffic. A catch-up that ran while live records were arriving — on
  the maintenance tick, or behind an Admin usage read — could make the index
  silently skip a record the collector had already taken off its queue, so the
  usage history came out a few requests short of the Ledger and `halro usage
  verify` failed; records are now only ever applied in order under one lock.
- `usage.console_window_days` and Settings → Instance now set only the default
  range of the attempt log and the failed-request list. Shortening it discards
  nothing, so it no longer asks for confirmation, and it is no longer bounded by
  `usage.retention_days`; `acknowledge_trim` and `max_days` are gone from the
  settings API. Dashboard request-latency percentiles are read from the hourly
  histogram, the same way the summary view reads them.
- The `halro_usage_window_*` and `halro_usage_checkpoint_*` metrics are
  replaced by `halro_usage_history_*`, which report pending rows, the stored
  watermark, build state and write cost.

- **The configuration schema version advances, and a configuration file now says
  which shape it is.** `version` shipped as `1` in every release from v0.3.0 to
  v0.8.5 — across two retirements — so the key recorded nothing and the
  exact-equality check against it was inert. It is `2` as of this change, and
  `halro config migrate` moves a file from one version to the next.

  The check is now directional, because the two directions do not have the same
  answer: an older file has a way forward and is told what it is, while a file
  from a newer Halro is refused outright. Repairing a shape this binary has
  never seen would be the fail-open half of the same check.

  Operators editing a configuration by hand: the `version:` line becomes `2`,
  which is what `config migrate` writes for you. No data directory is affected.

- **The v0.8.1 `providers` section is refused rather than accepted.** It was
  kept in the decoding contract when provider connections moved into the
  Admin-managed credential workflow, so `providers.bedrock.region` was decoded,
  trimmed and validated while nothing read it — an operator who still had it
  believed it was choosing the region their Bedrock calls used, and the fact
  that the value was checked made it look acted on. It is a row in the
  retirement table now, with the same refusal and the same way out as every
  other retired key: `config migrate` deletes it, and there is no value to carry
  because the region belongs to the credential the console holds.

  `LegacyProviders`, its validation and its trimming are deleted with it. A
  section that is read by nothing and accepted anyway is the "retired but still
  accepted" placeholder pre-1.0.0 exists to avoid.

- A retired configuration key now names the key that replaced it and why, from
  one table rather than a hand-written branch per removal. `circuit_breaker` had
  such a message; `elevation_window` had none, and an operator holding a v0.3.0
  configuration met `field elevation_window not found in type
  config.ModelCapabilityDetection` — a sentence about a Go type. The
  `RetiredCircuitBreaker` struct that existed only to be refused is gone with
  it: the table is checked against the file before decoding, so a retired shape
  no longer has to survive in Go to be answerable.

- The SBOM steps no longer treat "could not reach the registry" as "the SBOM is
  bad". Each `docker run` of the digest-pinned Syft was one step, so every reason
  it could not finish looked identical — and on 2026-09-20 Docker Hub's auth
  endpoint reset the connection while pulling Syft itself, turning a
  documentation-only commit red in eight seconds. That is the same shape as the
  npm advisory incident the day before, and `scripts/sbom-gate.sh` carries the
  same reasoning: a red main everybody knows to ignore is worse than no gate.

  The discriminator is structural rather than a match on error text. A completed
  run leaves a parseable SPDX document naming at least one package; a run that
  never reached a registry leaves none. Only the second earns a retry, and after
  the retries branch CI warns and carries on. **A document that is not usable
  SPDX still fails immediately and is not retried** — that is a corrupt artifact
  rather than a busy registry, and retrying would only publish it later. The
  release workflow passes `--require-registry`, so a released artifact still
  never ships without its SBOM.

- **Breaking configuration change.** The `circuit_breaker` section is replaced by
  `routing`, and an instance that still has the old section refuses to start with
  a message naming the three keys that moved. It is a refusal rather than a
  silent default because the two are not the same control: the breaker counted
  only upstreams that stopped answering, and counted an upstream that answered
  and refused — a 429, a 401, a spent quota — as a *success* that cleared its
  failure streak.

  `consecutive_failures` becomes `routing.availability_failures`, `open_duration`
  becomes `routing.suspend_for` (with a new `routing.max_suspend_for` ceiling it
  doubles towards), and `half_open_max_requests` becomes
  `routing.probe_requests`.

- An upstream that refuses to serve is now remembered, and remembered against
  the thing the refusal was actually about. A dead credential behind five
  deployments is discovered once rather than five times; a spent quota stops
  collecting a failed attempt from every request; and a refusal the gate has
  recorded no longer ends the request that found it, so a 401 falls over to the
  next provider instead of failing the caller. Ambiguous failures still stop the
  walk, because a 5xx that may already be billing must not be duplicated
  elsewhere.

  Credential refusals do not expire on a clock — a dead key does not heal — and
  clear when the operator replaces the secret, so fixing it is the whole of the
  fix. Everything else uses a doubling window that honours the upstream's own
  `Retry-After` where it gave one. A probe that fails doubles the window of
  every suspension it was let through — including a deployment the active
  prober took out, whose probe request fails for a reason recorded against its
  provider — so a suspension's end and evidence move with each failure and the
  probing backs off, rather than showing an end long past while still refusing.

  This replaces the circuit breaker and the registry's probe-health map, which
  were two answers to one question, keyed differently and unable to see each
  other. `internal/circuit` is removed.

- A route target now carries the credential it authenticates with and that
  credential's revision. The scope of an upstream refusal is not always the
  target — "out of quota", "subscription lapsed" and "this key is no longer
  valid" are properties of the credential, and one credential commonly backs
  several deployments. Nothing acts on this yet; it is what lets a later change
  attribute such a refusal once instead of rediscovering it per deployment, and
  the revision is what lets that knowledge go stale on its own when an operator
  replaces the secret.

- The default attempt budget reaches every target of a modest fallback chain.
  `gateway.max_total_attempts` moves from 3 to 4 and `retry.max_attempts_per_target`
  from 2 to 1. The budget is shared across the whole request, so the number of
  candidates a request can reach in the worst case is
  `ceil(max_total_attempts / max_attempts_per_target)` — at 3 and 2 that was two,
  and an alias with a third route had it configured, enabled, healthy, and never
  called unless something refused an earlier target before dispatch. One attempt
  per target is also the better default on its own terms: asking the same upstream
  again helps only a transient blip, and it spends an attempt the next provider
  could have had. An alias with a single target has nowhere to fall back to and is
  the case for raising it again.

  **An existing `config.yaml` is not rewritten and keeps its current values** —
  both keys are already written in the file, so this changes new installs only.
  `docs/guides/alias-failover.zh-CN.md` has the arithmetic, including why the
  figure is a floor rather than a ceiling.

- The Ledger's accounting state no longer grows with history. Settled attempts,
  leases and event digests leave memory once they are final, and a start resumes
  from an authenticated snapshot of the remaining state bound to the Ledger chain
  head, replaying only the suffix written after it. A missing or mismatched
  snapshot falls back to a full rebuild from the WAL. At a million requests of
  history the heap is about 19 MiB, down from about 2.9 GiB, and a start from the
  snapshot takes under a second (0.5–0.9 s measured).

- Ledger sealing is on by default, at 256 MiB of active WAL (it was off, at
  8 GiB). Opening the Ledger reads the whole active generation, so its size is
  what bounds a start. Sealing renames a full generation aside and continues the
  hash chain in a new one; nothing is deleted. An existing configuration that
  sets the old values keeps them — see "Upgrading from v0.8.5" — and `halro
  start` warns once at startup when sealing is off and the active WAL is already
  past 256 MiB.

- Finished Work Units, their Runs, and Outcomes move out of memory into
  `data/history/archive.db`, which is bound to the Ledger chain head and the
  Governance journal it was written from and rebuilt from them when it does not
  match. Memory keeps the 4096 most recent Outcome heads. At 100,000 finished
  Work Units the governance heap stays at about 15 MiB, where it used to hold
  about 360 MiB; the archive takes about 5 KB on disk per Work Unit. Admin
  listings of Work Units, Runs and Outcomes are paged through the archive. The
  archive is not carried in backups: a restore rebuilds it from the Ledger and
  the journal.

- In the console, a route group is headed by its public model alias: copyable,
  described in one sentence, and with a control that opens the workbench already
  filled in. It says how many projects authorize the alias, and the workbench
  reports what a call cost and which project paid for it.
- The console's Providers page shows, above its tabs, what an upstream is
  refusing — which credential, connection or deployment, for what reason, and
  against which credential revision — read from the route-suspension list, so
  an operator answering `HalroCredentialUnusable` no longer has to query the
  Admin API for it. Re-saving the credential, the remedy, is on the same page.

### Fixed

- A slow metadata write could quarantine a Deployment's pricing for good, and
  with it every request to that Deployment. Pricing detected a wall-clock
  rollback by comparing each selection's time with the newest one already
  committed, so a selection that waited for its write longer than
  `pricing_clock_rollback_tolerance` (2 s) while a newer one committed was taken
  for a clock that had gone back; a forward jump was judged with a clock reading
  taken inside the write, so a stall longer than the forward tolerance (30 s)
  looked like one. An 8-hour soak hit the first after 7 hours under disk
  pressure: every request from then on failed with 503 `accounting_unavailable`,
  and readiness stayed down after a restart. A clock jump is now judged by the
  wall clock drifting from the monotonic one, both read when the price is
  selected, so neither waiting nor commit order counts. The first selection
  after a start, which has nothing in memory to compare with, still checks the
  persisted high-water mark, so a clock rolled back while Halro was down is
  still caught. This does not release a Deployment already quarantined this
  way: no Admin action or command lifts a `wall_clock_*` quarantine yet (the
  restore-confirm action lifts only `restored_*` ones), so such a Deployment
  stays blocked until it is replaced.

- A deferred (background) Response returned to its queue was counted against
  Token Guard again every time it came back out. Token Guard is checked before
  the Project limiter and the accounting state, and a refusal by either only
  released its concurrency slot, so the request's tokens stayed in the window.
  Under a strict `temporary_block` policy two returns were enough to fail the
  request with `token_guard_blocked` — although it had never reached an upstream
  — and to block the key for everything else it sent. A deferred request
  refused before the Ledger records it now takes its Token Guard admission back,
  including the violation that admission raised (only its own, so overlapping
  retries cannot leave one behind); synchronous requests are counted as before,
  because their caller decides whether to retry.

- The idempotency index bucket was the only durable bucket missing from
  `requiredBuckets()`, so the check that runs after every migration — "metadata
  schema N is missing bucket X" — did not cover it.

  Nothing was wrong in practice: migration 40 creates it in the same
  transaction as the schema bump, so it always exists. What was wrong is that
  the one bucket whose absence has a bad failure mode was the one not asserted.
  `tx.Bucket` returns nil for a bucket that is not there and bbolt's `Get`
  dereferences the receiver, so a missing index would panic on the first keyed
  request rather than refuse to start with the message that exists for exactly
  this. Both other index buckets, and every bucket added since, are listed; this
  one is now too.

- A response-header timeout was reported as a connection that could not be
  established, which sent operators to check DNS, TLS and the egress proxy for
  an upstream that had been reachable the whole time.

  `TransportClass` recognised exactly one timeout, `context.DeadlineExceeded`.
  Both HTTP transports answer an expired `gateway.attempt_response_header_timeout`
  with a `net.Error` of their own instead — `http2: timeout awaiting response
  headers`, and the HTTP/1 equivalent — which reports `Timeout()` and wraps no
  sentinel, so it fell through to `connect`. The console then showed "No secure
  connection could be established" beside "The upstream may have executed or
  billed the request", which cannot both be true, and the advice attached to that
  class pointed at the network rather than at the timeout the operator had
  configured. It is the failure a slow reasoning model produces on a long
  prompt, so the class was wrong exactly where it was most consulted.

  A timeout is now recognised by reporting itself as one, and only when the
  request had already gone out: a dial or a resolution that ran out of time
  never reached the upstream, and stays `connect`, because "the connection was
  not made" is the true thing to say about it.

  That also ends a disagreement a stalled TLS handshake had with itself. The
  handshake is bounded by a context and by the same deadline on the connection,
  so which error surfaces is a race: the context's
  `context.DeadlineExceeded`, or a read returning `*net.OpError`. The first was
  already `timeout` and the second was `connect`, so one stall reported two
  classes — and two statuses, `504` and `502` — depending on which deadline
  fired first. Both now say `timeout`. Making them agree the other way would
  mean deciding that every expired `attempt_connect_timeout` is a connection
  failure rather than a timeout, which is a larger change than this one and has
  not been made.

  **The status a caller receives changes with the class.** A response-header
  timeout answered `502 provider_error` and now answers `504 provider_timeout`,
  which is the status the condition has always deserved — a gateway whose
  upstream did not answer in time is what 504 is for. Clients that switch on the
  status or the code see the new pair. Retry and accounting semantics do not
  move: both follow from whether anything was sent rather than from the class,
  and the attempt stays ambiguous and non-retryable. Routing does not move
  either — `internal/routegate` already widened the suspension scope identically
  for both classes — and the Ledger already held both as valid classes.

- A row in the usage summary said how many tokens were reported and not how
  many were estimated, so a row could sit visibly below a provider's own figure
  with nothing on screen explaining the difference.

  The figure has always been the accounting total minus the part that came from
  a conservative upper bound rather than from what the provider said. The tile
  above the table says so whenever there is a remainder; the rows did not, which
  is exactly where an operator reconciles against an upstream console. A gap of
  a few per cent between the two reads as lost data when it is a column
  definition.

  Each row now carries the same note the tile does, and only when there is
  something to note — a row with nothing estimated stays quiet rather than
  showing a zero that reads as a qualification.

- An upstream that answered "your allowance is spent" was routed as though it
  had answered "you are going too fast".

  Six of the nine upstreams Halro speaks to put both on HTTP 429 and separate
  them only by the code in the body — Kimi's own troubleshooting page says it
  outright: *"429 is not a single cause. Check the `error.type` in the response
  first."* Halro read the status and stopped, so every one of them was
  classified `rate_limited`, which probes again after a second and doubles to a
  minute. An exhausted balance does not clear on that timescale; Anthropic
  documents its spend-cap refusal as carrying no `retry-after` and failing until
  access resumes.

  The consequences were the ones the admission gate was built to prevent.
  `subscription_quota_exhausted` was produced by nothing in the tree, so the
  quota policy — fifteen minutes doubling to six hours, the centrepiece of the
  route-eligibility design — was unreachable on live traffic, and
  `HalroProviderQuotaExhausted` watched a series that could never appear.

  Refusals are now read for the code before the status, and on the code half
  alone: an upstream that names the field it refused arrives as `code:param`,
  and a table keyed on the whole identifier would miss it. What landed is
  exactly what each vendor publishes, and no further: OpenAI's
  `insufficient_quota`, `credit_balance_exhausted` and its two spend-limit
  codes, Kimi's `exceeded_current_quota_error`, Anthropic's `402 billing_error`,
  BigModel's `1113` and DeepSeek's `402`, with the two that need to know who
  said them gated on the provider type — a bare number means nothing without its
  vendor. MiniMax's
  `1008` and `2056` are classified in its adapter, because they arrive as
  business codes inside a body the gateway's classifier never sees; `2056` was
  previously read as an ambiguous 5xx, which is to say as a call that might have
  been billed.

  **Two documented cases are deliberately not detected**, and both wait for a
  real response rather than a cleverer guess. Anthropic's monthly spend cap
  arrives as `429 rate_limit_error` — the same status and the same type as an
  ordinary rate limit — distinguishable only by a missing `retry-after` header;
  reading an indefinite condition out of an absent header would turn a transient
  limit into a suspension a human has to clear. Gemini's daily quota is the same
  shape one level down: its adapter surfaces `error.status`, which for a 429 is
  the RPC name `RESOURCE_EXHAUSTED` for both the daily quota and the per-minute
  limit, so the distinction lives somewhere the adapter does not read. An entry
  for a spelling no Gemini path produces would be unreachable code that reads as
  coverage, which is the failure being fixed here.

  The window lengths and whether a quota is metered per credential or per model
  still wait on real refusals; the design takes the conservative side of both.

### Security

- Built with Go 1.26.9 (from 1.26.6), for standard-library fixes in `net/http`
  and `crypto/tls`.

## [0.8.5] - 2026-09-20

### Changed

- The console's attempt log under Usage was redesigned. A row is now one real
  Provider attempt — a request's retries and fallbacks appear as separate rows —
  carrying the request, deployment, route, result, tokens and cost, latency and
  completion time, with cost distinguishing a conservative upper bound from what
  the Provider reported. It adds filtering by time range (last hour, 24 hours, 7
  days, or a custom range) and by status, a count of the filters in effect, and
  an empty state that says how to widen the range rather than only that nothing
  matched.
- The release workflow's downstream preflight proves what it claims. It verified
  the release App's write access by reading `.permissions.push` from `GET /repos`,
  which is the user-shaped admin/push/pull triad and does not render a narrowed
  installation token's `contents:write`; on its first ever execution it failed a
  release whose credentials were correct. The write proof is now the token request
  itself — GitHub refuses to mint an installation token exceeding its grant — and
  the step checks reachability against `/installation/repositories` and prints what
  it found.
- The `npm audit` gate no longer treats "could not reach the registry's advisory
  endpoint" as "found vulnerabilities". Both made the command exit 1, so an npm
  incident turned a commit that touched no dependency red — on 2026-09-19 the
  registry retired `/security/audits/quick` while `/advisories/bulk` answered
  503, and main went red on a docs-only change whose PR had passed eleven
  minutes earlier. `scripts/npm-audit-gate.sh` separates the two structurally: a
  completed audit always carries a per-severity count, an endpoint error carries
  none. Only the latter earns a retry and, if it never lands, a warning stating
  that the gate did not run; an audit that reports vulnerabilities still fails on
  its first run. The release workflow passes `--require-endpoint`, so a release
  stops rather than publishing an artifact on "the gate did not run".
- A Homebrew install now ships the gateway's own example configuration and says
  what to do with it. `halro.config.example.yaml` was in every release archive
  but not in the formula's install list, so `brew install` produced a binary
  whose `halro init` refused with "open config: no such file or directory" and
  no file to copy. The caveats now carry the first-run commands, the fact that
  the example keeps its data directory and master key relative to the working
  directory, and where the one-time Admin setup token appears.
- The Debian package explains itself in `README.Debian`. It already shipped the
  example configuration, the systemd unit and a locked-down `halro` user, and
  said none of it: the unit is installed but not enabled, `/etc/halro/config.yaml`
  is deliberately not created, and the example's relative `data_dir` has to
  become `/var/lib/halro/data` — a subdirectory, because the exclusive lock is
  taken in the parent — before the unit can start under `ProtectSystem=strict`.
- `tools/release/prepare_release.py` moves the mechanical half of a release
  preparation: the `## [Unreleased]` entries into a dated section with its
  compare link, the README image tags, the `web/` package version and lock, and
  the two dependency-license drift hashes the bump displaces — the surfaces
  v0.8.1 and v0.8.2 both shipped without. It scaffolds the assessment record
  with the range and a trigger table computed from the paths the range touched,
  and refuses rather than guesses when a surface is missing.
- `packaging/apt-repository/` now mirrors what actually runs in the private APT
  control plane, and says so: that repository is authoritative, this copy exists
  because it is private and the verification procedure should be publicly
  readable. The two had drifted in both directions — the control plane had the
  release-commit argument and the `dpkg-deb` field matrix, this copy had the
  `checksums.txt` membership assertion and the prerelease tilde fix.
- A release's GitHub Release notes are now the version's own `CHANGELOG.md`
  section rather than GitHub's generated pull-request list. v0.8.4 published
  with its eleven dependency bumps listed above its one substantive change,
  which described how the work arrived rather than what the release is. The
  publish step refuses rather than publishing empty notes.

## [0.8.4] - 2026-09-18

### Added

- `halro-deadman` now carries build identity in every shape it ships — tarball,
  `.deb` and container — and answers `-version`. It was released with
  `-ldflags "-s -w"` and no buildinfo, so a probe that stopped reporting could
  not be asked which build it was. `-check-config` still wins when both flags
  are given, so a deployment gate that composes its flag list cannot be
  satisfied by a run that validated nothing.

### Changed

- Token windows (`max_context_tokens`, `max_output_tokens`) are now owned by the
  Deployment alone. Provider and catalog numbers described an upstream and were
  being applied as a hidden minimum at routing time, copied into the immutable
  capability snapshot, and able to raise a capability review on their own. They
  are still served as metadata, a Deployment's own guards are still enforced, and
  a newly published model's window no longer has to reach Halro's bundled catalog
  before an operator can configure it. An unset guard means the upstream's own
  limit applies, which is what the console has always called it; a Deployment
  created without one no longer inherits a catalog number in its place.
  Capability snapshots taken before this release keep their stored numbers;
  nothing reads them as a claim any more.
- Saving a Deployment from a capability detection must name the detected
  capabilities it retains. Omitting them used to be reported as a target
  mismatch, which described the wrong problem; it now answers
  `capability_detection_capabilities_required`. On an update through the Admin
  API, omitting `capabilities` means "leave them unchanged" rather than
  restoring catalog defaults — the console always sends the complete set, but
  the API is a public contract and other clients were being silently widened.
- `halro ledger verify` and `halro usage verify` now say which state they found
  when a directory has not billed a request or exported usage yet. Both used to
  answer a bare "chain could not be authenticated" or an `open …/manifest.json:
  no such file or directory`, which reads as corruption on a fresh install.
  Neither gate was relaxed: the empty case is byte-identical on disk to an
  erased one, so both still exit non-zero — they now name both possibilities.
- Shutdown is bracketed in the log. A log that stopped after "listener started"
  was indistinguishable from a kill; draining, closing and the outcome of the
  close each have a line now.
- Dependency refresh: the AWS SDK group and eight Admin UI packages, plus the
  official SDKs and tooling the compatibility suites pin. No dependency was
  added, removed or relicensed (`docs/verification/dependency-license-review.md`).

### Fixed

- Every published release artifact is now checksummed and signed. Debian names
  the gateway package `halro_<version>-1_<arch>.deb` with an underscore, so the
  `halro-*` globs in the checksum, cosign and verify steps matched only
  `halro-deadman_*.deb`: both `halro_*.deb` reached every release from v0.7.1
  through v0.8.3 with no entry in `checksums.txt` and no Sigstore bundle. SLSA
  provenance covered them throughout and was the single surviving binding.
  Downstream, `verify-release.sh` relied on `sha256sum --check
  --ignore-missing`, which exits zero as long as something verified; it and
  `container-push` now assert membership per artifact before trusting it.
- A prerelease version no longer corrupts its Debian package name. Bash 5
  expands a bare `~` in a pattern replacement to `$HOME`, so `v1.2.3-rc.1`
  produced `1.2.3/home/runnerrc.1` instead of `1.2.3~rc.1`.
- Enabling the first authenticator no longer risks losing its recovery codes.
  The session gate opens the moment the factor is enabled, so a focus refresh
  could replace the one screen those codes are shown on; the restricted surface
  now stays mounted until they have been saved. The sign-in form also says that
  a code already used to sign in cannot be reused.
- `usage verify` no longer certifies an empty ledger sitting under a surviving
  usage tree, and the backup restore report that names every Gateway Key whose
  enabled flag it restored now has a test for the case it exists for.

## [0.8.3] - 2026-09-18

### Added

- Remote first-administrator setup can consume a fixed-format token and
  absolute expiry envelope from `admin.setup_token_file`; the CLI can generate
  a new private token file without printing the secret, and restarting a Pod
  cannot renew an expired file.
- Explicit Kubernetes Init and idempotent administrator Bootstrap Job examples
  plus an offline Doctor/Audit verification Job avoid requiring production Pod
  log or exec access for first installation.

### Changed

- `halro serve` now fails closed when an instance that has **no administrator
  yet** is reachable beyond loopback (a non-loopback `admin_listen`, or a
  configured `admin.external_origin`) and has no setup-token file. Configure
  `admin.setup_token_file`, or run the offline `halro admin bootstrap` flow,
  before upgrading such an instance. An instance that already has an
  administrator is unaffected, and `halro start` still prints a generated
  one-time setup token instead of refusing, because it has a console to print
  it to. `serve` is the container entrypoint and does not.
- First-administrator creation, its audit intent and its operation completion
  marker now commit atomically. `admin bootstrap --if-needed --operation-id`
  safely reports a matching completed operation without replacing its password,
  and refuses completion markers without a matching authenticated Audit event.

### Fixed

- A disabled Admin control no longer fades the enabled one with `opacity`, which
  made its contrast depend on whatever it sat on. The Developer response-mode
  toggle rendered at 1.90:1 on Light; every disabled control now uses a named
  foreground held at WCAG AA in both themes.
- Run Governance told "outcome data is partial" and "outcome data could not be
  read" apart in its data and not in its display: both rendered as the same
  warning panel. An unknown cost or outcome status now has its own treatment.
- A documentation link in the Provider pages inherited body colour with no
  underline, so it was discoverable only by hovering. Links in prose now carry
  both colour and underline.
- The Admin page gutter no longer shrinks to 12.8px at the narrowest supported
  width, nor grows past 100px on a wide monitor.

## [0.8.2] - 2026-09-17

### Added

- Provider connections can now use Admin-managed HTTP CONNECT egress proxies.
  Proxy definitions support encrypted Basic Auth, explicit private-network and
  cleartext acknowledgements, hot activation, safe diagnostics, and per-Provider
  binding without silently falling back to a direct connection.
- The Admin console now has a documented visual system with shared foundations,
  component contracts, responsive navigation, compact settings navigation, and
  visual-review evidence across supported routes, themes, locales and viewport
  widths.

### Changed

- Bedrock Mantle regions are selected as part of the saved Credential and bound
  to its regional endpoint instead of being taken from a global YAML default.
- Provider, Credential and outbound-proxy resources use denser responsive rows,
  clearer operational status, more consistent actions and accessible overflow
  menus across desktop and narrow layouts.
- Provider egress advances the bbolt metadata compatibility fence to schema 38.
  Take and verify a complete backup before upgrading; rollback to v0.8.1 requires
  restoring that pre-upgrade backup.

### Fixed

- v0.8.1 configuration files containing `providers.bedrock.region` remain valid
  during an in-place upgrade. The retired key is accepted and validated for
  compatibility, but no longer changes saved Credentials or Provider connections.
- Admin layouts no longer overflow or lose actions at intermediate and narrow
  widths, including the outbound-proxy row that previously collapsed its fields.

## [0.8.1] - 2026-09-16

### Added

- The `halro` CLI now provides generated top-level help through `--help`, `-h`,
  `help`, and `help <command>`, covering every supported command from one
  descriptor list.
- Prometheus rules and runbooks now alert when shutdown truncates active
  Provider attempts or an Accounting Lease remains pending beyond the maximum
  configured request or stream duration.

### Changed

- Provider attempts now persist the concrete southbound primitive selected for
  each operation through reservation, start, settlement and recovery. Ledger
  validation rejects settlements that change any Provider attribution.
- Release validation always uses fresh Go and SDK test results, rebuilds and
  compares the embedded web bundle with Node 22, and checks downstream package
  repository credentials and write permission before creating an immutable tag.
- Release operators can deliberately publish only the immutable GitHub Release
  and GHCR images while leaving Homebrew and APT on their previously accepted
  version; full package-channel publication remains the default.

### Fixed

- Portable Responses and Anthropic Messages streams now finish facade-specific
  terminal events inside the request lifecycle. If the client cannot receive
  that terminal event, the request is recorded as failed while the completed
  Provider attempt keeps its real settlement and is never retried.
- Failure-capture request bodies are truncated before entering the asynchronous
  queue, bounding queued memory by the configured capture limit as well as the
  queue's record count.
- Workbench Go examples now handle request construction, transport and HTTP
  errors, close response bodies, bound response reads and report scanner errors.
- Provider and Credential rows no longer overflow horizontally at intermediate
  desktop widths; secondary facts collapse into the existing expanded detail.

## [0.8.0] - 2026-09-11

### Added

- Provider configuration now models the upstream product as a stable Offering,
  Access Surface and account Region. BigModel / Z.AI includes separate mainland
  and global General API and Coding Plan profiles, with product-bound credentials,
  connection groups and model capability declarations.
- Failed-request diagnostics can retain an encrypted, size- and time-bounded copy
  of the Gateway request when explicitly enabled. The Usage console adds a
  filterable final-failures view, audited payload reveal and clearer Provider,
  product, region and standardized failure attribution.
- Release artifacts now include per-architecture SPDX image SBOMs for both the
  Halro gateway and independent dead-man probe. Both images are scanned before
  publication, and compatibility SDK dependencies are hash-locked, license-
  reviewed and vulnerability-audited.

### Changed

- Restricted subscription products persist the exact policy revision accepted
  for both the credential and connection. Missing or stale acknowledgement is
  withheld at activation with an actionable reason. MiniMax Global's wire-
  indistinguishable General and Subscription identities are explicitly marked
  `operator_declared_unverified` and require separate product-bound confirmation.
- BigModel reasoning translation is scoped by exact Profile and model. An
  explicit `reasoning_effort=none` now sends `thinking.type=disabled` where the
  upstream permits it, while forced or unknown combinations are rejected before
  Provider I/O instead of silently changing intent.
- Failure capture writes use one bounded asynchronous worker. Daily limits
  survive restart, failed writes do not inflate metrics, and shutdown drains or
  cancels the worker within the configured deadline.
- The release workflow requires a successful ordinary `main` CI run for the
  exact commit, supports an idempotent retry after tag creation but before the
  GitHub Release, and archives formal or dry-run evidence atomically.

### Fixed

- Crash recovery preserves frozen Offering, Profile and account Region through
  settlement, Usage checkpoints and Parquet; the Ledger rejects settlements
  that change Provider attribution or carry inconsistent failure semantics.
- Provider error prose can no longer carry an echoed credential through the
  encrypted capture, Admin payload, HTTP error chain, logs, audit records or
  on-disk diagnostic data.
- Usage failure filters now follow query-only navigation and browser history;
  legacy missing attribution is shown as unknown without mislabelling normal
  regionless products.
- Provider and Credential forms explain fixed-region conflicts and required
  fields, lock pending mutations against duplicate submits, support stale-policy
  re-confirmation, expose endpoint-derived regions, distinguish payload reveal
  failures, and provide wrapping keyboard navigation for their tabs.
- Stable literal compatibility gates now freeze every built-in Profile, Surface
  and Offering identifier together with its critical bindings.

### Operator impact

- **Back up and verify the v0.7.1 data directory before the first v0.8.0 start.**
  Metadata schema 36 upgrades atomically to 37 and rebuilds the derivative Usage
  checkpoint as version 14 from the authenticated Ledger. Parquet manifests and
  rows use schema 8. Re-initialization is not required.
- A v0.7.1 binary refuses metadata schema 37 before binding listeners. Rollback
  after v0.8.0 has opened the directory therefore requires restoring the
  pre-upgrade v0.7.1 backup; do not point the old binary at the upgraded directory.
- Existing BigModel Coding Plan and MiniMax Subscription connections, plus
  MiniMax Global General connections covered by the same product-identity
  responsibility, are withheld until an operator reopens the Credential and
  Provider forms and accepts the current policy revision. Halro does not infer
  consent from legacy enabled state or audit history.
- Failure captures no longer retain arbitrary upstream response prose or model
  output. They keep a safe structured status/class or response shape alongside
  the request, which preserves diagnosis without extending trust to text that
  may echo a Provider credential.

## [0.7.1] - 2026-09-07

### Added

- Release packaging now includes Debian packages for `halro` and
  `halro-deadman`, together with source-controlled Homebrew and signed APT
  publishing automation. The GitHub Release remains the immutable artifact
  source for both package channels.
- `admin.mfa_policy` accepts `administrators_required`, which requires MFA for
  `administrator` accounts while leaving enrollment optional for `read_only`
  accounts. Existing `optional` and `required` behavior is unchanged.

### Changed

- The v0.x release workflow now has one supported entry: a manual dispatch from
  `main`. It creates the version tag only after every release gate passes,
  publishes the exact commit's Release and container images, then dispatches
  that version and full commit to the Homebrew and APT repositories. The public
  package page is updated only after downstream clean-host acceptance succeeds.

### Fixed

- Run Governance evidence details keep their hierarchy and explanatory copy
  aligned in the Work Unit explorer instead of rendering the detail row with
  the surrounding list's spacing and border treatment.

### Operator impact

- No data, Ledger, Usage, Governance Journal, or backup format changes are made
  by this patch release; an existing v0.7.0 data directory upgrades in place
  without migration or reinitialization.
- Existing `admin.mfa_policy: optional` and `required` configurations retain
  their behavior. Before rolling back to v0.7.0, replace
  `administrators_required` with one of those older accepted values or the old
  binary will refuse the configuration at startup.

## [0.7.0] - 2026-09-06

### Added

- **Run Governance connects model spend to business work.** Projects may enable
  Work Units and Runs, attach model attempts with the `x-halro-work-unit` and
  `x-halro-run` headers, enforce a Run lifetime budget together with the existing
  Project daily budget, and inspect the complete attribution chain in the Admin
  console. A Run cannot outlive its Work Unit, and closing either boundary fails
  closed against new admissions without losing the settlement of work already
  accepted upstream.

- **Versioned business outcomes and cohort reporting.** Administrators can define
  immutable boolean or categorical outcomes, report revisioned observations, and
  compare outcome coverage, success rate, known model cost, and cost per success
  at explicit accounting and governance watermarks. Missing outcomes and unknown
  prices remain visible; neither is converted to zero. Governance exports use the
  same consistent snapshot contract as the console summary.

- **A separate authenticated Governance Journal.** Work Unit, Run, and outcome
  evidence is append-only and hash-chained without becoming a second accounting
  authority. The Ledger remains authoritative for reservations, settlement, and
  cost. Backups, restore validation, diagnostics, metrics, and the dead-man status
  surface now include the governance state needed to reproduce a report.

### Changed

- Gateway Keys created before this release are backfilled with the inference
  scope. Run and outcome control-plane operations require their own explicit
  scopes, so an upgraded inference key does not silently gain governance write
  authority.

- Accepted OpenAI-compatible responses that cannot be read or decoded are now
  classified as ambiguous. Halro does not retry them against another target and
  settles them conservatively because HTTP success proves the upstream may have
  completed billable work.

- The Admin console's `en-US` catalog now consistently uses American English,
  count-neutral or plural-aware wording, and technically accurate units. The
  localization gate rejects British spellings and singular forms such as
  `1 attempts` from returning.

### Fixed

- Master Key rotation now refuses before mutation when retained encrypted
  captures or provider objects still depend on the current key.
- Admin session refresh can no longer recreate a concurrently revoked session;
  MFA management failures share the credential failure budget.
- Expired failure captures are unreadable before physical cleanup, and audit
  history queries no longer hold the append lock while replaying a large result.
- The SSE decoder accepts bare carriage-return line endings and preserves CRLF
  split across reads.
- Query-only navigation, paginated Admin resource reads, retry idempotency, modal
  pending locks, Project request-size round trips, usage checkpoint visibility,
  dead-man outbox ordering, and runtime gauge reporting retain their intended
  semantics under their documented edge cases.
- Release documentation now describes the actual v0.x workflow, and artifact
  verification uses the certificate identity produced by the official
  workflow-dispatch release path.

### Operator impact

- **Back up and verify the v0.6.0 data directory before the first v0.7.0 start.**
  Metadata schema 35 upgrades atomically to 36. The migration adds governance
  buckets, backfills legacy Gateway Key scopes, and clears the rebuildable Usage
  checkpoint so attribution can be reconstructed from the Ledger. A v0.6.0
  binary refuses schema 36; rollback requires restoring the pre-upgrade backup.
- Usage checkpoint format 12 is rebuilt as format 13. Parquet manifest and rows
  move from schema 5 to 6 and remain readable through the versioned compatibility
  range. The new Governance Journal is stored and backed up beside, but separately
  from, the accounting Ledger.
- Run Governance is disabled per Project until an administrator enables it. The
  existing inference request contract remains valid when attribution headers are
  absent.

## [0.6.0] - 2026-09-04

### Added

- **Failure diagnostics: why a call failed, and which calls actually failed.**
  The console could report that two requests failed in a range and nothing else.
  The attempt table rendered the word "error" while the class, the upstream
  status and the retry/fallback position sat unread in the same payload, and
  clicking the count led to the attempt log — which counts something different,
  because a request that failed one target and succeeded on the next leaves a
  failed attempt behind and is not a failed request.

  The attempt table now names the class in the reader's language and keeps the
  upstream status beside it, with what to check next behind a disclosure.
  `GET /admin/api/v1/usage/failures` — filterable by Request ID, project,
  deployment and interval — serves one row per failed request, derived
  from the same `RequestFinalized` events the summary card counts, so the number
  and the list cannot drift; the card links there. Each row carries the last
  failed attempt as the thing that decided the outcome, and omits that context
  entirely for a request that never called an upstream — an empty provider
  context would report that an upstream did not answer a request that never
  asked one. Those rows are named for what they are: a policy refusal by budget,
  circuit breaker, concurrency, Token Guard, capability or redaction.

  A request that ends badly is now logged once, at `ERROR`, as `request failed`,
  on the same once-only boundary the settlement crosses. It carries the request
  ID, outcome, phase, class, upstream status and identifiers, target, attempt and
  fallback counts, latency, and whether the ledger took the terminal record.
  Attempt failures stay at `WARN`.

  The upstream's own error code and request ID — what a support ticket is built
  out of — now reach the ledger with the attempt, so they outlive the process log
  that used to be their only home. A record written before they were kept says so
  in words rather than showing a blank that reads as "the upstream named none".

- **`gateway.failure_capture`**: keeps the request a failed call sent upstream
  and the answer that came back, so a failure can be reproduced rather than
  guessed at. Off by default; turning it on is a decision about what the data
  directory contains, because this is the only store that holds material a
  caller wrote — the rule that prompts and response bodies never reach a log, a
  metric or an audit record is unchanged.

  Only failures, and only the two outcomes a payload explains
  (`provider_error`, `unsupported_feature`). A successful call is never stored;
  neither is a redaction refusal, because storing the content a policy just
  refused would make the capture the leak the policy prevents; neither are the
  refusals that never reached an upstream, which a runaway client produces at
  its own rate. Records are sealed under the master key and bound to their
  request and project, truncated at `max_bytes`, capped at
  `max_records_per_day`, deleted once older than `retain` — swept whether or not
  capture is still enabled, so turning it off does not strand what it collected
  — and readable only through
  `GET /admin/api/v1/usage/failures/{requestID}/payload` — the only admin GET
  that writes an audit record, because it is the only one that returns a prompt.
  See the Operator Guide before enabling it.

- **Deferred responses: submit on one connection, collect on another.**
  `POST /v1/responses` accepts `background: true` and returns a `queued`
  Response object immediately, so the caller may drop the connection and
  retrieve the answer later by the same id through `GET /v1/responses/{id}`,
  `POST /v1/responses/{id}/cancel` and `DELETE /v1/responses/{id}`. The upstream
  still sees one ordinary synchronous generation; it does not know Halro held
  the answer back. Contract in ADR 0024, guide in
  `docs/guides/deferred-responses.zh-CN.md`.

  Off by default, enabled per Project, because turning it on changes what the
  data directory holds: the **answer to a successful request** is written to
  disk, sealed under the master key and bound to (record id, project id), for at
  most 24 hours. Until now the only store of caller-written material was failure
  capture, which is also off by default.

  Three behaviours an operator has to know before enabling it. Submission
  consumes an RPM slot but not a concurrency slot; the queue is bounded per
  Project (default 100, `429` with `Retry-After` when full) while the workers
  draining it are process-wide. `background: true` and `stream: true` are
  mutually exclusive, and `store: true` is still refused. **A request that is
  `in_progress` when the process restarts fails with
  `deferred_response_interrupted` and may already have been billed upstream** —
  there is no upstream handle to resume, so the conservative settlement of
  ADR 0011 applies and the answer cannot be retrieved.

- **Kimi is served, across the two faces that can be.** One key binds the
  connection group: Chat, which is the only face reaching all four published
  models, and Anthropic Messages. The endpoint prefill is the international host;
  mainland accounts live on `https://api.moonshot.cn` with the same paths,
  headers and bodies — one base URL an operator edits, not a second profile —
  and the keys are not interchangeable between the two.

  `kimi.responses.v1` is **withheld**, and the reason is measured rather than
  missing: that face reasons on every request and cannot be told to stop.
  Both spellings were tried against a real account on 2026-09-02 —
  `reasoning.effort: "none"` is refused outright, and the `thinking` member that
  does switch reasoning off on the Messages face is accepted and ignored here.
  Serving it would have shipped a 200, a bill, and a caller who believed they had
  turned reasoning off. No northbound endpoint loses Kimi and no public alias
  changes meaning; only that one upstream face is unreachable.

- **`usage.console_window_days`**: the console's request and failure detail now
  has a bounded window and is trimmed to it. Before this the aggregate only ever
  grew — measured at roughly 1 GB of checkpoint per day at 10 rps — so the cost
  of a checkpoint grew with the age of the instance rather than with the window
  anyone reads. Defaults to 30 days, floors at 7, and may not exceed
  `usage.retention_days`. It seeds the runtime setting on first start; after that
  it is owned by **Settings → Instance** (`GET`/`PUT
  /admin/api/v1/settings/usage`, revision-checked and audited, with an explicit
  acknowledgement required to shorten it).

- **Generational Ledger sealing** (`ledger.seal.*`, off by default) and the
  offline `halro ledger seal` command: the active WAL is rolled into a numbered,
  compressed segment and a manifest records what was sealed. Nothing is deleted —
  replay runs through every generation into the active file, a manifest with a
  gap refuses to start, and an interrupted roll is settled by the files
  themselves rather than by a flag. Backups carry every generation.

- Eleven metrics covering the retention window, checkpoint segments and sealing,
  all listed in `docs/contracts/metrics-reference.md`.

- **`logging.error_file`**: an optional second log file holding `ERROR` records
  alone, beside the ordinary log rather than instead of it. `logging.level:
  error` already produced an error-only log by discarding the warnings worth
  keeping — an expiring certificate, a failed probe, an attempt retried before
  its request succeeded. This keeps both. Its level is fixed at `ERROR` and its
  encoding at JSON; one `SIGHUP` reopens both files. It holds fewer records than
  the console reports as failed requests, on purpose: the four policy-refusal
  outcomes are not written, because a client in a retry loop produces them at its
  own rate and would fill a bounded file in minutes. Off by default; see the
  Operator Guide.

- **A model addressed on a route that refuses it is now refused before it is
  saved, instead of at every request.** Bedrock Mantle serves each model from
  exactly one of `/v1`, `/openai/v1` and `/anthropic/v1`, and those routes are
  separate profiles (ADR 0007). Nothing stopped a deployment naming
  `openai.gpt-5.6-sol` — an `/openai/v1` model — on `bedrock.mantle.chat.v1`,
  and every request it served came back `400 validation_error` from the
  upstream. Creating or enabling that deployment now fails with
  `model_not_served_by_profile`, naming the profile that does serve the model.

  Both of its probes were the other half of the silence, and both passing.
  Mantle's model list enumerates the account rather than the route — `GET
  /v1/models` answers for models `/openai/v1` serves and the reverse 404s — so
  the probe was asking a question that cannot distinguish the two and reporting
  healthy. The manual connection test and the unattended probe loop now answer
  from the catalogue before dialling, so a deployment created before this check
  existed stops claiming to work in either place.

  This reads absence from the catalogue as a refusal, which everywhere else it
  is not: an uncovered model ordinarily means nobody established what it does,
  and the operator declares it. So it applies only to profiles whose row marks
  the route as partitioned — the five Mantle profiles today — and only when the
  catalogue places the model on a sibling profile. A model no profile covers
  stays the operator's to declare, and a deployment already on the wrong route
  can still be switched off, because what the check protects is traffic and a
  disabled deployment carries none.

### Fixed

- **The console window's lower bound was taken from the wrong end.** It came
  from "the highest sequence discarded, plus one" rather than "the lowest
  sequence still held", so records that were visible before a restart could be
  absent after it, with neither side reporting anything wrong.

- **`ledgerArchivedThrough` swallowed a checkpoint read error**, which made
  compaction stop permanently and silently — the log said nothing about it.

- **The retention grace day was written twice**, once in the maintenance tick
  and once in the offline prune, and stayed consistent only by eye.

- **Kimi's Anthropic face reported its thinking span under
  `output_tokens_details`, and the decoder did not read it** — so every Kimi
  reasoning span was recorded as zero. The `/v1/responses` 502-that-should-be-503
  is fixed with it: a partially unrenderable reasoning payload used to surface as
  a gateway error after the upstream call had already succeeded and been billed.

### Changed

- A cancelled or timed-out attempt is no longer logged as
  `client_disconnected_or_timed_out`, a literal that was not a member of
  `provider.ErrorClass`. It resolves to `canceled` or `timeout`, so every
  `error_class` in the log and the ledger is a value the console can translate
  and an alert rule can group by. Records written before this keep the old value;
  the console still translates it.

- The usage checkpoint moves to version 12 (v0.5.0 shipped 8) and is refused and
  rebuilt from the ledger on first start. The Parquet export format moves to
  schema 5, which is a range the reader already accepts: existing partitions are
  neither refused nor rewritten and stay readable at their own version. No data
  directory re-initialisation is required — see **Operator impact** for what the
  first start after the upgrade actually does.

- **`/v1/rerank` and Async Invoke are not served by this build.** The only
  Profiles backing them — Cohere Rerank 3.5 on Bedrock Agent Runtime and Nova
  Reel Async on Bedrock Runtime — are withheld, so no Deployment can be created
  for either. v0.5.0's documentation described them as Experimental, which read
  as available. Bedrock as a whole is offered through Mantle alone.

- **`usage.retention_days` now has a floor of 7 days**, raised from 1, because
  `usage.console_window_days` may not go below that and may not exceed it. A
  configuration written with 1–6 is refused at startup — see **Operator impact**.

- Read-only diagnostics no longer migrate the data directory as a side effect.
  `halro ledger verify`, `halro audit verify` and `halro audit verify-anchor`
  now refuse a directory written by an older release and say what to run
  instead, rather than opening it for writing, migrating the schema, and then
  reporting a result. The migration is one-way, so a command an operator runs
  *before* deciding to upgrade must not perform it. `halro start`, `halro backup
  create`, `halro admin *` and `halro key *` still migrate: they are commands
  that already intend to write.

- Offline `usage compact`, `verify`, `prune` and `rebuild-summary` now unlock
  the Ledger key and authenticate epoch-4 frames across the active WAL and all
  sealed generations, including compressed history. They check the resulting
  chain against the trusted checkpoint before exporting, pruning or replacing
  derivatives. Missing or wrong keys, tampering, checkpoint rollback and a
  partial tail are refused without changing the Ledger or existing derivatives.
  Legacy epoch-1–3 frames retain their checksum-only compatibility.

### Operator impact

- **Storage schema 33 → 35 upgrades in place on the first start; no
  re-initialisation.** Verified by starting this release against a data directory
  a real v0.5.0 binary created. The Ledger WAL, balances and the audit chain are
  untouched. Migration 34 records a generation on the existing Ledger chain
  checkpoint; migration 35 creates the checkpoint-segment bucket and **deletes
  the stored usage checkpoint, the rollup state and the daily rollup rows** —
  rebuildable derivatives, rebuilt from the Ledger on that same start.

  `halro doctor` does not migrate, so run against that directory *before* the
  first start it reports `metadata: fail — metadata schema version 33 does not
  match required version 35`, `healthy: false`, and seven metadata-dependent
  checks disappear from its output. That means "not upgraded yet", not "damaged".

- **The upgrade has an order, and it is not the obvious one.** Take the backup
  **with the old binary, before you swap it**:

  1. stop the instance;
  2. with the **v0.5.0** binary: `halro backup create`, `halro ledger verify`,
     `halro usage verify`;
  3. swap the binary and run `halro start`.

  Offline usage commands now require the master key (or access to the configured
  primary KMS slot) and current metadata schema for authentication. Use the old
  binary for pre-upgrade checks. The new usage commands refuse an older schema
  instead of migrating it, including `rebuild-summary`; take the backup first,
  then use `halro start` to perform the upgrade. A partial WAL tail must also be
  recovered by startup before offline usage commands can proceed.

  After the swap, `halro backup create`, `halro admin *` and `halro key *` open
  the metadata store for writing and therefore migrate it to schema 35 as a side
  effect, after which the v0.5.0 binary refuses the directory with
  `metadata schema version 35 is newer than this build supports (33)`. The data
  is intact and the refusal is clean, but the rollback path is gone.

  This release narrows that trap: `halro ledger verify`, `halro audit verify`
  and `halro audit verify-anchor` now refuse an older directory instead of
  migrating it, so the three commands most likely to be run *before* deciding to
  upgrade no longer close the door. `halro doctor` never migrated and still
  does not.

- **The first start after the upgrade replays the whole Ledger, twice.** The
  usage checkpoint is discarded by migration 35, so both the accounting state and
  the console aggregate are rebuilt from sequence zero rather than from a
  watermark. Reference figure from `docs/verification/crash-recovery-matrix.md`:
  a 10 GiB WAL replays in 68.578 s per pass on the reference machine. Plan a
  maintenance window for a long-lived instance.

  For the first usage-maintenance interval (`usage.parquet_interval`, default 1
  hour) the console aggregate holds **every attempt in the instance's history**,
  not `console_window_days` — window trimming does not begin until one successful
  export has run. Budget roughly 1 KB per historical attempt for that first hour;
  the steady state afterwards is the window, and is smaller than v0.5.0's, which
  had no window at all.

- **Provider objects written before sealing are deleted on the first start,
  together with their records.** Objects under `data/provider-objects` used to be
  stored in plaintext; they are now sealed under the master key and bound to
  (resource id, project id). Any object the current key cannot read is reclaimed
  at startup and its record removed — the log says so, counting them
  (`reclaimed provider objects written before sealing`). This affects Files and
  Batches content stored by v0.5.0 and earlier. If those objects matter, retrieve
  them before upgrading.

- **Captured failure payloads written before this release are unreadable.** The
  capture file name now carries the project as well as the request, because the
  project is what opens the envelope and it used to be looked up in the console's
  usage window — so a capture whose retention outlived that window sat on disk,
  inside its promised life, and could not be opened. Files written under the old
  name are not read and are removed by the ordinary retention sweep. This only
  affects an instance that had `gateway.failure_capture` switched on, which is
  off by default.

- **A configuration that sets `usage.retention_days` between 1 and 6 will not
  start.** The floor moved to 7. Change it before swapping the binary. Everything
  else new — `usage.console_window_days`, `ledger.seal.*`,
  `gateway.failure_capture.*`, `logging.error_file.*` — defaults to a safe value
  and a v0.5.0 `config.yaml` is otherwise accepted unchanged, with
  `failure_capture` and `ledger.seal` off.

- **Rolling back to v0.5.0 also means editing the configuration.** The old binary
  rejects unknown keys one by one, so `gateway.failure_capture` and
  `logging.error_file` have to be removed from `config.yaml` as well as restoring
  the data directory from the backup taken in step 2 above.

- **One existing deployment shape becomes uneditable while enabled.** On a
  route-partitioned Profile (Bedrock Mantle), a Deployment whose model the
  catalogue places on a sibling Profile is now refused on save with
  `model_not_served_by_profile`, and both its connection test and the background
  probe report the reason instead of passing. Startup is unaffected and stored
  traffic is not refused retroactively. To fix one: disable it (a disabled
  deployment is not checked), create a replacement on the Profile the error
  names, repoint the Route, then delete the old one — a Deployment's target
  identity is immutable, so the Profile cannot be edited in place.

## [0.5.0] - 2026-09-01

### Added

- **MiniMax is served, across all three of its wire shapes.** One host and one
  bearer key sit behind three protocols — Anthropic Messages at
  `/anthropic/v1/messages`, OpenAI Chat Completions at `/v1/chat/completions`,
  and OpenAI Responses at `/v1/responses` — so they are registered the way
  Bedrock Mantle is: one access surface, one credential scheme, three profiles in
  one connection group, with the route fixed by the profile rather than inferred
  from a request. The endpoint prefill is the international host
  `https://api.minimax.io`; mainland accounts serve the same paths, headers and
  bodies at `https://api.minimaxi.com`, which is a base URL you edit rather than a
  second profile. Keys are not interchangeable between the two.

  MiniMax documents its unsupported parameters as *ignored* rather than refused,
  so a member sent there returns 200 having done nothing. The expensive one is
  `reasoning_effort`, which MiniMax does not read — its switch is `thinking` — so
  a request asking a model *not* to think would have thought, and billed, in
  silence. The request renderer translates it instead of forwarding it.

  The model list comes from the account, not from a list compiled into the
  binary: MiniMax answers `GET /v1/models` on the same host with the same key, so
  the connection offers a Refresh control that reaches the upstream. The built-in
  catalogue supplies capability evidence for the eight documented identifiers,
  which is a separate question from who exists.

  MiniMax is Beta. It does not gate a release, and two things are recorded as
  **not measured**: the Responses profile, and the mainland host.

- **Usage summary by day, month and year.** The console could answer "is the
  gateway healthy now" and "what happened on this one call", but not "what did
  this month cost" — there was no aggregated read path in the backend at all.
  There is one now: a per-accounting-day rollup written in the same transaction
  as the usage checkpoint, and `GET /admin/api/v1/usage/summary` over it, with
  granularity, grouping, sorting and one-dimension filtering.

  The rollup is a derivative, never a second ledger. It stores marginal
  aggregates with no cross terms, so grouping and filtering are mutually
  exclusive rather than answering a question no stored row can answer. Each
  accounting day bounds how many distinct values it keeps per dimension and folds
  the rest into one `__other__` row, chosen by ledger order so that a day written
  in a hundred increments admits the same values as the same day rebuilt in one
  pass. Latency is stored as a histogram, and the response says so: a percentile
  read off it is the bucket's upper bound, not an exact figure.

- **The usage list says which deployment served each attempt.** The model column
  renders the alias, and the alias is identical on every attempt of a fallback
  chain — so two targets of one alias on the same upstream model, the safest way
  to configure redundancy, were indistinguishable, and a fallback could not be
  verified from the console at all. A deployment column now carries the name with
  the ID beneath it, and the ID alone once the deployment is gone: history
  outlives the resource it names, and the ID is what the ledger and the usage
  partitions carry.

### Changed

- **Two enabled routes on one alias may no longer point at the same
  deployment.** They read as a fallback pair while being one failure domain — one
  credential, one endpoint, one upstream quota, and a circuit breaker keyed on
  the route ID that therefore does not merge them. A disabled duplicate is still
  savable, because that is a maintenance state; enabling it later runs the same
  check.

- **The route list says what the gateway is actually routing on.** `enabled` is
  what you asked for, not what the registry did. A route the registry withheld
  read as Enabled while it served nothing and only the log knew. The read paths
  now carry a read-only `withheld` field naming the kind — reference or
  capability drift — and the reason class. The list is also grouped by public
  model alias, so the routes that compete for one alias are read together.

- **The accounting day a usage figure belongs to is the day the request was
  admitted on**, taken from the period stamped at admission rather than
  re-derived from a completion timestamp. A request admitted at 23:59 and settled
  at 00:02 is charged to the day it was admitted on, and the summary, the
  dashboard and the ledger now agree about which day that is.

### Fixed

- **The Bedrock Workspaces header was misspelled, and a project-scoped
  connection was billed to the account default in silence.** AWS documents the
  header as `anthropic-workspace-id`; Halro sent `anthropic-workspace`, which no
  service reads, and deleted the documented name in the belief that it belonged
  to Claude Platform on AWS. Both halves were wrong: the two products spell the
  header identically and are separated by host and identifier prefix. The
  superseded spelling stays on the scrub list so a stale value cannot ride along.

- **A MiniMax stream no longer fails at the end of a complete generation.**
  MiniMax ends a stream with a `finish_reason` chunk, then a usage chunk, then
  closes — it never sends the `[DONE]` sentinel. For every other OpenAI-family
  upstream that is what a truncated generation looks like, and the check is what
  stops a partial response settling as a complete one, so the exemption is scoped
  to this provider and still requires a `finish_reason` first. Before the fix a
  streaming caller paid for a generation the upstream ran and received
  `malformed_response`.

- **`halro backup create` no longer refuses a data directory written by the
  previous release.** The usage checkpoint payload carries its own structure
  version and this release moved it, so the first backup after swapping the
  binary met a perfectly valid envelope around a payload it could not read — and
  called it corruption. Because opening the directory had already migrated the
  metadata schema past what the previous release will open, neither binary could
  then produce a backup. An unreadable checkpoint is a position the archive
  cannot name, not a reason to refuse the archive; it is recorded as no
  checkpoint position, and the restored copy rebuilds from the Ledger exactly as
  the source directory would.

- **Chinese console copy an operator actually reads.** Half-width punctuation
  after a label rendered as `时区:Asia/Shanghai` with nothing separating the two;
  the full-width punctuation guard now covers `:`, `?` and `!` as well as `,`
  and `;`. "Provider" had three Chinese renderings and "Deployment" two, so one
  object was named differently on two cards a scroll apart — a guard now pins one
  word per term, exempting strings about Azure, whose product term really is
  "Deployment".

- **The provider row gives its name the space it needs.** The name column
  truncated at `AWS Default Completio…` while the capabilities column held space
  it never used.

### Operator impact

- **Storage schema 33 upgrades in place on the first start; no
  re-initialisation.** Verified by starting this release against a data directory
  a v0.4.0 binary created, with real accounting events in its WAL. The usage
  checkpoint and the daily rollup are both rebuilt from the Ledger on that first
  start — the log says so, naming the reason:

  ```
  usage derivatives rebuilt from the ledger
    reason="usage checkpoint rejected: usage checkpoint version 7 is not supported"
  ```

  The rebuilt figures were compared row by row against a full offline rebuild and
  are identical. As in earlier releases, `halro doctor` does not migrate: run
  against that directory before the first start it reports `metadata: fail —
  metadata schema version 32 does not match required version 33`, which means
  "not started yet", not "damaged".

- **The upgrade has an order, and it is not the obvious one.** Take the backup
  **with the old binary, before you swap it**. After the swap, the first thing you
  run against the data directory must be `halro start`. Both `halro backup
  create` and `halro ledger verify` open the metadata store for writing and
  therefore migrate it to schema 33 as a side effect — after which the v0.4.0
  binary refuses the directory with `metadata schema version 33 is newer than
  this build supports (32)`. That refusal is clean and the data is intact, but
  the rollback path is gone.

- **Downgrade is not supported.** Once this release has opened a data directory,
  the v0.4.0 binary refuses it. Restoring a backup taken with the old binary is
  the only way back.

- **The first start after the upgrade replays the whole WAL**, because the
  checkpoint it would have resumed from is from the previous release. Startup
  time and peak memory for that one start grow with the length of the WAL.

- **Enter a cache-read price for MiniMax connections.** MiniMax reports a
  cache-read tier; without a price for it those tokens settle at the input rate,
  which is more than they cost.

## [0.4.0] - 2026-08-28

### Changed

- **The deployment list is a card grid, and a greyed capability says which dead
  end it is in.** One sentence used to cover every reason a capability was not
  established; there are eight, and they need different answers — the interface
  cannot carry it, the connection has not enabled it, the upstream refused it,
  the upstream answered without proving it, the upstream was unreachable, the
  credential was not authorised, the plan never reached it, or the call budget
  ran out first. The reason was already in the response and the page threw it
  away. Each card now carries the upstream status and identifier beside it,
  modality marks for what goes in and what comes out, and one verdict line
  ranked by how soon the deployment stops taking traffic, with the rest folded
  into a `+N` that opens the drawer rather than dropped.

  The "needs attention" filter reads that same ranking, so the list and the card
  answer the same question. It previously matched a deployment that had merely
  never been tested and missed drift, a failing probe and quarantined pricing —
  the three conditions that actually stop traffic.

- **A deployment the active probe has taken out of routing no longer reads as
  healthy.** Enabled, tested and priced all stayed as they were while no traffic
  arrived, because the console was showing the manual connection test — an
  operator-triggered result that can be days old. The probe verdict is now its
  own field with three states, so a restart or a probe that has not come round
  yet cannot take traffic away, and a failure carries its classified reason and
  the age of the observation.

- **Re-authentication is asked once per sitting, not once per action.** Deleting
  a Route, replacing a Provider credential, or editing a protection down to
  nothing still requires the account password (and a TOTP code where the account
  has an authenticator) — a stolen session alone must not be able to do those.
  What changed is that one proof now counts for
  `admin.reauth_elevation_window` (default 10m) instead of for exactly one
  request, so clearing out six Routes costs one prompt rather than six. The
  window is bound to the single session that proved itself, ends when that
  session signs out or its password changes, and `0s` restores the
  ask-every-time behaviour.

  Two things stay outside it, deliberately: the admin-account endpoints
  (changing a password, removing an authenticator, disabling MFA, creating or
  deleting an administrator) and minting a Gateway Key. Those are how a stolen
  session would turn itself into standing access, so they are asked every time.

  **Config change:** the key that used to be
  `admin.model_capability_detection.elevation_window` is now
  `admin.reauth_elevation_window` and governs every step-up, capability
  detection included. Config decoding is strict, so an instance still carrying
  the old key **refuses to start** — `field elevation_window not found in type
  config.ModelCapabilityDetection`, naming the line. Move the value up to
  `admin:` before upgrading.

  In the console the credential fields no longer appear until the server asks
  for them: the confirmation still states the consequence, and the fields open
  only when the window has closed.

- **`json_mode` became two capabilities: `json_object` and `structured_outputs`.**
  One switch could not describe any provider honestly — Anthropic enforces a
  schema and has no schema-less mode, DeepSeek has the schema-less mode and no
  schema, and on OpenAI the split is per model. A deployment that ticked
  `json_mode` on the strength of the half it had was routed the other half and
  refused upstream, after the budget reservation.

  **Upgrading turns both halves off for every existing deployment, and nothing
  says so at the time.** The old bit cannot say which half a target actually
  had, and off refuses a request where on forwards a doomed one — so migration
  32 clears both, marks the evidence unsupported, and empties the detection
  buckets. Until you re-tick the capabilities a deployment really has, **every
  request carrying `response_format: json_object` or `json_schema` is refused
  with 400 `unsupported_feature`.** Plan for that window.

  What you will and will not see: the startup log does not mention the
  migration; `halro doctor` reports `capability_drift` as "catalog capabilities
  available for review", and only for models the built-in catalogue covers — a
  self-declared model gets no signal at all. Re-running capability detection
  restores verified evidence at the cost of billable upstream probes.

- **The unary generation path is entered with a semantic request.** Every facade
  decodes its own wire form and calls one hot path; Responses no longer writes
  itself as a Chat Completions request first. Redaction and the token estimate
  moved onto the semantic request with it, so one traversal covers every
  endpoint.

- **An answer that cannot be delivered is no longer recorded as a success.**
  Rendering the provider's answer into the caller's wire form, and validating
  what redaction did to it, now happen before the request is finalized rather
  than after. Previously a request whose answer could not be rendered — or whose
  redaction policy rewrote it into something invalid — was settled and finalized
  as a success while the caller received a 502. The upstream call really
  happened and is still charged for; what changed is that the record and the
  answer now agree, and a policy that breaks its own output is reported as
  `redaction_policy_error` naming the policy, rather than as a provider error.

- **A replacement template may no longer name a capture group its pattern does
  not have.** `$1` on a rule with no capture groups expands to nothing, which
  deleted what it matched instead of masking it. Templates whose references are
  valid — including a bare `$1` that keeps only the captured part — are
  unchanged.

### Added

- **The builtin catalogue covers 49 of the 50 Bedrock Mantle models an account
  lists**, up from one. Every other deployment resolved as "not covered" and its
  operator had to declare capabilities by hand, which is a widening, a
  revalidation and a route out of service to turn one capability on. Each model
  appears under the chat profile for its own route — `openai.gpt-oss-*` answer on
  `/v1` while `openai.gpt-5.x` answer on `/openai/v1` — and Responses is recorded
  per model rather than inherited. Capabilities stop at what the matrix run
  established; tools, JSON mode, vision, developer role and reasoning are left to
  detection rather than claimed. `zai.glm-4.6` is left uncovered on purpose: it
  publishes no context window, and a window is the one number an entry cannot
  leave to the upstream.

- **`openai.responses.v1`, a profile that addresses `/v1/responses` directly.**
  It carries OpenAI's provider-executed `web_search`, which is off by default
  and gated on the `provider_executed_tools` capability, because running it
  means the upstream originates network calls that never pass through Halro's
  own egress controls. `code_interpreter` and `file_search` are refused: they
  are provider-side state a single-process gateway has nowhere to hold. Searches
  come back as `web_search_call` items and `url_citation` annotations, and a
  profile that cannot carry either refuses the result rather than returning an
  answer with its sources removed.

- **A `json_schema` detection probe**, which sends a strict schema and checks the
  answer against it — a model told to return JSON returns parseable JSON whether
  or not it can enforce a schema. The probe budget went from 8 to 9 so no
  capability stopped being verified as a side effect.

### Fixed

- **Capability detection probes the surface the profile actually calls.**
  Detection spoke Chat and reached every adapter through the legacy bridge, so a
  detection on `openai.responses.v1` measured six capabilities against
  `/v1/chat/completions` and stored them as verified evidence for a surface the
  profile never calls. A key whose permissions covered only one of the two then
  passed detection green and failed the first real request, after the budget was
  reserved.

- **A model the catalogue already covers keeps its token limits when verified.**
  Verification previously recommended a context and output bound of zero.

- **Identification probes get the whole budget they can use.** When several
  interfaces are candidates, the pass that decides which one a model answers on
  runs only the probes that depend on nothing — but it divided the remaining
  time by the length of the whole plan, leaving each root probe a ninth of the
  budget on a nine-probe plan. A model that needs longer than that slice was
  reported as a timeout, and the console showed it as "temporarily unavailable".

- **Redaction covers the provider's own tool call and the sources beside it.**
  The search query the model wrote, and every citation URL and title the upstream
  returned, previously reached the caller with neither the Project policy nor the
  mandatory baseline having run, while every other string in the same message was
  rewritten — so the same secret could come back masked in the answer and verbatim
  in `action.query`. Citation offsets now collapse to zero length when the text
  they point into changed, rather than reporting a span that covers different
  words. `detail` on an image part and `status` on a provider tool call are
  covered by the mandatory baseline for the same reason.

- **A capability probe the upstream refused is answerable.** The verdict was read
  off the whole provider code while the adapters join the refused parameter onto
  it, so the branch that records a definite "unsupported" was unreachable on
  OpenAI, on OpenAI-compatible endpoints and on both Bedrock Mantle routes — every
  refusal came back as "could not tell", and nothing recorded why. The comparison
  now reads the code half, the Bedrock Mantle adapter populates the code and the
  parameter it had been dropping, and the stored probe result records the upstream
  status and identifier. "The upstream refused and Halro could not parse the
  refusal" and "the upstream answered and the answer proved nothing" are now
  separate outcomes; only the first is worth asking again.

- **Reasoning can be verified.** The probe sent effort `minimal`, which is a rung
  on OpenAI's ladder and on no other, so Anthropic and DeepSeek refused it while
  the request was still being rendered — every run spent a call from the budget to
  learn nothing. The depth now comes off each wire format's own ladder, and the
  probe takes the cheapest rung above `none`, because it is asking whether
  reasoning happens rather than paying to find out how deep it goes. Anthropic is
  deliberately not asked: its answer is a signed thinking block the portable Chat
  mapping refuses by design, so a valid depth would only move the failure from the
  request to the response, still after paying for it.

- **A capability deferred by the probe budget is recorded instead of lost.** It
  was written into the in-memory detection and then overwritten by the probe
  loop's first re-read, and finalization filled the missing name back in as
  `risk_policy` — the one kind the console filters out, because a policy decision
  is not something an operator can act on. A budget ceiling is: raise it, or
  declare the capability by hand. On every OpenAI and Azure detection, where nine
  probeable capabilities meet a ceiling of eight, the capability that disappeared
  was reasoning.

- **Bedrock Mantle connection tests and model lists no longer answer 404.**
  Discovery addressed the route the operations use, on the assumption that a
  route-scoped catalogue existed there; measured against a real account it does
  not. The catalogue is account-wide and inference is route-scoped, so a profile
  pinned to `/openai/v1` enumerates models that route refuses. Nothing is silent
  about it — the upstream refuses a wrongly routed model by name — but a
  connection test that passes proves the model exists on the account, not that
  this route serves it. Bedrock Mantle Responses can enumerate models at all now,
  and deliberately claims no capabilities from that listing, which carries an
  identifier and an owner and nothing a capability could be read off.

- **A 404 is no longer reported as a bad gateway.** An OpenAI-shaped refusal whose
  body could not be parsed borrowed `http.StatusText(502)` as its sentence, so a
  probe against a path the upstream does not serve logged `provider error (404):
  Bad Gateway` once per interval, sending an operator to look for a gateway that
  was never involved. A body that is not an error envelope and an envelope with an
  empty message are now separate messages, because an operator chases them in
  different places.

- **An Anthropic overload is read from the status line, not the body.** The
  renderer also accepted `error.code == "overloaded_error"`, which let a string an
  upstream wrote into a body choose the status Halro returns — and a Bedrock
  Mantle Responses stream error event fills that field straight from the event, so
  an event naming itself `overloaded_error` rewrote a 502 into a 529 no upstream
  ever sent. 529 is the status SDKs read as "back off and retry", so the upstream
  was choosing the client's retry behaviour.

- **An unclassified provider failure is logged by Go type rather than by its
  text.** Both the gateway's attempt log and the periodic deployment probe treated
  an absent upstream status as "Halro wrote this" and logged the sentence on that
  inference. Anything arriving as a plain error never went through the
  classification that decides what may be said about it, so it is either Halro's
  own or an adapter holding a response body — and the probe loop runs unattended
  on every enabled deployment, so an upstream that echoed a key back inside its
  refusal had it written to disk once per probe interval for as long as the
  process ran. The operator who runs a manual test still reads the sentence in the
  reply, which lives for one request rather than on disk.

- **An upstream refusal code is bounded where it is born.** The code an upstream
  chooses reaches a log attribute, a durable probe result and a console cell, and
  neither adapter that builds one bounded it, so an upstream answering with a wall
  of text — or with the credential it had just rejected — wrote it to all three.
  Both adapters narrow through the shared helper now, and an indexed parameter
  path like `messages[0].content` survives instead of taking the code half down
  with it.

- **A deleted deployment's probe result is dropped.** Nothing removed one, so a
  deleted deployment kept its last verdict for the life of the process and the
  metrics exporter went on emitting `halro_deployment_up` for an ID that no longer
  exists — a label set that only ever grows.

- **Opening the create-deployment form no longer spends the Provider
  credential.** The catalogue read answers from cache or not at all; that endpoint
  checks a session and not a role, so a read-only administrator opening the form
  was buying an upstream call per binding. Resolution, which is a mutation behind
  the administrator role, does dial on a cache miss — it had been sharing the
  read's flag and dialling nothing, so typing a real model the seeded catalogue
  does not carry came back `unknown` with no variants and a suggestion to declare
  by hand or pay for a detection run.

- **A model the catalogue lists under an interface this connection has not bound
  is named as such**, instead of resolving to `unknown` — whose two remedies,
  declaring by hand or spending a billable detection call, neither answer it, and
  detection cannot, because a route refusal is not an unsupported parameter.

- **Three deployment listings stopped at the first fifty records** while
  presenting themselves as complete, so the route counts behind two disabled
  buttons and a total the page prints all described a page rather than the set.

- **The browser's own form history no longer covers the console's suggestions.**
  Typing a model id dropped a menu of every value ever submitted from that field
  on top of the console's model picker. Credential fields keep their explicit
  autocomplete values — those are how a password manager recognises a login, not
  form history.

- **Two colour pairs that failed WCAG AA are fixed** — tertiary text at 4.46:1 on
  a card and a strong border at 2.42:1. The contrast check could not see either,
  because the surface a card is painted on was missing from the list of surfaces
  it checks.

### Operator impact

- **`config.yaml` must be edited, whether or not you ever tuned this.** Unknown
  YAML fields are refused, and a `config.yaml` written by v0.3.0 carries
  `admin.model_capability_detection.elevation_window` because the generated
  template includes it — so an unedited file stops the process at load with
  `field elevation_window not found in type config.ModelCapabilityDetection`,
  naming the line. Delete that line and add the key one level up:

  ```yaml
  admin:
    reauth_elevation_window: 10m
  ```

  It now governs every step-up, not only capability detection; `0s` keeps the
  per-action prompt.

- **`json_object` and `structured_outputs` are off on every existing
  deployment.** Migration 32 cannot say which half of the old `json_mode` bit a
  target actually had, and off refuses a request where on forwards a doomed one,
  so it clears both, marks the evidence unsupported and empties the detection
  buckets. Until you re-tick what a deployment really has, **every request
  carrying `response_format: json_object` or `json_schema` is refused with 400
  `unsupported_feature`.** Re-running capability detection restores verified
  evidence at the cost of billable upstream probes.

- **Storage schema 32 upgrades in place on the first start; no
  re-initialisation.** Verified by starting this release against a data directory
  a v0.3.0 binary created. As in 0.3.0, `halro doctor` does not migrate — run
  against that directory before the first start it reports `metadata: fail —
  metadata schema version 31 does not match required version 32`, which is the
  strict check working rather than damage. Start once; `doctor` then reports
  `bbolt schema v32`.

- **Stored capability-detection results from v0.3.0 are not reused.** The
  detector contract went from `capability-detector-v1` to `-v5` across this
  release — the classifier that reads a joined provider code, what the reasoning
  probe asks and where, classifying a refusal by the normalized kind every
  adapter reports rather than by an OpenAI-shaped code, and the `json_mode`
  split. Each of those makes an older result an answer to a question no longer
  asked, so it is refused rather than carried forward as though something had
  measured it. Deployments keep their evidence; the next detection re-probes.

- **A Bedrock Mantle deployment whose model the seeded catalogue now covers no
  longer needs hand-declared capabilities.** Existing hand declarations are left
  alone — nothing rewrites an operator's own claim — but a new deployment on one
  of the 49 covered identifiers resolves from the catalogue.

## [0.3.0] - 2026-08-24

### Added

- **TLS material is replaced on `SIGHUP` rather than on restart.** The signal
  reloads a closed list: the certificates and their keys, the Metrics
  certificate together with its client CA, `logging.level`, and the log file
  handle. Everything else still needs a restart, because a reload replaces
  material and never semantics — who is trusted as a proxy, which origin the
  console is, and where the data directory lives are not things that should
  change without one. Items apply independently and a failure keeps that item's
  previous value, so a bad replacement certificate leaves the old one serving
  instead of taking the instance down. In-flight connections are not
  interrupted. `SIGHUP` is never delivered on Windows; that platform still
  restarts to change a certificate.

- **Several certificates, selected by the name the client asks for.** Gateway
  and Admin can use different hostnames without one certificate having to cover
  both. Connections that arrive without SNI are answered by the first entry, and
  a name nothing declares is answered by it too, so the client's own name check
  reports which name was missing rather than an opaque handshake failure. Two
  entries claiming one name are refused at load.

- **The log file follows the rotate-then-signal convention.** `logrotate` renames
  the file and sends `SIGHUP`; Halro reopens the path. `logging.level` can be
  changed the same way, and every change is recorded in the log at a severity
  both the old and the new setting admit.

- **New observability for all of the above.**
  `halro_tls_certificate_expiry_seconds`, `halro_reload_total`, and
  `halro_reload_last_success_timestamp_seconds`, plus alert rules for a
  certificate expiring within 30 days, one that has expired, and a failing
  reload. `halro doctor` gains `tls_certificates` and `metrics_tls_certificate`,
  which run before the data lock is taken and therefore answer while the
  instance is serving. `/admin/api/v1/system/config` renders the values actually
  in force rather than re-reading the file, and reports per item when each was
  last applied.

- **Each Bedrock Mantle route is its own Provider Profile.** Mantle serves `/v1`,
  `/openai/v1` and `/anthropic/v1` from one origin, and the first two speak the
  same OpenAI wire shape over disjoint model sets — so the wire shape cannot
  select between them and a request sent to the wrong one is refused upstream.
  Measured across the 50 models the region serves, 38 answer on `/v1` and 11 on
  `/openai/v1`, and the split does not follow the model identifier. The route is
  therefore fixed by the profile, and the console names the route rather than
  the wire shape when you pick one. A profile can now fix its operation path
  prefix; it is empty for every other provider, which keeps their URLs exactly
  as they were.

- **Fetching an image is a capability.** A Deployment states whether its
  interface may retrieve an image the request names by address, the Gateway
  refuses by that capability instead of failing downstream, and the developer
  workbench can send an image — a remote URL or a local file turned into a data
  URL in the page — without hand-writing the multimodal body. The request
  summary shows the body size against the instance limit, so an oversized image
  is refused before it costs a round trip.

- **Capability detection asks for step-up once per sitting.** A password and a
  TOTP code were required on every run, which an operator configuring six
  Deployments typed six times during first-time setup. One proof now covers
  `admin.model_capability_detection.elevation_window` (default 10m). The guard
  is unchanged in what it protects: the grant is bound to the session and its
  generation, never to the account, so a second session inherits nothing and
  changing a password invalidates it. An explicit `0s` asks every time.

- **`halro_route_capability_refusals_total`.** A route that cannot serve what was
  asked was counted nowhere, and it is the one refusal that reports a
  configuration answer rather than a pressure reading: the route is up, the key
  is good, and no deployment behind the public model declares what the request
  named. It now appears in the dashboard's rejection composition alongside every
  other policy outcome.

### Changed

- **`tls.cert_file` and `tls.key_file` are replaced by a `tls.certificates`
  list.** The old keys are removed rather than deprecated.

- **`gateway.stream_idle_timeout` is removed.** It was declared, defaulted,
  validated as positive, and documented as the inactivity period after which a
  streaming response is terminated — and nothing read it. No such timeout was
  ever enforced. What does bound a stream is `gateway.downstream_write_timeout`,
  re-armed on every emitted event, so a client that stops reading is cut off,
  and `gateway.stream_max_duration` with `gateway.route_total_timeout` for the
  stream and the request as wholes. An upstream that sends headers and then goes
  quiet is bounded only by those totals — it was never bounded by the removed
  key either. A setting that quietly does nothing is worse than an absent one,
  so it is gone rather than kept with a note.

- **A post-dispatch 5xx from OpenAI or Anthropic is ambiguous.** 500, 502 and 504
  were retryable and non-ambiguous, so the attempt was refunded in full *and*
  re-sent to the same and fallback targets while the origin may still have been
  generating — duplicating a completion the operator pays for while the ledger
  recorded nothing for each try. They are now neither retried nor settled as
  free, which is what the correctness contract says a dispatched request with no
  authoritative result is, and what the Bedrock and Gemini profiles already did.
  503 and Anthropic's 529 are unchanged: both are stated refusals to take the
  request on, so a fallback can serve them and the attempt owes nothing.

- **Outbound redaction refusing a native response answers 422.** Native
  `/v1/messages` and `count_tokens` returned a generic 502 `provider_error` for a
  policy decision, which read as a provider outage and invited retries of a
  request that must not be retried. They now return 422
  `sensitive_output_detected`, as the portable and native streaming paths already
  did.

### Fixed

- **An interrupted Replay could make the next Append overwrite durable ledger
  frames.** `writeBatch` trusted the OS file cursor to sit at the committed tail,
  but a Replay whose visit callback returns early — exactly what usage catch-up
  produces when its budget runs out — leaves the cursor mid-file. The next batch
  was written inside already-durable frames, with the write and the fsync both
  reporting success; the damage surfaced only at the next restart, when the chain
  scan refused the file. The writer now seeks to the offset the log itself
  tracks. Live-reproduced, and fixed before this release.

- **A revoked Gateway Key could be resurrected by a concurrent snapshot
  refresh.** Two refreshes run in production — the background activation-recovery
  loop and every admin key mutation — and the result was installed with a bare
  atomic store, so a read that started before a revocation committed and finished
  after it could land last. The operator watched the revocation succeed and the
  key kept authenticating. Refreshes are now serialized from the store read
  through the install; authentication itself stays lock-free.

- **Seven settlement and redaction defects found by a pre-release audit.** A
  served native Messages response refused by outbound redaction settled at zero
  and released its reservation, so a caller whose prompts elicit matching output
  could spend the operator's upstream budget with none of it reaching the ledger.
  An aborted tool-call stream settled at one output token, because the delivered
  byte count saw only assistant text and not tool arguments or reasoning. The
  Phase 2 endpoints — Moderations, Images, Speech, Transcription, Rerank —
  committed the full estimate whatever the provider returned, billing a refused
  dial like a served request. A JSON-escaped secret in streamed tool arguments
  passed every mandatory pattern and was reconstituted by the client's decoder,
  while the same response was redacted when requested non-streaming. Stream
  redaction delivered the tail of a message ahead of its head whenever the
  terminal chunk also carried text. And a price version with a fixed request fee
  made every deterministic failure unsettleable, stranding the reservation until
  a restart that then charged the full prepared estimate.

- **A definitively unsent stream no longer pays the fixed request fee.** A
  streaming attempt that failed before any byte reached the provider settled with
  zero tokens but still fell through to the fixed per-request fee, overcharging
  on every connect failure.

- **A fatal pre-provider error keeps its own status on the native path.** A Token
  Guard block or an accounting failure was re-mapped into a generic 502
  `provider_error`, so clients retried requests that must not be retried and
  operators debugged a provider that was never unhealthy.

- **`count_tokens` runs on a priced deployment.** It prepares no tokens, which
  derived a zero reservation the ledger refuses for a metered lease, and a zero
  settlement the frozen snapshot refuses under a fixed request fee — a 503 before
  the provider on the first shape and a stranded lease on the second.

- **A capability probe gets the whole remaining budget.** The per-probe timeout
  divided what was left by every probe the plan listed, which gave the chat probe
  that all the others wait on the smallest share — a seventh of 90s on the Mantle
  plan. A frontier reasoning model cannot answer one completion in 12.9s, so a
  model that works was reported as a timeout on every capability.

- **The console says why a connection test or a capability detection failed**,
  not only that it did; the deployment form draws a capability the connection has
  not enabled yet, together with the step that unblocks it; and the workbench
  response panel says it is waiting rather than reporting an empty body. Admin
  pages are fetched when their path is opened rather than all eleven at load.

### Operator impact

- **`config.yaml` must be edited; the data directory is untouched.** Unknown
  YAML fields are refused, so an unedited file stops the process at load with
  `field cert_file not found in type config.TLS`. One list entry carrying the two
  paths reproduces the previous behaviour exactly:

  ```yaml
  tls:
    enabled: true
    certificates:
      - cert_file: /etc/halro/tls/fullchain.pem
        key_file: /etc/halro/tls/privkey.pem
  ```

- **Delete `gateway.stream_idle_timeout` from `config.yaml`** for the same
  reason — unknown fields are refused, so leaving it in stops the process.
  Nothing it claimed to do is lost, because it never did it, and no other
  setting needs adjusting to compensate.

- **Rotating the Metrics client CA takes two signals, in order.** Concatenate the
  old and new CA and `SIGHUP`; move each scraper to its new client certificate;
  reduce the file to the new CA and `SIGHUP` again. Doing the last step first
  refuses every scraper that has not moved yet.

- **Changing a certificate's *path* is still a restart.** `SIGHUP` reloads the
  bytes behind the configured paths, not the paths themselves, so adding an
  entry to `tls.certificates` needs one.

- **Storage schema 31 upgrades in place on the first start; no
  re-initialisation.** Verified by opening a data directory a v0.2.0 binary
  created. `halro doctor` does not migrate, though — run against a v0.2.0
  directory before that first start it reports `metadata: fail — metadata schema
  version 30 does not match required version 31`, which is the strict check
  doing its job rather than damage. Start once, then run `doctor`.

- **Fetching an image is off on every existing connection.** Migration 31 does
  not turn a new capability on for material it never verified. The Gateway names
  `fetched_image` in the refusal; enable it on the connection, then on the
  deployment.

- **Fallback no longer covers OpenAI or Anthropic 500, 502 and 504.** If your
  deployment relied on a standby target absorbing those, the traffic now fails to
  the caller instead, and the attempt is charged conservatively rather than
  refunded. 503 and 529 still fail over. This is the deliberate trade: retrying a
  request the upstream may already be billing duplicates the charge.

- **A price version with `fixed_request_usd` now charges it on `count_tokens`,**
  which is a request to the deployment like any other. Per-token prices still
  charge nothing for that endpoint.

## [0.2.0] - 2026-08-19

### Added

- A price version can bill by time of day. It carries an optional schedule of
  disjoint daily windows in the provider's own IANA zone; its four rate terms
  become the rates outside every window, so a price with no schedule bills
  exactly as it did before. The rung is chosen at reservation and never
  re-read, so an attempt spanning a boundary settles against the snapshot its
  reservation pinned. `POST /prices/preview` takes an `at` instant and returns
  every rung priced. An unresolvable zone bills the per-term maximum across the
  rungs rather than refusing or guessing an hour, and `halro doctor` reports it
  as `pricing_schedule_zone`. See ADR 0023.

- The cached span of a prompt is priced at its own rate. Price versions,
  proposals and snapshots carry `cached_input_micros_per_million`, and cost is
  `(input - cached) x input_rate + cached x cached_rate + output x output_rate
  + fixed_request_cost`. An attempt with a cache tier is no longer marked
  estimated, because the number is now exact. See ADR 0022.

- A Bedrock deployment chooses its own region. Endpoint templates live in the
  profile table with a region placeholder instead of being hardcoded in the
  browser, so an operator outside `us-east-1` no longer retypes the URL for
  every Bedrock connection.

- The Admin API serves the provider capability matrix, including the
  connection-level capability sets and the full dependency graph, so a caller
  that is not this console can produce a connection this console can.

- Both time zone fields in the console — the provider zone on a price schedule
  and the accounting zone in instance settings — offer a searchable list of
  IANA names with each zone's current UTC offset. It is a suggestion list over
  a free text input, not a closed menu: the browser's database and the server's
  are not the same build, so a typed name the server accepts is warned about
  rather than blocked, and an engine that cannot enumerate degrades to the
  plain field this replaces.

- Container images are multi-architecture (`linux/amd64` and `linux/arm64`) and
  are published to `ghcr.io` by the release workflow, for both `halro` and
  `halro-deadman`. Release creation is idempotent, so a rerun on the same tag
  no longer fails.

### Changed

- A provider connection is created from one flat capability set. The `bindings`
  array is gone from the request and the server decides which profile serves
  each capability: to the anchor profile whenever it can serve it, otherwise to
  the one peer that can. Several peers and no anchor is refused by name rather
  than resolved by table order, and a capability no profile can serve is
  refused rather than dropped. Token limits stay per binding, because they
  belong to the profile — a request can only narrow a profile that already
  declares one.

- DeepSeek is served by its own adaptation instead of the OpenAI-compatible
  passthrough it shared. Its cache split arrives as `prompt_cache_hit_tokens`
  and `prompt_cache_miss_tokens`, so every hit used to decode as zero and
  settle at the miss rate — thirty times the published price for that span. The
  accepted field list is narrowed to what the upstream takes (no `n`, `seed`,
  `parallel_tool_calls`, top-level `reasoning_effort` or `response_format`
  schema mode; the end-user reference is `user_id`), so a caller no longer gets
  `200` for a request that never happened as written. Reasoning maps to
  `thinking.reasoning_effort`, and an unasked request sends
  `thinking.type=disabled` rather than inheriting the upstream default.

- `max_completion_tokens` is carried to DeepSeek as `max_tokens` when thinking
  is off, where the two bound the same tokens, and still refused when thinking
  is on or the request already carries `max_tokens`. Declaring the loss
  unconditionally had taken DeepSeek out of the candidate set for every
  `/v1/responses` request that budgeted its output.

- Gemini, Bedrock Converse, Mantle Responses and Mantle Anthropic now declare in
  the published endpoint manifests that they route a portable Messages request
  away when it carries `output_config.effort` or `.format`. The routing
  behaviour is unchanged; the manifest was silent about it.

- A request the caller abandoned mid-flight is classified as canceled rather
  than as a connection failure. A cancel is never retryable and is not an
  availability failure, so a client that hangs up early no longer penalises a
  healthy upstream's circuit breaker or reads as an upstream network problem.
  An attempt already sent stays ambiguous, so its conservative accounting is
  unchanged.

- A project's `allowed_models` list is validated for shape on write. Duplicate,
  empty and whitespace-padded entries are refused, and the list is bounded —
  the Gateway scans it on every request, so an Admin write should not be able to
  make every request arbitrarily more expensive.

- Selecting the price version in force no longer re-audits the whole timeline on
  every call. The audit is unchanged and none of its fail-closed behaviour is
  weakened; its result is held per deployment and dropped by all four write
  paths. A 60-version timeline costs 243 ns and no allocations where it cost
  386 µs and 1,895 allocations, and a failed audit is deliberately not cached.

- Round-robin candidate resolution takes a single read-locked pass instead of
  resolving twice and serialising behind the write lock. Eight candidates cost
  4.4 µs / 41 allocations where they cost 9.4 µs / 82. Rotation order is
  unchanged.

### Fixed

- The console's form action bar no longer squeezes its own buttons: a long
  explanation beside them used to crush a two-character cancel onto two lines,
  and the cancel button now carries a resting border rather than growing one
  only on hover.

- The time-of-day price form is laid out for the width it has. The schedule
  toggle renders as a checkbox rather than a 44px box spanning the row, each
  window is a card instead of a seven-column table that could only scroll
  sideways, the price modal takes the 900px the deployment form takes, and the
  missing-timezone error is reported on the field it names.

- A project's alias card counts the strategy of enabled routes only. One
  retired row carrying the other strategy blanked the label, beside a count
  that had already ignored that row.

### Operator impact

- **Storage schema 30 upgrades in place; no re-initialisation.** It backfills
  the new cached-input rate on existing price versions with their own input
  rate — which is what they were charging — rather than defaulting it to zero,
  which would retroactively make cached tokens free. Proposals are re-digested
  so the backfill does not invalidate them.

- **Time-of-day pricing needs no migration.** Both new fields are absent when
  unset, so existing price versions decode as round-the-clock and existing
  snapshots re-encode byte-identically, digest included.

- **Admin provider create and update no longer accept `bindings`.** Send the
  flat capability set and let the server split it. The token limit inputs are
  gone from the connection form; a model's own limits are declared on the
  deployment.

- **The DeepSeek profile's catalog models changed.** `deepseek-chat` and
  `deepseek-reasoner` no longer appear in DeepSeek's documentation and are
  replaced by `deepseek-v4-flash` and `deepseek-v4-pro`, not kept alongside
  them. A deployment still naming a retired model reads as not covered by the
  catalog and asks its operator to declare or re-detect its capabilities; no
  data-directory re-initialisation is involved. The two names remain in the
  generic OpenAI-compatible profile's list, which is a different profile.

- **Bedrock model discovery still needs the control-plane host allowed**, and a
  Bedrock deployment now carries its own region. Existing connections keep the
  endpoint they were saved with.

## [0.1.0] - 2026-08-16

### Added

- A deployment now records which capabilities an operator switched off, apart
  from the ones nothing ever established. The two used to be the same absence,
  and they call for opposite treatment: a capability that was declined is
  reported as declined and is not offered again after every catalog change,
  while one that was never established still is.

- A capability snapshot now carries the evidence its source established, capped
  at what that source is allowed to claim. Storage refuses a snapshot whose
  evidence exceeds its source or describes something the snapshot does not
  establish.

- The built-in model catalog now covers OpenAI and DeepSeek models by exact
  identifier, in addition to the four Bedrock profiles that pin their model.
  A covered model arrives with its operations pre-checked and its context and
  output limits filled in; a model not covered still requires an explicit
  operator declaration and gets nothing by default. Entries carry `declared`
  evidence — the catalog is reviewed claims, not measurements.

- Bedrock model discovery. The Converse profile reads the regional Bedrock
  control plane, and the four profiles that accept exactly one model answer from
  that pin without any call. This is what makes a catalog-covered model
  selectable in the console rather than only reachable by typing its identifier.

### Changed

- Giving one deployment several internal bindings is refused by name rather than
  incidentally, and the refusal says what to do instead: a deployment carries one
  model's own capabilities through one internal binding, and serving several
  capabilities under one public model is done with one deployment per binding and
  a route pointing at each. The design that proposed `operation_bindings` is
  withdrawn rather than deferred — composition already happens at the route
  layer, where the router selects a candidate per core operation.

- A model catalog entry claiming a capability its provider profile cannot carry
  is now refused at build time instead of being silently trimmed. A trimmed entry
  validated cleanly and left the console showing a model missing a capability
  somebody had written down, with nothing saying why.

- A deployment may now exceed what the catalog establishes for a model with an
  explicit `mode=operator_declared`, and is then recorded with the operator as
  the capability source rather than the catalog. Without the word, the catalog
  still stands. This exists because a catalog entry that under-claims would
  otherwise be a wall no operator knowledge could get past.

- Creating a deployment no longer asks which internal capability interface to
  use. The console asks for a provider, then a model, and the server resolves
  the interface from the model and the selected capabilities. The interface
  remains visible and overridable under advanced details, where it is the only
  way to locate the internal adapter when diagnosing a deployment.

- The capabilities offered when creating a deployment are now what the model
  catalog establishes for that model, not what the interface can carry. The
  interface ceiling still applies to a model the catalog does not cover, because
  there the operator is the one making the claim.

- The console's model list is now the aggregate across every enabled interface
  of a provider rather than one interface's list. The server already returned
  the aggregate; the console was filtering it back down to a single interface.

- A profile that accepts exactly one model is no longer a candidate for a
  different one. That pin used to be checked after the interface had been
  chosen, so automatic selection could settle on an interface the very next
  check rejected, and the refusal named a profile the operator never picked.

- A route now names a deployment and nothing else. The shape that carried a
  provider and model directly is removed: such a route reached an upstream
  without the deployment's versioned price, health probe, capability snapshot
  or concurrency limit behind it, and none of those can be inferred from it.

- The `legacy` capability evidence tier is removed. It meant "this came from a
  record written before capability evidence was durable metadata", which is not
  evidence, and keeping it beside `declared` and `verified` gave the design a
  third tier that asserted nothing.

- A Gateway Key no longer carries `last_used_at`. Nothing ever wrote it, so the
  field was absent from every response and the console showed every key as never
  used — an appearance indistinguishable from a key that genuinely had not been
  used. It is removed rather than implemented: recording it means a metadata
  write on the Gateway request path for a value nothing enforces, and the
  question it looked like it answered — what a key actually did — is answered by
  the audit trail and Usage data. No stored record ever contained it and it was
  never serialised, so nothing an API client could observe changes. The MFA
  authenticator's own `last_used_at` is a different field and is unaffected.

### Operator impact

- **Storage schemas 24 and 27 upgrade in place.** Schema 24 adds the durable
  model-capability detection buckets; schema 27 adds durable Admin audit
  intents so a committed mutation cannot lose its audit event across a crash.
  Neither change requires re-initializing a supported data directory.

- **Storage schemas 25 and 26 reset capability-detection cache state.** These
  are two reset migrations, not three. They affect only development instances
  that ran unpublished builds between schemas 24 and 26; published/schema ≤23
  instances had no detection cache to discard. Re-run capability detection if
  such an intermediate instance is upgraded.

- **Admin creates now require `Idempotency-Key`.** Provider, Deployment, Route,
  Project, and Gateway Key create requests without the header return `400
  idempotency_key_required`; a retry after a committed create returns `409
  <resource>_idempotency_replay` and the existing ID. See
  `docs/contracts/idempotency-contract.md` for the Admin/data-plane difference.

- **`security.allow_private_provider_endpoints` now takes effect.** Enabling it
  permits explicitly configured RFC1918/CGN Provider endpoints while loopback,
  link-local, cloud metadata, reserved ranges, redirects, environment proxies,
  and DNS-rebinding remain blocked. Leave it disabled unless private Provider
  routing is an intentional network boundary.

- **Re-initialising the data directory is required** for an instance holding any
  deployment created before capability snapshots existed. Storage schema 20
  refuses such a directory at start-up and names the deployment count. There is
  no backfill: the only value that could be written for an existing deployment
  is the provider ceiling, which is the guess the snapshot exists to replace,
  and writing it would make a guess indistinguishable from an established fact
  from then on. This was previously only mentioned in passing under the schema
  21 and 22 entries; it is its own reason to re-initialise.

- **Storage schema 23 upgrades in place; no re-initialisation.** It fills in the
  two fields above on existing deployments, computed by the same functions the
  write path uses, so a record brought forward is what re-saving it would
  produce. This is a backfill rather than a refusal — unlike schema 20, 21 and
  22 — because both values are derivable from fields already in the record,
  where those were not. Run `halro doctor` after starting once: before the first
  start it reports the schema mismatch, which is how every schema bump reads.

- **Bedrock model discovery needs a second host allowed.** The control plane
  Halro derives from your runtime endpoint — `bedrock.<region>.amazonaws.com`
  for `bedrock-runtime.<region>.amazonaws.com` — must be in the Provider's
  allowed hosts, and the credential needs `bedrock:ListFoundationModels`. When
  either is missing the binding is reported degraded and the console falls back
  to entering the model ID by hand; nothing else about the deployment changes.
  PrivateLink and Agent Runtime endpoints have no control plane to derive and
  always fall back.

- **Existing deployments are unaffected by the new catalog entries.** A stored
  capability snapshot is never rewritten by a catalog that grew: a deployment
  whose model is now covered reports the new capabilities as available for
  review, and enabling one remains a deliberate act that makes its test stale.

- **Re-initialising the data directory is also required** for an instance
  holding any route without a `deployment_id`. Storage schema 22 refuses such a
  directory at start-up and names the route count. The synthesis that used to
  manufacture a deployment for these routes during migration is gone: what it
  produced no longer satisfies the capability snapshot every deployment has
  carried since schema 20, and it was invisible to that migration's own guard,
  so a schema-2 directory could reach the current schema carrying a deployment
  that fails validation.

- **Re-initialising the data directory is required** for an instance whose
  providers or deployments still carry `legacy` capability evidence — that is
  any instance migrated through schema 6 or earlier. Storage schema 21 refuses
  such a directory at start-up and names the record count. There is no rewrite:
  promoting the value to `declared` would assert a declaration nobody made, and
  demoting it to `unsupported` would turn capabilities off under a running
  deployment. Run `make reset CONFIRM=RESET` and recreate the topology, or stay
  on the previous build. A directory created at schema 20 or later is
  unaffected and upgrades in place.

## [1.0.0-rc.1] - 2026-08-07

First release candidate. Everything below is the initial v1 surface; the entries
kept under `Changed` and `Fixed` record where that surface departs from what a
pre-tag deployment ran, because those are the differences an early operator has
to act on.

### Added

- Single-binary OpenAI-compatible LLM Gateway with embedded Admin console.
- Encrypted Provider credential vault and hash-only internal Gateway keys.
- Project budget, RPM, TPM, concurrency, model, CIDR, Token Guard, and
  redaction controls.
- Durable local accounting, Parquet analytics, audit integrity, backup/restore,
  Prometheus metrics, alerts, and operational diagnostics.
- OpenAI, Azure OpenAI, DeepSeek, and generic compatible GA adapters; Gemini
  and Bedrock Beta adapters.
- The Overview leads a never-used instance through the six-step configuration
  chain, with the developer workbench as the step that proves it end to end.
- The configuration file written on first run is annotated: every setting says
  what it decides, instead of arriving as a bare list of values.
- `make version` reports the release identity a build will carry, and `make
  build` now stamps it into the binary rather than reporting `dev/unknown`.
- Startup warns when the developer workbench is enabled on an Admin listener
  bound to a routable address, where network controls applied to the Gateway
  listener do not cover it.
- The Admin console honours the read-only role: Settings gained an Admin
  accounts pane for creating and removing accounts (both step-up gated), and
  every write control a read-only account cannot use is disabled rather than
  left to fail with a 403.
- `gateway.source_rate_limit` bounds how many requests one source address may
  start per minute, applied before authentication — the per-project limits
  cannot bound the cost of deciding which project a request belongs to. Default
  600 per minute; `doctor` reports it when a configuration leaves it disabled.

### Changed

- Graceful shutdown uses a configurable budget that cannot be shorter than the
  Gateway route timeout. Provider attempts remaining when that budget expires
  are durably counted before their connections are forcibly closed.
- Release assets now include a separate binary-input SPDX SBOM and GitHub build
  provenance attestations. Halro 1.0.0 continues to ship container archives
  without claiming an official registry image.
- The optional signed model catalog remains intentionally inactive in 1.0.0
  release builds without production trust roots; bundled catalog resolution is
  the fail-closed default.
- The Light primary hue adjustment is explicitly deferred until after 1.0.0;
  the current AA-compliant color remains, while typography token use is gated.

- **Breaking (Admin API, pre-1.0).** Deleting a project, gateway key,
  credential, provider, deployment, route, Token Guard policy, redaction policy
  or alert now requires step-up re-authentication: the caller resupplies their
  own current password, plus a TOTP code when they have MFA enrolled, in a JSON
  body on the DELETE. A request without that body is refused with 401
  `recent_reauth_required`. The console asks for it in the same dialog that
  states the consequence. Any other API client of these endpoints must be
  updated. This lands before the first tag deliberately — afterwards it would
  need a migration rather than a default.
- Step-up re-authentication is bounded and audited. Five failures per account
  per minute, after which further attempts are refused with 429
  `reauth_rate_limited`; successes do not consume the budget, so an operator
  cleaning up several resources is not locked out for doing nothing wrong.
  Previously an authenticated session could try passwords without limit or
  record.
- Closing a form with unsaved input asks first. Escape, the backdrop and Cancel
  all go through the same question, and keeping the form keeps every field.
- The interface declares CJK font families and no longer renders labels below
  12px, which were unreadable at 1x in Chinese.
- One focus ring across the console, and the Light theme's secondary and
  tertiary text are no longer in the wrong order.
- Deleting a redaction or Token Guard policy is refused while any project still
  references it, including a project that is switched off.
- A request from a project that is over its daily budget is refused on the first
  candidate deployment instead of re-pricing every one of them.
- Disabling or deleting a deployment that an enabled route references now says
  why it is unavailable.

### Fixed

- An Admin account created before the two-level roles existed had no role
  stored, which its own instance then rejected: saving a preference failed
  validation, and every administrator-gated write was refused as read-only.
  A schema migration backfills those records as administrators — the capability
  they already had — while validation stays strict, so an empty role is still
  refused everywhere at runtime. Only the empty role is backfilled; any other
  unrecognised value is left to keep failing loudly rather than being
  normalised into the highest privilege.
- Pin the Dashboard trend to the actual seven-day window when only one data
  point exists.
- Separate Provider-reported Token usage from conservative estimates recorded
  for ambiguous failed attempts.
- A stream interrupted before the provider reports usage is billed for what was
  delivered, not for the project's output ceiling.
- Non-streaming responses are bounded by a write deadline, so a client that
  stops reading no longer holds a connection and its goroutine indefinitely.
- The whole `X-Forwarded-For` chain is read. A client that sent its own header
  line could previously hide the address a trusted proxy appended.
- Server-sent events treat a bare carriage return as a line terminator on both
  encode and decode, so payload content cannot inject an event boundary.
- Outbound requests refuse carrier-grade NAT, reserved ranges and the IPv6
  tunnel prefixes that re-encode an arbitrary IPv4 address; cloud metadata
  addresses are refused regardless of the private-address setting.
- Alert delivery is bounded in fan-out, and shutdown no longer waits out an
  in-flight retry backoff.
- The dead-man probe no longer holds its state lock across the network, which
  had delayed the heartbeat it was probing to produce.
- A file, batch or async creation interrupted before the provider was called can
  be retried after a restart, instead of holding its idempotency key for days.

[0.22.2]: https://github.com/akz142857/Halro/compare/v0.22.1...v0.22.2
[0.22.1]: https://github.com/akz142857/Halro/compare/v0.22.0...v0.22.1
[0.22.0]: https://github.com/akz142857/Halro/compare/v0.21.2...v0.22.0
[0.21.2]: https://github.com/akz142857/Halro/compare/v0.21.1...v0.21.2
[0.21.1]: https://github.com/akz142857/Halro/compare/v0.21.0...v0.21.1
[0.21.0]: https://github.com/akz142857/Halro/compare/v0.20.0...v0.21.0
[0.20.0]: https://github.com/akz142857/Halro/compare/v0.19.0...v0.20.0
[0.19.0]: https://github.com/akz142857/Halro/compare/v0.18.0...v0.19.0
[0.18.0]: https://github.com/akz142857/Halro/compare/v0.17.0...v0.18.0
[0.17.0]: https://github.com/akz142857/Halro/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/akz142857/Halro/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/akz142857/Halro/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/akz142857/Halro/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/akz142857/Halro/compare/v0.12.2...v0.13.0
[0.12.2]: https://github.com/akz142857/Halro/compare/v0.12.1...v0.12.2
[0.12.1]: https://github.com/akz142857/Halro/compare/v0.12.0...v0.12.1
[0.12.0]: https://github.com/akz142857/Halro/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/akz142857/Halro/compare/v0.10.1...v0.11.0
[0.10.1]: https://github.com/akz142857/Halro/compare/v0.10.0...v0.10.1
[0.10.0]: https://github.com/akz142857/Halro/compare/v0.9.2...v0.10.0
[0.9.2]: https://github.com/akz142857/Halro/compare/v0.9.1...v0.9.2
[0.9.1]: https://github.com/akz142857/Halro/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/akz142857/Halro/compare/v0.8.5...v0.9.0
[0.8.5]: https://github.com/akz142857/Halro/compare/v0.8.4...v0.8.5
[0.8.4]: https://github.com/akz142857/Halro/compare/v0.8.3...v0.8.4
[0.8.3]: https://github.com/akz142857/Halro/compare/v0.8.2...v0.8.3
[0.8.2]: https://github.com/akz142857/Halro/compare/v0.8.1...v0.8.2
[0.8.1]: https://github.com/akz142857/Halro/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/akz142857/Halro/compare/v0.7.1...v0.8.0
[0.7.1]: https://github.com/akz142857/Halro/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/akz142857/Halro/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/akz142857/Halro/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/akz142857/Halro/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/akz142857/Halro/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/akz142857/Halro/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/akz142857/Halro/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/akz142857/Halro/compare/v1.0.0-rc.1...v0.1.0
[1.0.0-rc.1]: https://github.com/akz142857/Halro/releases/tag/v1.0.0-rc.1
