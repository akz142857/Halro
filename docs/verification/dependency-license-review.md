# Dependency and License Review

Date: 2026-12-29

Halro is distributed under Apache-2.0. The source tree includes the project
license in `LICENSE`, required attribution in `NOTICE`, and the runtime
inventory in `THIRD_PARTY_NOTICES.md`. Release archives and the container carry
those files together with a versioned SPDX SBOM.

The root module currently declares 12 direct Go dependencies. Eleven are linked
into the `halro` runtime; `github.com/google/jsonschema-go` is used by tests and
release validation only. The embedded Admin UI has 10 direct runtime npm
dependencies. Versions below are the exact versions pinned by the reviewed
module and lock files.

## Go direct dependencies

| Module | Version | License | Distribution scope |
|---|---:|---|---|
| `github.com/aws/aws-sdk-go-v2` | 1.51.1 | Apache-2.0 | runtime |
| `github.com/aws/aws-sdk-go-v2/config` | 1.34.2 | Apache-2.0 | runtime |
| `github.com/aws/aws-sdk-go-v2/credentials` | 1.22.2 | Apache-2.0 | runtime |
| `github.com/aws/aws-sdk-go-v2/service/kms` | 1.65.2 | Apache-2.0 | runtime |
| `github.com/aws/smithy-go` | 1.31.2 | Apache-2.0 | runtime |
| `github.com/go-chi/chi/v5` | 5.5.0 | MIT | runtime |
| `github.com/google/jsonschema-go` | 0.4.4 | MIT | test/release tooling |
| `github.com/parquet-go/parquet-go` | 0.34.0 | Apache-2.0 | runtime |
| `go.etcd.io/bbolt` | 1.5.1 | MIT | runtime |
| `golang.org/x/crypto` | 0.62.0 | BSD-3-Clause | runtime |
| `golang.org/x/sys` | 0.51.0 | BSD-3-Clause | runtime |
| `gopkg.in/yaml.v3` | 3.0.1 | MIT and Apache-2.0 | runtime |

The 2026-10-23 refresh (Dependabot #460) moves
`github.com/aws/aws-sdk-go-v2/service/kms` 1.61.4 to 1.61.5 and
`github.com/go-chi/chi/v5` 5.4.0 to 5.5.0. Only those two modules move in
`go.mod` and `go.sum`, the module-path set is unchanged, and both LICENSE files
are byte-identical across the bump, compared in the module cache. chi's root
package, which is all the runtime links, is byte-identical between the two
releases; 5.5.0 changes only `chi/middleware` (a new `Deprecation` middleware
and edits to `ContentCharset`, `Maybe`, `Sunset`, `SupressNotFound` and
`Throttle`), which Halro does not import.

The 2026-10-21 refresh moves the `go` directive in `go.mod` from 1.26.9 to
1.26.10 for GO-2026-6809 in `crypto/x509`, which govulncheck reaches through
`internal/safetransport`. No module was added, removed, upgraded or
relicensed; `go.sum` is unchanged. The same refresh moves `certifi` in the
Python compatibility lock from 2026.7.22 to 2026.10.19 (PYSEC-2026-4320); it
stays MPL-2.0 and test-only, and only its two hashes change, both checked
against the published PyPI wheel and sdist.

A second 2026-10-21 refresh moves the transitive `github.com/klauspost/compress`
(reached through `parquet-go`'s zstd codec in `internal/usage`) from 1.17.9 to
1.18.7 for CVE-2026-63209, reported by the release workflow's Trivy scan of the
Halro image. No other module moves in `go.mod` or `go.sum`, and the module's
LICENSE file is byte-identical across the bump (BSD-3-Clause, with its bundled
MIT and Apache-2.0 notices unchanged).

The 2026-10-15 refresh changes only the `go` directive in `go.mod`, from
1.26.6 to 1.26.9, for standard-library fixes in `net/http` and `crypto/tls`.
No module was added, removed, upgraded or relicensed; `go.sum` is unchanged.
The same refresh moves the transitive `source-map-js` in
`web/package-lock.json` from 1.2.1 to 1.2.2 (GHSA-68fv-2mgg-jv7q); it stays
BSD-3-Clause and is a build/test-time dependency of Vite and jsdom.

The 2026-08-28 refresh moved six direct versions and added, removed, and
relicensed nothing: the module path sets in `go.mod` and `go.sum` are identical
to the reviewed tree before it, so every row above is a version change rather
than an inventory change, and every one of the six module LICENSE files is
byte-identical across its bump. Five are AWS SDK and smithy patch releases on
the KMS custody path described below. The sixth is `github.com/go-chi/chi/v5`
5.3.1 to 5.3.2, which is the one that moves behaviour and not only a version:
it de-duplicates the method list chi records behind a 405, and it changes what
`Routes()` and `Walk()` report for a `Mount()` stub handler. The runtime links
only the root `chi` package and not `chi/middleware`, where the rest of that
release landed, and the frozen Admin route contract — which enumerates the
router through `chi.Walk` and compares it against an exact expected set — still
matches.

The 2026-09-05 AWS refresh then moved the five AWS SDK and smithy rows above,
plus ten version-pinned AWS transitive modules, and again added, removed, and
relicensed nothing. The old and new LICENSE files are byte-identical for all 15
changed modules; the root AWS SDK and smithy NOTICE files are also
byte-identical. The shared transport changes move content-length calculation
into `SetStream`, add an opt-in connection read timeout, and fix the logger
middleware insertion point. The KMS client also moves credential-source user
agent attribution from per-request middleware to client construction. Halro
does not set `AWS_ENABLE_DEFAULT_SOCKET_TIMEOUT_2026`; its KMS Encrypt/Decrypt
surface, encryption context, retry policy, error classification, and file-mode
no-cloud-call boundary remain covered by the KMS and application tests.

The 2026-09-11 Go refresh moved four direct AWS SDK modules, nine
version-pinned AWS transitive modules, `golang.org/x/crypto`, and
`golang.org/x/sys`. It added, removed, and relicensed nothing: the module path
sets in `go.mod` and `go.sum` are unchanged. The AWS SDK modules remain
Apache-2.0, while the two Go subrepositories remain BSD-3-Clause. The KMS
custody path, credential discovery boundary, cryptographic helpers, and
platform syscall surface remain covered by the full Go and compatibility test
suites.

The 2026-09-18 Go refresh moved the same four direct AWS SDK modules, nine
version-pinned AWS transitive modules, and `golang.org/x/crypto`. It again
added, removed, and relicensed nothing: the module path sets in `go.mod` and
`go.sum` are unchanged. The AWS modules remain Apache-2.0 and `x/crypto`
remains BSD-3-Clause. The KMS custody path, Bedrock SigV4 vectors, and Argon2
administrator password path remain covered by focused tests and the full CI
gate.

The 2026-10-17 Go refresh (Dependabot #420) moved the four direct AWS SDK
modules, `github.com/aws/smithy-go`, ten version-pinned AWS transitive modules,
`golang.org/x/crypto`, `golang.org/x/sys`, and `github.com/go-chi/chi/v5` 5.3.2
to 5.4.0. It added, removed, and relicensed nothing: the module path sets in
`go.mod` and `go.sum` are unchanged, and every LICENSE and NOTICE file of the 18
moved modules is byte-identical across its bump, compared in the module cache.
chi is the one minor release. In the root package, which is all the runtime
links, it adds `Context.Clone`, panics when a router is mounted onto itself
(including an inline `With()`/`Group()` mux sharing its tree), and otherwise
rewrites loops with `slices`. Halro mounts no router onto itself; every router
is built by the full Go suite, and the frozen Admin route contract still
matches.

The AWS KMS custody path is part of this review. The linked AWS SDK config and
credential modules can resolve environment, shared-file, web-identity,
ECS/container, and EC2 IMDS workload credentials when Key Slot mode creates the
AWS adapter. File-mode startup is separately tested not to initialize the AWS
SDK or perform cloud calls. The SDK and smithy NOTICE text is carried in the
root `NOTICE`; all exact runtime modules, including transitive parquet helpers,
are listed in `THIRD_PARTY_NOTICES.md` and the release SBOM.

Resolved Go runtime modules were checked from the module cache. Licenses are
permissive MIT, BSD, or Apache-2.0; no GPL, AGPL, LGPL, MPL, SSPL, or BUSL module
is linked into the Go runtime.

## Admin UI direct runtime dependencies

| Package | Version | License |
|---|---:|---|
| `@hookform/resolvers` | 7.0.24 | MIT |
| `@tanstack/react-query` | 5.108.9 | MIT |
| `i18next` | 27.2.16 | MIT |
| `qrcode` | 1.5.4 | MIT |
| `react` | 19.3.1 | MIT |
| `react-dom` | 19.3.1 | MIT |
| `react-hook-form` | 7.94.0 | MIT |
| `react-i18next` | 18.0.4 | MIT |
| `uplot` | 1.6.32 | MIT |
| `zod` | 4.6.7 | MIT |

The same 2026-08-28 refresh moved five of the rows above — `@hookform/resolvers`
5.7.1 to 5.9.1, `@tanstack/react-query` 5.101.4 to 5.102.3, `i18next` 26.3.6 to
26.4.0, `react-hook-form` 7.85.0 to 7.86.0, `react-i18next` 17.0.11 to 17.0.12 —
and every one stayed MIT. It also moved four dev dependencies that are absent
from the table because they are not shipped: `@types/react-dom`,
`@vitejs/plugin-react`, `vite` 8.2.1 to 8.2.2 and `vitest`. The
`@hookform/resolvers` minor releases adopt Joi 18 and Vest 6 in resolvers this
project does not import, and neither package is in the lockfile, so no entry was
added to the dependency surface. The build-tooling bump did rewrite
`internal/webui/dist` — chunk contents and hashed names moved, and one
auto-named shared chunk regrouped — with no change to which packages reach the
bundle.

The 2026-09-26 Admin UI refresh moved two runtime dependencies —
`@tanstack/react-query` 5.102.8 to 5.103.2 and `react-i18next` 17.0.14 to
17.0.15 — and two dev-only ones absent from the table because they are not
shipped: `jsdom` 30.0.1 to 30.1.0 and `vitest` 5.0.0 to 5.0.1.

Nineteen lockfile entries moved version in total once transitives are counted,
and **no license changed on any of them**; the comparison was made entry by
entry against the previous lock rather than by reading the four direct bumps,
because a transitive is exactly where a license would change unnoticed. The set
of licenses in the lock is unchanged — MIT throughout, plus the MIT-0 and
BlueOak-1.0.0 entries that were already there. One package left the lock:
`symbol-tree`, which `jsdom` 30.1.0 no longer depends on. Nothing new entered
it.

`internal/webui/dist` was rebuilt under Node 22, the version the gate uses, and
is committed with this change. Chunk contents and hashed names moved; the
initial bundle went from 246109 to 246119 bytes gzipped, and the browser
artifact secret scan reports 29 files clean.

The 2026-09-05 Admin UI refresh then moved five runtime dependencies:
`@tanstack/react-query` 5.102.3 to 5.102.8, `i18next` 26.4.0 to 26.4.1,
`react-hook-form` 7.86.0 to 7.87.0, `react-i18next` 17.0.12 to 17.0.13, and
`zod` 4.4.3 to 4.5.4. It also moved the dev-only
`@testing-library/react` 16.3.2 to 16.3.3 and `@vitejs/plugin-react` 6.1.0 to
6.1.1. The lockfile package-node set is unchanged; the only transitive version
movement is `@tanstack/query-core` alongside `@tanstack/react-query`. All eight
changed package entries remain MIT, their installed packages carry MIT license
files, and none changed distribution scope. The embedded Admin UI bundle was
rebuilt from the reviewed lockfile so its content-hashed assets match the
source dependency tree.

The 2026-09-11 Admin UI refresh moved the runtime `i18next` package from
26.4.1 to 26.4.2 and the dev-only `@types/react-dom` from 19.2.5 to 19.2.7
and `vitest` from 4.1.11 to 5.0.0. All three remain MIT licensed. The Vitest
major update changes only test tooling; its lockfile adds the MIT-licensed
`@jridgewell/resolve-uri` and `@jridgewell/trace-mapping` packages and removes
four dev-only MIT packages. No runtime package was added, removed, or
relicensed, and the embedded Admin UI bundle was rebuilt from the updated
lockfile.

The 2026-09-18 Admin UI refresh moved the runtime `react` and `react-dom`
packages from 19.2.8 to 19.3.0, `react-hook-form` from 7.87.0 to 7.88.0,
`react-i18next` from 17.0.13 to 17.0.14, and `zod` from 4.5.4 to 4.6.5. It also
moved the dev-only `@types/react` from 19.2.18 to 19.3.0,
`@types/react-dom` from 19.2.7 to 19.3.0, and `vite` from 8.2.2 to 8.3.0. All
eight remain MIT licensed, the 193-node lockfile package set is unchanged, and
the embedded Admin UI bundle was rebuilt from the reviewed lockfile.

The 2026-10-17 Admin UI refresh (Dependabot #419) moved five runtime
dependencies — `@tanstack/react-query` 5.103.2 to 5.104.2 (with
`@tanstack/query-core`), `i18next` 26.4.2 to 26.4.4, `react-hook-form` 7.88.0 to
7.90.0, `react-i18next` 17.0.15 to 17.0.16, and `zod` 4.6.5 to 4.6.7 — and the
dev-only `@vitejs/plugin-react`, `jsdom`, `vite` and `vitest`. Compared entry by
entry against the previous lock, 53 entries moved version and none changed
license or distribution scope; all six runtime entries remain MIT. Three
dev-only entries left the lock (`siginfo` ISC, `stackback` MIT, and the nested
`jsdom/node_modules/whatwg-url` MIT) and nothing entered it.
`internal/webui/dist` was rebuilt under Node 22 and committed with this change;
the initial bundle is 246994 bytes gzipped and the browser artifact secret scan
reports 29 files clean.

The 2026-10-23 Admin UI refresh (Dependabot #459) moved six runtime
dependencies — `@hookform/resolvers` 5.9.1 to 6.0.0, `@tanstack/react-query`
5.104.2 to 5.104.5 (with `@tanstack/query-core`), `i18next` 26.4.4 to 26.5.3,
`react` and `react-dom` 19.3.0 to 19.3.1, and `react-i18next` 17.0.16 to
17.1.0 — and the dev-only `jsdom` and `vitest`. Compared entry by entry against
the previous lock, 13 entries moved version, none changed license, and the
lockfile package set is unchanged. `@hookform/resolvers` 6.0.0 is a major only
for the resolvers this project does not import: it moves the `effect` peer to
4 and edits the `ajv` resolver. Its `zod` resolver, the only one imported, and
its shared core are byte-identical to 5.9.1 in the published tarballs, as is
its LICENSE. `internal/webui/dist` was rebuilt under Node 22 and committed with
this change; the initial bundle is 248642 bytes gzipped and the browser
artifact secret scan reports 30 files clean.

The Admin UI lockfile contains no CC-BY package. Its 12 MPL-2.0 entries are
`lightningcss` 1.33.0 plus eleven platform-specific optional binaries. They are
dev-only CSS build tooling and are not present in the generated Admin UI bundle
or final container. Source and build environments still retain their upstream
license metadata; this review does not relabel them as runtime dependencies.

The independent packages under `tests/compatibility/` install official SDK test
clients in CI. They are excluded from the embedded Admin UI inventory and are
not copied into release archives or the runtime container. Their lock files and
licenses remain part of the source/CI dependency surface and the corresponding
SDK jobs continue to audit them.

## Official SDK compatibility dependencies

The compatibility clients are now a first-class CI supply-chain surface. Their
Go module and npm package/lock files, plus the Python direct input and fully
hashed transitive lock, are included in the drift gate below. Both ordinary CI
and the release workflow run ecosystem-native vulnerability checks before the
black-box contracts: `govulncheck` for the nested Go module, `npm audit` for the
Node lock, and `pip-audit` for the complete hashed Python lock.

| Ecosystem | Reviewed direct dependencies | License |
|---|---|---|
| Go | `github.com/anthropics/anthropic-sdk-go` 1.84.0 | MIT |
| Go | `github.com/openai/openai-go/v3` 3.111.0 | Apache-2.0 |
| Node | `@anthropic-ai/sdk` 1.24.0 | Apache-2.0 |
| Node | `openai` 7.80.0 | Apache-2.0 |
| Python | `anthropic` 2.24.0 | Apache-2.0 |
| Python | `openai` 3.74.1 | Apache-2.0 |
| Python tooling | `pip-audit` 2.10.1 | Apache-2.0 |

The resolved Go compatibility graph is MIT, BSD-3-Clause, Apache-2.0, or ISC — the last of these arrived on 2026-09-26 and is described below. The
Node lock contains MIT, Apache-2.0, and Unlicense packages. The 43-package
Python lock contains MIT, Apache-2.0, BSD-2-Clause, BSD-3-Clause, PSF/PSFL,
and one MPL-2.0 certificate bundle (`certifi`); all are test-only and none are
distributed in Halro artifacts. The `pip-audit` tool and its transitive packages
are deliberately in the same hash-checked lock, so the scanner is not fetched
through an unreviewed side channel during the job.

The 2026-09-30 main CI recovery moved the transitive `urllib3` pin from 2.7.0
to 2.8.0 after `pip-audit` reported CVE-2026-97687 and CVE-2026-97689 with
2.8.0 as the fix. The wheel and source archive hashes match the published PyPI
release. `urllib3` remains MIT licensed, the 42-package lock set is unchanged,
and this dependency is installed only for SDK compatibility tests, not shipped
in Halro artifacts.

On 2026-12-14 the Go toolchain minimum moved to 1.26.12 for the HTTP and
multipart findings in the release scan. Module requirements and go.sum
are unchanged. CI, release and container builds follow the patch level.
The external probe pins the official Bookworm multi-architecture index.

On 2026-12-14 the Python compatibility lock moved filelock from 4.2.4
to 4.3.0 for the pip-audit findings in CI run 49139232333. This remains a
MIT-licensed test-only dependency of cachecontrol. The distributed binaries and console
do not include it.

The 2026-10-24 PR #467 CI recovery moved `filelock` in the Python compatibility lock
from 3.32.6 to 4.2.4 (CVE-2026-112907, CVE-2026-112913 and CVE-2026-112940,
fixed in 4.2.1). `filelock` is reached only through `cachecontrol` for `pip-audit`,
stays MIT and test-only, and requires Python 3.11 or later, which CI's 3.12
meets. Only its pin and two hashes changed, both checked against the published
PyPI wheel and sdist; `requirements.in` is unchanged.

The 2026-09-18 Go compatibility refresh moved
`github.com/anthropics/anthropic-sdk-go` from 1.71.0 to 1.72.0. The module
remains MIT licensed, the resolved module-path set is unchanged, and this SDK
is used only by the compatibility contracts rather than the shipped runtime.

The 2026-09-18 OpenAI Go compatibility refresh moved
`github.com/openai/openai-go/v3` from 3.56.0 to 3.61.0. The module remains
Apache-2.0 licensed, the resolved module-path set is unchanged, and this SDK
is used only by the compatibility contracts rather than the shipped runtime.

The 2026-09-26 Anthropic Python compatibility refresh moved `anthropic` from
1.5.0 to **1.8.0**, not to the 1.7.0 its pull request is titled after: the bot
regenerated the lock after the OpenAI bump landed, and 1.8.0 had been released
by then. The package remains MIT, read from the installed distribution's
metadata, the 42-package lock set is unchanged, and the SDK stays confined to
compatibility CI. The lock is the one Dependabot's own run produced, for the
reason given below.

The 2026-09-26 OpenAI Python compatibility refresh moved `openai` from 3.14.0
to 3.16.2. The package remains Apache-2.0, read from the installed
distribution's metadata rather than from the bot's summary, the 42-package lock
set is unchanged, and the SDK remains confined to compatibility CI.

This one was not combined with the `anthropic` bump beside it, unlike the Go
and Node pairs. The Python lock is fully hashed and compiled by `uv`, and
recompiling it here resolved a different package set — `cachecontrol` and `pip`
appeared — because this machine's `uv` and platform are not the ones that
produced the committed file. Rewriting a hashed lock with a different toolchain
would change the dependency set as a side effect of a version bump, which is
the thing this review exists to catch. So each Python bump keeps the lock its
own Dependabot run generated, and they land one after another.

The 2026-09-26 runtime refresh moved `github.com/aws/aws-sdk-go-v2/service/kms`
from 1.60.0 to 1.61.0 and `github.com/aws/smithy-go` from 1.28.1 to 1.28.2.
Both LICENSE files are byte-identical across their bumps and the resolved
module-path set is unchanged. Unlike the compatibility SDKs, these two are in
the shipped binary: the KMS client is the named exception to "SafeTransport is
the only path to the network" that ADR 0010 records, so a change in its
transport reaches production rather than only CI. Nothing moved in either
`go.mod` except its own version line, and the KMS boundary, Master Key and
Vault suites were run against the result.

The 2026-09-26 Go compatibility refresh moved
`github.com/anthropics/anthropic-sdk-go` from 1.72.0 to 1.74.0 and
`github.com/openai/openai-go/v3` from 3.61.0 to 3.64.2, taken together because
both edit the same two files and neither can land without the other conflicting.
Both LICENSE files are byte-identical across their bumps, and both SDKs remain
confined to the compatibility contracts rather than the shipped runtime.

**The resolved module-path set changed this time**, which every previous
refresh here has been able to say it did not. `github.com/coder/websocket`
1.8.15 is now an indirect dependency, pulled in by the OpenAI SDK's realtime
surface. It is ISC licensed — the full text is the standard ISC permission
grant with no additional terms — which is why the paragraph above now names a
fourth license. It reaches no Halro artifact: this module is a separate
`go.mod` outside `./...`, built only by the SDK compatibility job, and Halro's
own realtime paths do not use it.

The 2026-09-26 Node compatibility refresh moved `@anthropic-ai/sdk` from
0.125.0 to 0.127.0 and `openai` from 7.15.0 to 7.20.0, taken together for the
same reason as the Go pair: both edit the same two files. `@anthropic-ai/sdk`
remains MIT and `openai` remains Apache-2.0, read from the installed packages
rather than from the bot's summary, the lockfile package set is unchanged, and
both stay confined to compatibility CI. Both packages are pinned exactly, with
no range, which is this module's convention and was preserved.

The 2026-10-17 compatibility refresh took the three SDK pairs together
(Dependabot #409 and #413 for Go, #412 and #414 for Node, #416 and #418 for
Python), each pair editing the same files. Go: `anthropic-sdk-go` 1.74.0 to
1.80.0 and `openai-go/v3` 3.64.2 to 3.78.0, with the indirect
`golang.org/x/sync` 0.16.0 to 0.23.0; all three LICENSE files are byte-identical
across their bumps and the module-path set is unchanged. Node: `@anthropic-ai/sdk`
0.127.0 to 0.133.0 (MIT) and `openai` 7.20.0 to 7.33.0 (Apache-2.0), pinned
exactly, lock regenerated with `npm install`; the lockfile package set is
unchanged. Python: `anthropic` 1.8.0 to 1.13.0 (MIT) and `openai` 3.16.2 to
3.31.0 (Apache-2.0), licenses and dependency lists read from PyPI metadata and
unchanged. The hashed lock was not recompiled here, for the reason below: each
Dependabot run changed only its own package's block, and the two blocks were
applied side by side, leaving the 42-package set unchanged.

The 2026-10-23 compatibility refresh again took the three SDK pairs together
(Dependabot #453 and #455 for Go, #454 and #457 for Node, #456 and #458 for
Python). Go: `anthropic-sdk-go` 1.80.0 to 1.82.0 and `openai-go/v3` 3.78.0 to
3.82.0, bumped together with `go get`; Node: `@anthropic-ai/sdk` 0.133.0 to
0.135.0 (MIT) and `openai` 7.33.0 to 7.39.0 (Apache-2.0), pinned exactly, lock
regenerated with `npm install`; Python: `anthropic` 1.13.0 to 1.15.0 (MIT) and
`openai` 3.31.0 to 3.35.1 (Apache-2.0), each Dependabot run's lock block applied
side by side as before, installed with `--require-hashes` and `pip check`
clean. Every SDK LICENSE is unchanged across its bump.

**The dependency sets grew this time, in all three ecosystems, for one reason:
the Anthropic SDKs now depend on the OpenTelemetry API.** In Go,
`go.opentelemetry.io/otel`, `otel/metric`, `otel/trace`, `go.opentelemetry.io/auto/sdk`,
`github.com/go-logr/logr` and `go-logr/stdr` are now compiled into the
compatibility tests, all Apache-2.0 per their LICENSE files in the module
cache; `go.sum` also gained hashes for the rest of the SDK's module graph (its
AWS, Azure, Google Cloud, gRPC and MCP integrations), which the tests do not
build — `go list -deps -test` names exactly the six above as new. Dependabot's
own #455 produced the same graph. In Node, `@opentelemetry/api` 1.10.0
(Apache-2.0) entered the lock, also present in Dependabot's own #457 lock. In
Python, `opentelemetry-api` 1.45.1 (Apache-2.0, read from the installed
distribution's metadata) entered the hashed lock, which is now 43 packages. No
new license family entered any lock, and none of it reaches a Halro artifact.

The 2026-09-18 Node compatibility refresh moved `@anthropic-ai/sdk` from
0.124.0 to 0.125.0. The package remains MIT licensed, the lockfile package set
is unchanged, and the SDK remains confined to compatibility CI.

The 2026-09-18 OpenAI Node compatibility refresh moved `openai` from 7.10.0
to 7.15.0. The package remains Apache-2.0 licensed, the lockfile package set is
unchanged, and the SDK remains confined to compatibility CI.

The 2026-09-18 Python tooling refresh moved `pip-audit` from 2.9.0 to
2.10.1. The resolved lock remains 42 packages: it replaces the MIT-licensed
`pip` and `toml` entries with the MIT-licensed `tomli` and `tomli-w` entries,
and adds no new license family or distribution obligation. This tooling remains
confined to compatibility CI and is not included in Halro release artifacts.

The 2026-09-18 Python compatibility refresh moved `anthropic` from 1.4.0 to
1.5.0. The package remains MIT licensed, and applying the reviewed wheel hashes
to the `pip-audit` 2.10.1 lock leaves the 42-package transitive set unchanged.
The client remains test-only and is not distributed in Halro artifacts.

The 2026-09-18 OpenAI Python compatibility refresh moved `openai` from 3.8.0
to 3.14.0. The package remains Apache-2.0 licensed, and the 42-package
transitive set is unchanged. The client remains test-only and is not
distributed in Halro artifacts.

The 2026-10-30 PR #471 refresh moves the test-only OpenAI Go SDK from
3.82.0 to 3.88.0. Only its version and checksums move; the module-path set
is unchanged. The SDK remains Apache-2.0 and outside Halro runtime artifacts.
The same repair moves the test-only `msgpack` pin from 1.2.2 to 1.2.3 for
CVE-2026-114613 reported by CI. The replacement block uses the SHA-256 hashes
of all 91 published PyPI artifacts, preserves the rest of the hashed lock,
and retains the Apache-2.0 license reported by the distribution metadata.

The 2026-10-30 PR #472 refresh moves the test-only Node `openai` SDK from
7.39.0 to 7.45.0. The lockfile package set is unchanged and its license stays
Apache-2.0. Its new `google-auth-library` peer is optional and does not enter
this lock. The SDK remains confined to compatibility tests.

The 2026-10-30 PR #474 refresh moves the test-only Anthropic Go SDK from
1.82.0 to 1.84.0 while retaining the OpenAI SDK 3.88.0 update from #471.
Only the Anthropic version and checksums move against main; its go.mod
checksum is unchanged, as is its LICENSE (MIT), compared in the module cache.
No module or license family is added, and the SDK stays outside Halro artifacts.

The 2026-10-30 PR #475 refresh moves the test-only Node `@anthropic-ai/sdk`
from 0.135.0 to 1.3.0. Its published LICENSE and installed package metadata
change from MIT to Apache-2.0; the lockfile package set is unchanged. This
relicensing is confined to compatibility CI and does not add a runtime notice
obligation. The Node compatibility inventory now contains Apache-2.0 in place
of the SDK's former MIT entry; the other license families are unchanged.
The major SDK defaults to Anthropic API 2026-10-21, which Halro rejects.
Contracts and integration examples explicitly select the supported 2023-06-01
version, and the Node suite also checks the unsupported default's rejection.

The 2026-10-30 PR #476 refresh moves the test-only Python `openai` SDK
from 3.35.1 to 3.39.0. Its Apache-2.0 license is unchanged in PyPI metadata;
the two replacement hashes match the published wheel and source archive.
The declared non-extra dependencies and the 43-package lock set are unchanged.
The new Vertex extra is not installed, so it adds no dependency here.

The 2026-10-30 PR #477 refresh moves the test-only Python `anthropic`
SDK from 1.15.0 to 2.3.0. The published wheel LICENSE and PyPI metadata
change from MIT to Apache-2.0. Both replacement hashes match the published
wheel and source archive; the declared dependencies and 43-package lock set
are unchanged. The SDK stays confined to CI and outside Halro artifacts.
Its default API version is now 2026-10-21, confirmed in the installed
`_constants.py` and rejected with 400 by the fixture. The Python contracts
now check that rejection and explicitly select 2023-06-01 for the supported
non-streaming and streaming surface, as the integration guide instructs.

The 2026-10-30 PR #478 Admin UI refresh moves four direct runtime packages:
`@tanstack/react-query` 5.104.5 to 5.105.0 (with `@tanstack/query-core`),
`i18next` 26.5.3 to 26.5.11, `react-hook-form` 7.90.0 to 7.91.0, and
`react-i18next` 17.1.0 to 17.1.9. The dev-only Vite moves 8.3.4 to 8.3.5,
including its rolldown bindings and OXC types. Compared entry by entry, 23
lockfile entries change version, none change license or distribution scope,
and no package enters or leaves the lock. The five runtime entries remain MIT.
The embedded Admin UI bundle is regenerated under Node 22 from this lockfile
and committed alongside the dependency update.

The 2026-10-30 PR #479 runtime Go refresh moves the five direct AWS SDK and
Smithy modules above plus ten AWS transitive modules. The module-path set is
unchanged. LICENSE and NOTICE files for all 15 changed modules are
byte-identical across their bumps, compared in the downloaded module cache;
all remain Apache-2.0 and the existing distribution notices remain applicable.
KMS 1.62.0 adds ML-KEM APIs and Signin 1.11.0 adds OAuth token exchange;
Halro continues to use its existing symmetric Encrypt/Decrypt contract; the
SDK source files for both operations are byte-identical across this bump.
Smithy 1.28.6 fixes event-stream header limits and dense-list null handling.
The KMS wire contract, credential boundary, master-key custody and vault paths
are covered by the focused suites and the integrated Go validation.

## Distribution requirements

- Preserve the project license plus dependency copyright/license notices in
  binary archives and container images.
- Carry the AWS SDK for Go and smithy-go upstream NOTICE text, plus Apache-2.0
  notices for Parquet and Apache-covered YAML portions.
- Generate the SPDX SBOM from the final clean release tree; this review is not
  a substitute for the artifact-specific SBOM.
- Keep `LICENSE`, `NOTICE`, and `THIRD_PARTY_NOTICES.md` in every binary archive
  and container image.
- Repeat this review whenever any dependency input below changes.

The 2026-11-09 security refresh upgrades the Parquet compression dependencies
`github.com/andybalholm/brotli` from 1.1.1 to 1.2.7 for
[GO-2026-6888](https://pkg.go.dev/vuln/GO-2026-6888), and
`github.com/klauspost/compress` from 1.18.7 to 1.20.2 for
[GO-2026-6865](https://pkg.go.dev/vuln/GO-2026-6865). The module-path set is
unchanged. Both root LICENSE files are byte-identical across the upgrades
(MIT and BSD-3-Clause respectively), so the existing notices remain applicable.
The project stayed on Go 1.26.10 for that refresh, above both dependencies'
minimum Go versions.

The 2026-11-09 compatibility Go refresh upgrades `openai-go/v3` from
3.88.0 to 3.91.1. Its downloaded root LICENSE is byte-identical (Apache-2.0).
The checksum updates also track its existing AWS SDK dependency family; no
module paths are added or removed. These dependencies remain confined to the
separate SDK contract-test module, outside the distributed Halro binary.

The 2026-11-09 Python OpenAI contract-test update moves 3.39.0 to 3.42.1.
The wheel's Apache-2.0 root license and vendored httpx-aiohttp BSD license
are byte-identical to 3.39.0. No transitive dependency version changes.
This SDK remains test-only, outside the distributed application.

The 2026-11-09 Node OpenAI contract-test update moves 7.45.0 to 7.47.0.
The installed package LICENSE and lockfile declare Apache-2.0, unchanged.
Only this package version changes; its optional Google authentication peer
range widens without installing another package. The SDK remains test-only.

The 2026-11-09 Node Anthropic contract-test update moves 1.3.0 to 1.4.0.
The installed root LICENSE and lockfile retain Apache-2.0. There are no
transitive dependency changes. The SDK remains test-only; the combined lock
also retains the separately reviewed OpenAI 7.47.0 upgrade.

The 2026-11-09 Python Anthropic contract-test update moves 2.3.0 to 2.4.0.
The installed Apache-2.0 LICENSE is byte-identical across the upgrade. No
transitive dependency versions change. The combined test-only lock retains
OpenAI 3.42.1 and passes both SDKs' local black-box contracts.

The 2026-11-09 AWS refresh upgrades aws-sdk-go-v2 1.47.4 to 1.47.7,
config 1.33.11 to 1.33.15, credentials 1.20.11 to 1.20.15, KMS 1.62.0 to
1.62.4, and smithy-go 1.28.6 to 1.28.8, with ten existing AWS indirect
modules following their SDK versions. All 15 modules retain byte-identical
LICENSE and NOTICE files where present (Apache-2.0); no module paths are
added or removed. Existing distribution notices remain applicable. The
previously reviewed brotli 1.2.7 and compress 1.20.2 security pins are retained.

The 2026-11-09 Admin UI refresh upgrades @hookform/resolvers to 7.0.3,
@tanstack/react-query to 5.106.1, i18next to 26.7.2, react-i18next to 17.1.13,
@vitejs/plugin-react to 6.2.1, jsdom to 31.0.0, vite to 8.3.6, and vitest to
5.1.0. Their installed root license files remain MIT. The six newly locked
packages (bcp-47, bcp-47-match, is-alphabetical, is-alphanumerical, is-decimal,
and parse5-parser-stream) also have MIT license files. Updated entities remains
BSD-2-Clause; the lock introduces no new license category. The jsdom CSS engine
removes its previous external CSS-parser dependency chain. These tooling
changes do not change distribution-notice obligations. Halro uses the Zod
resolver, not the changed TypeBox integration; jsdom's optional canvas backend
is not installed. The embedded console is rebuilt from the updated lock.

The 2026-11-11 toolchain refresh raises the `go` directive from 1.26.10 to
1.26.11 for GO-2026-6859 in `net/http`. The module requirements and `go.sum`
are unchanged. The refresh leaves the dependency inventory, licenses, and
distribution notices unchanged.

The 2026-11-15 Python compatibility lock update moves `opentelemetry-api`
from 1.45.1 to 1.45.2 for CVE-2026-126360. PyPI confirms the Apache-2.0
license and the existing `typing-extensions` dependency. The update is
limited to the Python SDK compatibility tests. Existing notices remain
applicable. See the [upstream release](https://github.com/open-telemetry/opentelemetry-python/releases/tag/v1.45.2)
and the [PyPI release](https://pypi.org/project/opentelemetry-api/1.45.2/).

The 2026-11-16 Go SDK contract-test update (#510) upgrades `openai-go/v3`
from 3.91.1 to 3.98.0 and `tidwall/gjson` from 1.19.0 to 1.20.0. The existing
AWS and Azure modules also move in the checksums. The module path set is
unchanged, and all 18 changed modules retain byte-identical LICENSE and, where
present, NOTICE files. The Go SDK black-box tests pass against the local
compatibility server. These modules stay outside the distributed Halro binary.

The 2026-11-16 Node Anthropic contract-test update (#512) moves
`@anthropic-ai/sdk` from 1.4.0 to 1.7.0. The installed Apache-2.0 license is
byte-identical, and the lock changes only this SDK. The Node black-box tests
pass against the local compatibility server. The SDK remains test-only.

The 2026-11-16 Node OpenAI contract-test update (#513) moves `openai` from
7.47.0 to 7.54.0. Its installed Apache-2.0 LICENSE is byte-identical. Its
lock entry changes without adding packages, and the merged lock keeps the
Anthropic SDK at 1.7.0. Both SDKs pass the local Node black-box tests.

The 2026-11-16 Python Anthropic contract-test update (#514) moves `anthropic`
from 2.4.0 to 2.7.0. The installed Apache-2.0 LICENSE, additional MIT license,
and vendored httpx-aiohttp license and notice are byte-identical. The lock
keeps `opentelemetry-api` 1.45.2 and changes no transitive versions. The SDK
remains confined to compatibility tests.

The 2026-11-16 Python OpenAI contract-test update (#515) moves `openai` from
3.42.1 to 3.48.0. Its Apache-2.0 LICENSE and vendored httpx-aiohttp license are
byte-identical. The combined lock keeps Anthropic 2.7.0 and `opentelemetry-api`
1.45.2 with no transitive version changes. Both SDKs pass the local Python
black-box tests.

The 2026-11-16 Admin UI refresh (#516) upgrades `@hookform/resolvers` to
7.0.5, `@tanstack/react-query` to 5.107.1, `i18next` to 27.1.0,
`react-i18next` to 18.0.1, `@vitejs/plugin-react` to 6.3.0, and `vite` to
8.3.7. These packages retain MIT licenses. The lock removes the
`use-sync-external-store` shim and adds no package paths. Rolldown 1.2.18 and
its optional binaries stay MIT build tooling under the unchanged upstream
license. The console's translation helpers match the new i18next overloads,
and the embedded assets are rebuilt from the reviewed Node 22 lock.

The 2026-11-16 Go runtime refresh (#517) moves `aws-sdk-go-v2` to 1.47.8,
`config` to 1.33.17, `credentials` to 1.20.17, KMS to 1.62.5, `smithy-go`
to 1.28.9, and `golang.org/x/sys` to 0.50.0. Nine existing indirect AWS
modules also move. All 15 modules retain byte-identical LICENSE and, where
present, NOTICE files. The module path set and distribution notices are
unchanged. The existing Parquet compression security pins are preserved.

The 2026-11-25 Go runtime refresh (#533) updates four direct AWS SDK
modules, ten indirect AWS modules, and `golang.org/x/crypto`. The module
path sets in `go.mod` and `go.sum` are unchanged. The LICENSE and NOTICE
files, where present, are byte-identical for all 15 updated modules. The
AWS SDK now defaults to retry behavior 2.1. The KMS adapter still configures
one attempt per SDK invocation.

The 2026-11-25 Admin UI refresh (#532) updates four runtime packages:
`@hookform/resolvers` to 7.0.6, `i18next` to 27.1.3,
`react-hook-form` to 7.92.0, and `react-i18next` to 18.0.2.
The two build/test dependencies are `vite` 8.3.8 and `jsdom` 31.0.1.
All six remain MIT with byte-identical LICENSE files. The lockfile adds
and removes no package paths. The embedded console is rebuilt from the
updated lockfile.

The 2026-11-25 Python Anthropic SDK compatibility update (#531)
upgrades `anthropic` from 2.7.0 to 2.9.0. The hash-locked wheel retains
byte-identical Apache-2.0 and MIT license files and the vendored
httpx-aiohttp license and notice. No transitive versions change.
These SDKs are confined to compatibility tests.

The 2026-11-25 Python OpenAI SDK compatibility update (#530)
upgrades `openai` from 3.48.0 to 3.52.0. The hash-locked wheel retains
byte-identical Apache-2.0 and vendored httpx-aiohttp license files. The
combined lock keeps Anthropic 2.9.0 with no transitive version changes.
These SDKs are confined to compatibility tests.

The 2026-11-25 Node Anthropic SDK compatibility update (#529)
upgrades `@anthropic-ai/sdk` from 1.7.0 to 1.9.0. The npm artifact matches
the lockfile integrity and retains byte-identical Apache-2.0, additional
MIT, and vendored qs license files. No transitive versions change.
These SDKs are confined to compatibility tests.

The 2026-11-25 Go OpenAI SDK compatibility update (#528)
upgrades `github.com/openai/openai-go/v3` from 3.98.0 to 3.100.0
under the same Apache-2.0 license. Thirteen AWS SDK modules and Smithy
also move in the isolated compatibility module's checksum file.
The module paths, LICENSE files, and applicable NOTICE files are unchanged.
These SDKs are confined to compatibility tests.

The 2026-11-25 Node OpenAI SDK compatibility update (#527)
upgrades `openai` from 7.54.0 to 7.57.0. The npm artifact matches the
lockfile integrity and retains byte-identical Apache-2.0 and vendored license
files. The combined lock keeps Anthropic 1.9.0 with no transitive version changes.
These SDKs are confined to compatibility tests.

The 2026-12-14 Go refresh (#565) updates the AWS SDK and Smithy, Parquet, bbolt, compression, protobuf, x/crypto, x/sys and the test schema validator. The set of module paths and distribution scopes is unchanged.
LZ4 v4.1.35 includes an additional BSD-2-Clause notice for Yann Collet.
Both LZ4 notices are included in THIRD_PARTY_NOTICES.md.

The 2026-12-14 Admin update (#562) keeps all direct runtime dependencies MIT. The lock adds two optional development bindings for WASI and Windows under MIT. The embedded console was rebuilt with Node 22.

The 2026-12-14 Go compatibility update (#557) moves OpenAI to 3.111.0 with gjson, pretty and x/sync updates in the test module. It changes no runtime dependency.

The 2026-12-14 Node compatibility update (#558) moves OpenAI to 7.71.0. The Apache-2.0 client remains test-only.

The 2026-12-14 Node compatibility update (#559) moves the Anthropic SDK to 1.18.0. The existing standardwebhooks pin satisfies its narrower range. The SDK remains test-only.

The 2026-12-14 Python compatibility update (#560) pins the Anthropic SDK to 2.18.0 with new package hashes. It retains the filelock audit fix and changes no runtime dependency.

The 2026-12-14 Python compatibility update (#561) pins OpenAI to 3.66.0 with new package hashes. It keeps Anthropic 2.18.0 and the existing transitive pins in the isolated SDK suite.

The 2026-12-29 CI refresh (#579) moves the development-only jsdom
dependency `parse5` from 8.1.0 to 8.1.1 for GHSA-wp8c-jm64-5g84. It retains
the MIT license, its existing dependency range and its test-only scope.
The release workflow also updates its pinned GitHub App token action to
3.5.0. Neither dependency ships in the Halro runtime.

The 2026-12-29 Node compatibility update (#580) moves OpenAI from
7.71.0 to 7.80.0. The installed package retains its Apache-2.0 license
and the tarball matches the lockfile integrity digest. The SDK table
also corrects the old OpenAI entries against their respective locks.

The 2026-12-29 Node compatibility update (#581) moves the Anthropic SDK
from 1.18.0 to 1.24.0. The tarball matches the lockfile digest and retains
Apache-2.0. Both Node updates preserve the nine-package test graph.

The 2026-12-29 Python compatibility update (#582) moves OpenAI from
3.66.0 to 3.74.1. The wheel and source hashes match PyPI, the license
remains Apache-2.0 and the transitive test pins are unchanged.

The 2026-12-29 Admin UI refresh (#583) updates five direct runtime packages.
Both `@tanstack/react-query` and its dependency `@tanstack/query-core` move
to 5.108.9.
All six MIT license files are byte-identical across the upgrades, verified
against the npm archives using the lockfile integrity values. The runtime
inventory and distribution notices remain unchanged.

Compared with the lock after #579, 58 package versions change. No existing
entry changes license or distribution scope, and none is removed. The direct
development updates are `@types/react` 19.3.4, `jsdom` 31.3.0, `typescript`
7.1.2 and `vite` 8.4.5. The two additions are jsdom's `character-entities`
2.0.2 (MIT) and the optional `@typescript/typescript-android-arm64` 7.1.2
compiler (Apache-2.0). The latter's published license and integrity match
the lock. The updated Unicode notices in jsdom and bundled dependency
notices in TypeScript and Vite apply to development tooling. The embedded
console was rebuilt with Node 22 from the reviewed lock.

The 2026-12-29 Python compatibility update (#584) moves Anthropic from
2.18.0 to 2.24.0. Both distribution hashes match PyPI. The SDK remains
Apache-2.0. On macOS and Windows the new client requires truststore
0.10.5 or later. The lock now pins 0.10.5 with verified wheel and source
hashes and the same MIT license text. The 43 packages remain test-only.

The 2026-12-29 Go runtime refresh (#585) upgrades seven direct modules
(four AWS SDK modules, Smithy, Parquet and `golang.org/x/crypto`) and
eleven indirect modules (ten AWS SDK modules and `klauspost/compress`,
now 1.21.0). The module paths in `go.mod` and `go.sum` are unchanged.
`go mod verify` passed and `go list -deps ./cmd/halro` confirmed all 18
updated modules are runtime dependencies. The 37 LICENSE, NOTICE, AUTHORS
and PATENTS files in those modules, including nested copies, were
byte-identical across the upgrades. The existing distribution notices
still match.

## Drift gate

The v0.21.0, v0.21.1 and v0.21.2 package and lockfile edits change only the console application version. The reviewed dependency graph and distribution scope are unchanged.

The 2026-11-09 console preview update adds only the `preview:console` script
to `web/package.json`. Its dependency and devDependency sections and the npm
lockfile are unchanged; no dependency, version, license, or distribution scope
changed. The manifest hash below records that script-only review.

CI runs `scripts/check-dependency-license-review.sh`. These are Git blob hashes
of the reviewed dependency inputs; a dependency change cannot pass until this
document is deliberately refreshed with the new inventory and hashes.

- `go.mod`: `c550b84a5a112e3780c462e448f9d3a232437a51`
- `go.sum`: `c40a32c7bd070cdd758a122b7510d6d7d97ee3b5`
- `web/package.json`: `61305a6104976545a301bf70f0b6f4aff3fc9c00`
- `web/package-lock.json`: `7c8e227b61143aa66d42b714d49600754da7fa34`
- `tests/compatibility/go/go.mod`: `51d1d0d85a5c183ee30a66defd23b372cc6ce24a`
- `tests/compatibility/go/go.sum`: `123c52d1e2c7017311d9568e81f9e26480e180c5`
- `tests/compatibility/node/package.json`: `cdd0acd57910bf8ab39cd56198e44a843b540f03`
- `tests/compatibility/node/package-lock.json`: `798b10dc2e29633d994f29b6980286ffacc32776`
- `tests/compatibility/python/requirements.in`: `7f88c1181ed4991b8d0d653f2a5725862ef7bdb9`
- `tests/compatibility/python/requirements.txt`: `c19bb7aab3a8545fe6a5dfa93cfe2104e09df016`

The Python lock hash records the 2026-11-15 OpenTelemetry patch above.
All ten hashes moved for the 2026-10-23 refreshes recorded above, and
before that for the 2026-10-17 refreshes. Before
that the Go hashes moved for the 2026-09-18 Go refresh, and the two web hashes
for the 2026-09-18 Admin UI refresh, before
that for the 2026-09-11 Admin UI refresh, before that for the 2026-09-05
seven-direct-package Admin UI refresh, and before that for the nine-package
Admin UI bump,
and before that only
for `chore(release): v0.2.0`, again for `v0.3.0`, again for `v0.4.0`, and again
for `v0.5.0`, `v0.6.0`, `v0.7.0`, `v0.7.1`, `v0.8.0`, `v0.8.3`, `v0.8.4`, `v0.8.5`, `v0.9.0`, `v0.9.1`, `v0.9.2`, `v0.10.0`, `v0.10.1`, `v0.11.0`, `v0.12.0`, `v0.12.1`, `v0.12.2`, `v0.13.0`, `v0.14.0`, `v0.15.0`, `v0.16.0`, `v0.17.0`, `v0.18.0`, `v0.19.0`, `v0.20.0`, `v0.22.0`, `v0.22.1`, and now `v0.22.2`, each of which bumped the
`version`
field in both files and changed nothing else.
The inventory above includes the 2026-10-30 version updates and the
test-only Anthropic SDK license changes from MIT to Apache-2.0. The gate hashes whole files
rather than dependency sections, which is the right trade: it cannot be talked
out of noticing a change, at the cost of occasionally flagging one that carries
no dependency in it.

CI also runs `govulncheck`, npm audits, bundle scanning, repository notice
checks, and artifact SBOM generation. Those checks complement license review;
none individually replaces it.
