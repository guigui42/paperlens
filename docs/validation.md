# Validation record

All fixture documents and published browser artifacts are fictional or blank
landing pages. Private deployment checks and credentials are kept out of this
public record. Hosted relevance evaluations use only the synthetic archive.

## Verified locally

- Go 1.27.3 compilation, deterministic contracts, `go vet`, configured
  golangci-lint 2.15.0, and race-detector tests.
- Paperless 3.3, 3.4.2 and 3.5.0 API v10 contract source checked for query/filter
  parameters, metadata pagination, upload UUIDs, and paginated ingestion tasks.
  HTTP fixtures cover denied authentication, rate limiting, redirects,
  malformed/bounded responses, filters, upload multipart data and task IDs.
- Search fixtures cover exclusions before AI, unretrieved/fabricated IDs,
  quote validation, immutable hard filters, date intent, accent folding,
  call/excerpt budgets, deduplication, fallback, cancellation and strict JSON.
- Browser-scoped jobs and receipts, same-origin/Host/CSRF checks, safe rendering,
  preview/download, upload MIME validation, duplicate handling, restart recovery
  and bounded queues.
- Runtime-root ownership, atomic browser-key publication, force-stop on failed
  runtime shutdown, one-call candidate reuse, normalized OCR source offsets,
  late cancellation, error-target preservation and polling synchronization have
  focused regression coverage. The approved Lax cookie policy is checked with
  a synthetic external-dashboard receipt navigation; Origin/CSRF rejection
  coverage remains unchanged.
- 16 Playwright checks pass using installed Chrome, with desktop and mobile
  emulation. Actual vendored HTMX 4 and Alpine CSP run under the application's
  CSP. Checks include keyboard search, theme, filters, cancellation, errors,
  empty/excluded results, preview/download and upload outcomes.
- Go SDK 2.0.6 with its bundled runtime 1.0.119, loaded in-process, works for
  runtime start, status, restricted-session creation, actual runtime tool-list
  inspection, application-tool invocation, forbidden-tool rejection, cancelled
  and normal disconnect, and verified removal of each session's directory,
  with several sessions on one runtime and the runtime still answering after
  each. Only the three application tools are offered. No inference credential
  was supplied to these lifecycle checks. Hangs in disconnect and liveness
  pings are bounded on the wall clock and end the process.

The SDK 2.0.16 bundle pin comes from
[its `copilotCliVersion`](https://github.com/microsoft/copilot-sdk/blob/go/v2.0.16/nodejs/package.json).
Session creation still requests manual permission mode and refuses inference
unless the runtime confirms that mode. Earlier releases used SDK 1.0.31 with a
separately installed CLI 1.0.109 in one process per search; the sections below
that name CLI 1.0.109 record results from that pairing.

The initial deterministic race-test coverage was 89.3% for the Paperless integration and
85.9% for search. Web handlers are 76.1%; configuration is 90.9%. Runtime-dependent
checks run separately from the ordinary test suite, so ordinary SDK-adapter
coverage is not a claim that the credential-dependent inference path was tested.

## Linux and container validation

[Current CI runs](https://github.com/guigui42/paperlens/actions/workflows/ci.yml)
track the Go/race/vet/lint/evaluation/browser job and the Linux amd64 container
job. Select the run whose head commit matches the revision under review rather
than treating a historical run as evidence for newer code. The container job
builds the image, checks UID 10001, uses a read-only root, runs the restricted
SDK smoke command and checks its runtime version, checks health and readiness,
verifies that no search directory remains, and runs the shared-runtime tests
against the bundled runtime in the build stage.

The first container runs exposed two real packaging constraints, both fixed:
the runtime needs a writable home, and its extracted native library cannot
load from a `noexec` tmpfs. The final configuration gives the runtime a dedicated
`exec` tmpfs while upload temporary storage remains on a separate `noexec` mount.

## Shared in-process runtime (SDK v2)

Before moving to one shared runtime, v0.5.0 (one CLI process per search) was
compared with SDK 2.0.6 sharing one in-process runtime (each search a session)
and SDK 2.0.6 with one runtime process per search. Each ran in the production
container shape (read-only root, UID 10001, `/runtime` exec tmpfs, 2 GiB, 256
pids) on Docker Desktop linux/arm64, through `cmd/bench` on the synthetic demo
archive with real inference (`gpt-6-luna`, low effort), interleaved, 20
searches per run, two runs each, sequential and 2 concurrent.

| | v0.5.0 | Shared runtime | Process per search, SDK 2 |
|---|---|---|---|
| Ranked and correct | 79/80 | 80/80 | 80/80 |
| p50 / p95, sequential | 7.2 s / 9.0-10.7 s | 2.9 s / 4.7 s | 5.2-5.6 s / 7.0-7.4 s |
| p50 / p95, 2 concurrent | 7.2-7.7 s / 9.0-10.1 s | 2.8-3.3 s / 3.8-5.8 s | 5.1 s / 5.8-6.9 s |
| Session setup / cleanup (p50) | 0.8 s / 0.9 s | 25 ms / 9 ms | 0.8 s / 18 ms |
| Memory peak, 2 concurrent | 575 MiB | 517-537 MiB | 627-643 MiB |
| Memory at rest after the run | 275 MiB | 450-505 MiB | 485-546 MiB |
| pids peak, 2 concurrent | 105 | 45 | 66 |

A 200-search soak on the shared runtime, two concurrent with every seventh
search cancelled mid-request, ranked 171 of 171 completed searches correctly,
left no session directories, and kept memory, file descriptors and threads at
the level of 20-search runs. AI credits per search were the same for all three
(about 0.011). Not covered: a native runtime crash, which by design ends the
process; Linux amd64 hosts; and private archives.

Reproduce with the benchmark image (it embeds the runtime and needs a Copilot
token in the environment; queries are synthetic):

```sh
docker build --target bench -t paperlens-bench:v2 .
COPILOT_GITHUB_TOKEN=... scripts/bench-runtime.sh ./bench 2 "paperlens-bench:v2:shared" "-rounds 2 -c 2"
```

## Shared remote runtime (opt-in)

Remote mode was validated credential-free against the official
`copilot-runtime --server` from
[runtime 1.0.119](https://github.com/github/copilot-cli/releases/tag/v1.0.119)
(`github-copilot-1.0.119-<platform>.tgz`, verified against the release
`SHA256SUMS.txt`), on loopback with a random connection token and the
production flags (`--session-idle-timeout 300 --log-level error
--no-auto-update --no-auto-login --auth-token-env COPILOT_GITHUB_TOKEN`), with
no GitHub credential. [CI](../.github/workflows/ci.yml) runs the same check on
linux-x64 through `scripts/remote-runtime-test.sh`; it was also run locally on
darwin-arm64.

| Scenario | Result |
|---|---|
| Connect, wrong token | Rejected with `AUTHENTICATION_FAILED` (JSON-RPC -32002) |
| `runtime-check` (binary, remote) | Restricted session, three-tool surface, application tool runs, `bash` refused, deletion confirmed by the server, ping afterwards |
| Two searches through `Begin`/`Rank` | Session created with a client-assigned `paperlens-*` ID, manual permission mode confirmed, tool list verified, prompt persisted on the server, inference fails without a credential, session deleted; AI stays on and the server lists no Paperlens session |
| Client killed mid-session (`SIGKILL` after its prompt persisted), Paperlens restarted | Startup reconciliation closed and deleted the orphan before enabling AI |
| Connection dropped after `session.create` reached the server, before the reply | Search fell back; the session the server created was deleted over the reconnected transport; AI on afterwards, nothing left |
| Server killed and restarted with the same home (holding a persisted orphan) | AI disabled within one liveness interval, searches refused with the "temporarily unavailable" notice, process kept running; after restart AI recovered without a redeploy and the orphan was removed |
| Full binary with a Paperless stub, runtime killed then restarted | `health` showed `ai: enabled (remote runtime)`, then `ai: disabled (remote runtime reconnecting or reconciling)` with `/readyz` still ready, then enabled again after the backoff reached the restarted server |

What the runtime does, as observed on 1.0.119:

- Client-assigned session IDs are honoured. `session.delete` works on a live
  session, on one whose client disconnected, and on one created without any
  turn. Deleting an unknown or already-deleted ID returns `Session file not
  found for <id>`.
- Prompts and tool results are written to the session's `events.jsonl` on the
  first turn; from then on the session is listed. Credential-free, a session
  without a turn was **not** listed, even with a name, although
  `session.getMetadata` found the named one. Paperlens therefore names each
  session with its ID, tracks the sessions it sent in memory and deletes them
  by ID, and only accepts "not found" as absence when metadata is empty and two
  listings 1.5 s apart do not show it. A session the listing cannot see after a
  Paperlens crash holds no prompt or document data (at most `session.start`) and
  is reaped by the server's idle timeout or restart.
- `sessions.close` is idempotent and disposes a session held by another (or a
  dead) connection; reconciliation calls it before deleting.
- After deletion the server keeps a 0-byte
  `session-state/.session-operation-locks/<id>.lock` per session. It holds no
  data and is ignored.
- The Go SDK reconnects a TCP client on the next call after the server comes
  back.

Limits of remote mode:

- Deletion is verified through the server's API only. Paperlens cannot inspect
  the server's disk, so on-disk removal of transcripts is no longer verifiable
  by Paperlens; it trusts the server, as it trusts it for session isolation.
- Prompts and excerpts cross plaintext TCP between containers, and the
  connection token grants the full runtime.
- Latency, memory and the contention test with other clients on the same
  server are measured on the deployment host, not here.

Reproduce:

```sh
bash scripts/remote-runtime-test.sh
```

## Synthetic relevance result

| Measure | Result |
|---|---|
| Answerable cases | 24 |
| No-match cases | 6 |
| Original synthetic lexical Hit@3 | 24/24 (100%) |
| Fake-agent pipeline Hit@3 | 24/24 (100%) |
| Correct no-match decisions | 6/6 |
| AI failures hidden as successful evaluation | 0 |

This is a deterministic contract check, **not an actual model evaluation** and
not evidence of an improvement over Paperless. Both baseline and fake-agent
pipeline meet the threshold on these fixtures. The report includes limits and
elapsed time. Run `go run ./cmd/evaluate -live` with an explicitly configured
server identity to evaluate actual inference on synthetic data.

## Hosted synthetic relevance result

A subsequent real hosted evaluation used `gpt-6.1-sol` through the then-pinned
SDK 1.0.28/CLI 1.0.105 pair. It completed all 30 cases in 454.18 seconds:

| Measure | Result |
|---|---|
| Answerable Hit@3 | 24/24 (100%) |
| Correct no-match decisions | 6/6 |
| Keyword fallbacks | 0 |
| Original synthetic lexical Hit@3 | 24/24 (100%) |

This run used a real model, not the deterministic fake agent. IDs and quotes were
validated by the production search engine. Limits remained six search calls,
100 unique candidates, 12 excerpts and 8,000 characters per excerpt. The runtime
directory was empty afterward, including session transcripts and logs.

The fixture baseline also scores 100%, so this result does not demonstrate
improvement over a real Paperless index or measure private-archive recall.

The latest stable pair, **SDK 1.0.31 / CLI 1.0.109**, was then evaluated with the
same `gpt-6.1-sol` model and all 30 synthetic cases. It scored 24/24 answerable
Hit@3, 6/6 correct no-match decisions and zero fallbacks in 485.18 seconds.
Manual permission mode was confirmed before inference, and the isolated runtime
directory was empty afterward. This is a new hosted run, not a relabelled result
from the previous runtime pair; the same synthetic-baseline limitations apply.

## Hard synthetic set and relaxed queries

Paperless full-text search only returns documents containing every query word,
so "latest facture" or a word the document never uses returns nothing. The
original synthetic archive scores any matching word, which hid this. `-set hard`
adds 17 fictional cases (14 answerable, 5 of them holdout; 3 no-match) under a
simplified all-words proxy: each query word must start a document word. It
approximates stemming but is not Paperless's Whoosh index (no stopwords, field
queries or real analyzer; result order comes from the demo scorer), so "plain
keyword search finds none of the answerable documents" holds for the proxy,
not necessarily for a real index. The same agent that designed the change
wrote these cases, so they are development evidence, not an independent test.

Relaxed queries (Paperlens retries without filler words and with the longest
distinct words alone, keeping at least two searches for the model) plus a
prompt that explains the all-words rule were compared with the previous
pipeline in six interleaved live pairs, `gpt-6-luna` at low effort, CLI 1.0.109:

| Measure | Before | After |
|---|---|---|
| Hard dev Hit@3 (of 9), range | 2–7 | 9 |
| Hard holdout Hit@3 (of 5), range | 0–3 | 4–5 |
| Correct no-match decisions | 3/3 every run | 3/3 every run |
| AI credits per search, mean | 0.0346 | 0.0350 |
| Latency per search, p50 / p90 | 8.9 s / 10.3 s | 7.7 s / 11.2 s |

On three labelled queries from a separately authorized real archive, the
previous pipeline found none in every run; this one found 1 of 3 in five of
six runs. The queries and documents are not published. A
pre-registered guard of zero keyword fallbacks was missed once (1 fallback in
six runs, against 3 for the previous pipeline on the same query).

All-caps query tokens of 2 to 6 characters (at most three; tokens with digits
or in an all-caps query only up to 3 characters) are then passed to the model
as `possible_acronyms`, a hint it may reject for ordinary words. The prompt
requires a search with the spelled-out form before answering from prefetched
excerpts, within the remaining searches. In six interleaved live pairs on 8
real-archive queries, Hit@3 went from 3–4 to 5–7 per run (median +2.5). The
hard synthetic set stayed at 9/9 dev (once 8/9) and 3/3 no-match; AI credits
per search rose about 9% and p50 latency 6%.

Limits of this evidence:

- Five of the 8 queries were chosen because they contained an acronym the
  document spells out: they were proposed from the archive by the agent and
  confirmed by the owner. The result shows the targeted failure is fixed, not
  how search behaves across typical queries.
- The 2 queries labelled holdout were seen in a diagnostic run before the
  change was designed, so they are development cases.
- The six runs repeat the same 8 queries. They measure run-to-run variation,
  not coverage.
- The pre-registered guard "no more keyword fallbacks than before" failed:
  7 against 6. The change was kept for its Hit@3 gain, as a stated trade-off.
- After these runs, review fixes changed behavior without a new live
  measurement: a model search can now fetch the full page of a query that a
  relaxed retry truncated, retries keep the original query's excerpt window,
  retries never take the slots reserved for model searches (smaller retries
  with small candidate budgets), retries keep the user's accents (folding is
  only used to drop filler words), a no-match answer is marked non-exhaustive
  when a truncated retry was never fetched in full, and the acronym hint is
  capped and phrased as optional. Deterministic tests cover each fix.

An independent set of unseen queries is needed for broader claims.

Some searches still fall back to keyword results because the model's quote or
document choice fails evidence validation. `-set hard` and `-private` reports
classify the reason per case (`reject`) and separate documents Paperless
returned, documents shown to the model, and excerpts it read, without logging
any content.

## In-app WebKit origin regression

The real in-app browser reproduced a rejected HTMX submission at the correct
canonical origin. With HTMX 4's `mode: same-origin` fetch and
`Referrer-Policy: no-referrer`, WebKit sent `Origin: null`, no Referer, and
`Sec-Fetch-Site: same-origin`. Host matched the configured origin.

`Referrer-Policy: same-origin` fixes the legitimate request without admitting
opaque or foreign origins and still suppresses cross-origin referrers. The
actual in-app frontend now passes search/poll and cancellation. An empty-file
upload form reaches backend validation and is rejected before any Paperless
upload. Regression tests retain strict Origin, Host and CSRF checks; normal
Playwright runs also assert the browser policy header.

## Review regression coverage

Additional synthetic tests cover missing/renamed/partially resolved exclusion
policies, normalized names, unknown tag metadata, and rechecking the policy after
metadata changes. They assert that the agent is never called when the policy
cannot be resolved.

Teardown tests distinguish recoverable session RPC failures from unconfirmed
runtime shutdown or state removal. They check redacted stage diagnostics, the
distinct disabled-AI notice, a bounded unresponsive disconnect, and cancellation
cleanup against the actual pinned CLI without credentials or inference.

Metadata tests cover a cancelled waiter during network refresh, coalesced
concurrent refreshes, and refusal to reuse expired metadata after failure.
HTTP/job tests cover stable labels without poll-time metadata calls, huge/invalid
page numbers, completed-history eviction, capacity retained during cancellation
cleanup, shutdown admission rejection, and full-page non-HTMX upload navigation.

## Unverified boundaries

- Model behavior outside the 30 synthetic cases, exhaustive prompt-injection
  resistance and relevance on private archives are not established by this run.
  Each deployment must verify its own identity, entitlement and model policy.
- Live ingestion was intentionally not exercised by uploading a real file.
  Upload outcome/restart/duplicate handling is covered by deterministic fixtures.
- Release images are smoke-tested on native Linux amd64 and arm64 in Actions.
  Local Docker ARM64 smoke tests additionally verify the exact bundled runtime.
  These credential-free checks establish runtime and container behavior, not
  private-archive relevance or a user's model entitlement.
- Real household search recall requires a separately authorized evaluation.
  No private archive documents or URLs are included in fixtures or artifacts.

## Reproducible runtime check

The SDK 2.0.16 bundler pins runtime 1.0.129 and verifies the downloaded release
against its `SHA256SUMS.txt`; the Docker build then compares the generated
bundle file with the committed pin. The shared-runtime tests need the bundled
runtime, so run them in the build stage:

```sh
docker build --target build -t paperlens-build .
docker run --rm -e PAPERLENS_TEST_RUNTIME=1 paperlens-build \
  go test -count=1 -run SharedRuntime ./internal/copilot
```

The browser installer stalled after downloading Chromium in this environment.
It was stopped, and the full suite was run successfully through Playwright's
supported installed-Chrome channel. No application behavior was stubbed in the
browser.
