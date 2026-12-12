# Paperlens

A search-first frontend for Paperless-ngx. Describe the document you remember,
refine the search with hard filters, and open the evidence behind each result.
Go, `html/template`, HTMX 4, Alpine CSP, and the GitHub Copilot SDK. No frontend
build, CDN, vector database, archive replica, or chatbot.

**LAN/VPN only. There is no login. Every visitor can access documents visible to
the configured Paperless account.** Host checks and browser cookies are not
authentication. Do not expose this service publicly.

The browser-scoping cookie uses `SameSite=Lax` so top-level links from dashboards
or saved receipts retain their identity. It is not authentication; every
mutation still requires the exact canonical Origin and a valid CSRF token.

The browser policy is `Referrer-Policy: same-origin`: it sends no referrer to
other origins while keeping same-origin fetches compatible with WebKit's
`Origin` handling. Explicit missing, opaque (`null`) and foreign origins are
still rejected on every mutation, even when Referer or fetch-metadata headers
claim same-origin. A valid CSRF token is required separately.

## Try the fictional archive

Requires Go 1.27. No Paperless service, Copilot credentials, or model usage:

```sh
go mod download
PAPERLENS_DEMO=true go run ./cmd/paperlens
```

Open [localhost:8080](http://localhost:8080). Try “latest home insurance
certificate”, “facture électricité septembre”, or “washing machine warranty”.
Demo mode is visibly labelled and uses keyword retrieval, not a fake AI claim.
Demo uploads are in memory and disappear when the process restarts.

## What works

- Submitted-query search with staged progress, cancellation, bounded queues,
  explicit keyword-only mode and labelled AI fallback.
- Each search has a reloadable URL (`/?q=…&mode=ai|keyword` plus any
  filters). Opening or reloading it reruns the search through the normal
  CSRF-protected POST; a plain GET never starts a job. Back/Forward restores
  the search form without rerunning it, so it does not start another billable
  AI search. Invalid links show the restored form with an error instead of running.
- A "Recent searches" list keeps the last 10 distinct searches privately in
  this browser's `localStorage` (never on the server), newest first, with a
  Clear history button. Reopening one runs it again and can use AI credits again.
- Each result shows the AI credits it used, as reported by Copilot
  (`totalNanoAiu` ÷ 10⁹). Keyword-only searches show 0. If billing data is
  missing or incomplete, Paperlens says "unavailable" or "at least … (partial
  report)" rather than guessing; amounts depend on your Copilot plan reporting.
- Live Paperless retrieval, French/English query expansion through Copilot,
  rank-based deduplication, bounded excerpts and strictly validated result IDs
  and quotes. Titles, dates, actions and URLs always come from Paperless.
- After an AI search, "Show N other candidates" lists every retrieved document
  the AI did not select, as unverified keyword matches from the same snapshot.
  It makes no extra Paperless or AI calls, so a document the model missed is
  still one click away.
- Immutable issue-date, correspondent, type, tag and scalar custom-field
  filters, including a Person field if the archive defines one. Text, select,
  date, boolean, integer, float and URL fields support exact matching. Select
  options are listed with their labels. Monetary and document-link fields are
  deliberately not offered as scalar filters.
- Lazy-loaded document thumbnails directly in compact search results. Select a
  document title or thumbnail to see its full matched excerpt and PDF or PNG/JPEG
  preview without leaving your search. Full preview files load only on expansion
  and are removed on collapse; the title is the single keyboard preview control,
  and "Open full page" retains access to the standalone viewer.
- Thumbnails and previews use a same-origin, MIME-checked proxy with a 2 MiB
  thumbnail limit and a 32 MiB full-document limit. Paperless's WebP thumbnails
  are supported; archived PDFs are used for full previews when available.
  Missing thumbnails or failed inline previews leave the document actions
  available. Other formats offer download/open in
  Paperless. Embedded PDF display depends on the browser, especially on mobile;
  download or open in Paperless if the viewer cannot display the document.
- Manual single-file uploads with type/extension/size checks and restart-safe
  ingestion receipts. Uploads are never an AI tool.
- Keyboard and mobile layouts with neutral-gray light/dark themes and muted-blue
  accents across search, uploads, receipts, and previews. Local vendored scripts
  and a CSP without `unsafe-inline` or `unsafe-eval`.
- Installable on iPhone and Android home screens, with an offline notice. The app
  never caches documents; only files you download stay on the device. See [Install on your phone](#install-on-your-phone).

No existing-document edits, deletes, tagging, scanner control or deployment of
your Paperless stack.

## Connect your archive

1. Create a **dedicated, non-superuser Paperless identity**. Grant view access to
   documents and metadata (tags, correspondents, document types, custom fields),
   add-document permission for manual upload, and view-task permission. Grant
   object-level access only to the intended shared archive. Do not reuse your
   administrator token. Paperless v10 restricts non-staff task visibility to the
   identity's own tasks and unowned tasks.
2. Verify the LAN/VPN or authenticated reverse-proxy boundary. Set one canonical
   origin with the exact scheme, hostname and port. The proxy must preserve that
   Host. Paperlens does not trust forwarded Host headers.
3. Configure the token through an environment variable or a mounted secret file.
   The app reads exported environment variables, not `.env` files automatically.
4. Confirm the configured instance's installed ingestion parsers before setting
   `PAPERLENS_UPLOAD_TYPES`. If unset, uploads are disabled. The allowlist supports
   PDF, PNG, JPEG and TIFF; optional Office/HTML parsers are not assumed.

Keyword-only example, with entirely fictional configuration:

```sh
export PAPERLENS_LAN_ONLY=true
export PAPERLENS_ORIGIN=http://localhost:8080
export PAPERLESS_URL=http://paperless.example:8000
export PAPERLESS_TOKEN_FILE=/absolute/path/to/paperless_token
export PAPERLENS_AI=false
export PAPERLENS_UPLOAD_TYPES=pdf,png,jpg,jpeg
go run ./cmd/paperlens
```

Paperlens does not pin Paperless application versions. Every request asks for
**API v10** through the `Accept` header, so Paperless rejects requests if a
future release drops that API version. At startup, Paperlens also checks the
OpenAPI schema for every required document filter and reads metadata. A missing
filter fails closed rather than silently dropping it. Tested against Paperless
3.3.x, 3.4.2 and 3.5.0.

Metadata pagination is rebuilt from the expected next page number and fixed
page size against the configured origin. If a reverse proxy advertises HTTP
links for that same host and metadata route, Paperlens still sends HTTPS when
HTTPS is configured. Other hosts, routes, credentials, query parameters, page
jumps and redirects remain rejected.

References: [Paperless API](https://docs.paperless-ngx.com/api/),
[3.3 filter definitions](https://github.com/paperless-ngx/paperless-ngx/blob/v3.3.0/src/documents/filters.py),
[3.4.2 filter definitions](https://github.com/paperless-ngx/paperless-ngx/blob/v3.4.2/src/documents/filters.py),
[v10 task serializer](https://github.com/paperless-ngx/paperless-ngx/blob/v3.3.0/src/documents/serialisers.py),
[API versioning](https://docs.paperless-ngx.com/api/#api-versioning).

## Enable Copilot

Paperlens uses a server-configured identity. Before enabling a shared interface,
verify that the identity has access to Copilot and the chosen model, and that
your intended usage complies with the applicable subscription and organization
policies. **Successful token authentication is not proof that sharing a
subscription through an app is permitted.** See the
[SDK authentication guide](https://github.com/microsoft/copilot-sdk/blob/go/v2.0.12/docs/auth/authenticate.md).

```sh
export PAPERLENS_AI=true
export COPILOT_GITHUB_TOKEN_FILE=/absolute/path/to/copilot_token
export COPILOT_CLI_PATH=/absolute/path/to/pinned/copilot
export COPILOT_MODEL=gpt-6-luna
export COPILOT_REASONING_EFFORT=low   # default; or medium, high, xhigh, max, default
go run ./cmd/paperlens
```

`COPILOT_REASONING_EFFORT` is only sent when the model lists that level;
otherwise the model default is used and a warning is logged once. `default`
always leaves the choice to the model.

`COPILOT_GITHUB_TOKEN` is also supported, but cannot be combined with its `_FILE`
setting. Paperlens does **not** reuse ambient `gh` credentials, your normal
Copilot home, repository instructions or installed MCP servers.

### Pinned runtime

| Component | Pin |
|---|---|
| Go SDK | `github.com/microsoft/copilot-sdk/go/v2 v2.0.12` |
| Copilot runtime | `1.0.125`, embedded by the SDK bundler, SHA-256 verified |
| Default model | `gpt-6-luna` at `low` reasoning effort, configurable and checked against the identity's model list |
| HTMX | 4.0.1 |
| Alpine CSP | 3.17.5 |

The runtime version is the
[SDK's own `copilotCliVersion`](https://github.com/microsoft/copilot-sdk/blob/go/v2.0.12/nodejs/package.json).
The Docker build runs the
[SDK bundler](https://github.com/microsoft/copilot-sdk/blob/go/v2.0.12/go/README.md#distributing-your-application-with-an-embedded-github-copilot-cli),
which downloads the matching [runtime release](https://github.com/github/copilot-cli/releases/tag/v1.0.125)
and verifies it against the release's `SHA256SUMS.txt`. The generated file is
then compared with the committed pin in `internal/copilotbundle/pins/`, which
fixes the hashes the binary checks again when it extracts the runtime. The
binary therefore carries its runtime; no CLI install is needed. A local build
without the bundle needs `COPILOT_CLI_PATH` pointing at a matching runtime
package.

Dependency pins, image labels, bundle pins, smoke checks and release metadata
are checked together by a deterministic consistency test.

Check the runtime without credentials or model inference:

```sh
docker compose run --rm --no-deps paperlens runtime-check
```

This verifies the SDK handshake, the actual runtime tool list, tool
invocation, forbidden-tool rejection and session cleanup, and prints the
runtime version. It does not validate authentication or model quality.

### Shared remote runtime (optional)

By default Paperlens loads its own runtime in-process. To save memory when
other apps on the same host already run Copilot, it can instead attach to a
shared [`copilot-runtime --server`](https://github.com/microsoft/copilot-sdk/blob/go/v2.0.12/docs/setup/backend-services.md)
over TCP. Remote mode is opt-in: with neither setting below, nothing changes.

| Variable | Meaning |
|---|---|
| `PAPERLENS_COPILOT_RUNTIME_ADDR` | `host:port` of the shared server, for example `copilot-runtime:4321`. No scheme or path. |
| `PAPERLENS_COPILOT_RUNTIME_TOKEN_FILE` | File holding the server's `COPILOT_CONNECTION_TOKEN`. |

Set both or neither; one alone is a startup error. In remote mode:

- The server holds the GitHub credential. `COPILOT_GITHUB_TOKEN[_FILE]` is not
  required and is never sent, so you can keep it configured for an in-process
  rollback. `COPILOT_CLI_PATH`, the bundled runtime and `PAPERLENS_RUNTIME_DIR`
  are unused: nothing is extracted and the `/runtime` tmpfs stays empty.
- The server must run the pinned runtime version (`1.0.125`); the protocol is
  negotiated on connect and mismatches fail. Upgrade the server and Paperlens
  together.
- Each search is a session on the server named `paperlens-<random>`, with the
  same restricted tool surface, manual permission mode, pre-tool allowlist and
  per-session tool-list verification as in-process. Any of those failing over
  TCP fails the search closed. Session state lives in the server's home.
  Paperlens trusts the server to keep sessions of different clients apart.
- After a search, Paperlens disconnects and deletes the session. Deletion
  counts only when the server confirms it: the delete succeeds, or the server
  answers "not found", has no metadata for the session, and two listings
  1.5 s apart do not contain it. Transport errors never count.
- A runtime failure (connection lost, liveness ping failed, deletion not
  confirmed) **disables AI only**. Keyword search keeps serving and the process
  does not exit. Paperlens reconnects with backoff (1 s to 30 s), waits for
  in-flight searches to finish their own teardown, then reconciles: it closes
  and deletes every `paperlens-*` session left on the server and confirms none
  remain. AI turns back on only after a clean reconciliation. If sessions
  cannot be removed, AI stays off, the log says an operator must restart
  `copilot-runtime`, and Paperlens retries every minute. The same
  reconciliation runs at startup before AI is enabled.
- Run one Paperlens instance per runtime server: reconciliation removes every
  `paperlens-*` session it finds.

`paperlens health` prints the AI state (`ai: enabled (remote runtime)`,
`ai: disabled (...)`); `/readyz` is unchanged. `runtime-check` uses the remote
server when both settings are present, without touching a running server's
searches.

Trade-offs you accept with a shared server: prompts and document excerpts
cross plaintext TCP between containers; anyone holding the connection token
gets the full runtime (shell and file tools, the server's GitHub credential),
because the restricted mode is chosen by the client; transcripts live on the
server until deletion, so Paperlens can confirm deletion through the server's
API but cannot check its disk; and one runtime outage removes AI from every
attached app. Keep the server on an internal network with no published ports.

## Data flow and limits

The original query is searched in Paperless first. Go then reads excerpts for
up to three of the likeliest eligible candidates (always leaving at least two
excerpt reads for the model) and sends them, with the original candidates'
metadata, in the first prompt as JSON data. When that evidence answers the
query the model replies without any tool call. Otherwise it can call only
`lookup_metadata`, `search_documents`, and `read_document_excerpts` (several
IDs per call). Go enforces all hard filters, budgets and exclusions, regardless
of model output. In AI mode the original query fills at most three quarters of
the candidate pool, so later expansions can still add new documents.

Paperlens hosts **one** Copilot runtime in its own process
([in-process transport](https://github.com/microsoft/copilot-sdk/blob/go/v2.0.12/go/README.md#in-process-transport)), loaded at
startup. Each AI search is a session on that runtime with its own working and
config directory, `PAPERLENS_RUNTIME_DIR/search-*`, which holds the session's
transcript and is removed after the search. The runtime library (about 210 MB)
is extracted once into `PAPERLENS_RUNTIME_DIR/home/cache`. In Docker that
directory is tmpfs, so the extracted runtime uses about 210 MB of the
container's memory, and the loaded runtime about 200 MB more. Anyone who can
write the runtime directory can alter the extracted runtime, so keep it private
to the Paperlens user, as with the binary itself.

Session setup takes about 25 ms and cleanup about 10 ms. Before a search's
original Paperless query returns, Paperlens already claims its session
directory and checks the model, so the first search after startup overlaps any
remaining runtime load with the request. A claim that is never used (Paperless
error, cancellation) is still released with the same checks.

The model list is cached for up to 10 minutes per process and cleared on any
session or inference failure. It is capability metadata only.

Each search logs stage timings and counts (`search timing`, `copilot timing`,
`search job finished`): Paperless, prefetch, runtime start, model list,
session setup, inference, cleanup, queue wait, model calls, tool calls and
token usage. Query text, titles and OCR are never logged.

By default, documents tagged **`Export financier`** never enter model tool results, prompts
or transcripts. They remain visible as explicitly labelled, non-AI keyword
results. Keep that tag on the documents you want excluded. The policy uses
metadata observed for the retrieval snapshot, not an archive-wide content scan.

`PAPERLENS_EXCLUDED_TAGS` can specify a comma-separated replacement list of
required privacy-tag names; it defaults to `Export financier`. Keep the
financial-export tag in that list unless you explicitly rename the policy.
Names match case/accent-insensitively with surrounding/repeated whitespace
normalized. Every required name must resolve. Missing or renamed tags produce
an explicit keyword fallback without calling the model, with a warning on the
landing page and at startup. The policy is rechecked for each search against
the current metadata snapshot. Documents containing unknown tag IDs are also
kept out of AI until metadata is refreshed.

Searches are not exhaustive. Missing OCR, an absent lexical overlap, truncated
Paperless pages, and the configured budgets can all hide a relevant document.
The UI reports limits rather than inventing a total across overlapping queries.
An exact supported quote is necessary for an AI result, but evidence grounding
does not guarantee that the model's relevance judgement is correct.

| Bound | Default / maximum |
|---|---|
| Paperless search calls per job | 6 / 6, including the original query |
| Unique candidates | 40 / 100 |
| Excerpt-bearing documents, including prefetched | 6 / 12 |
| Characters per excerpt | 2,500 / 8,000 |
| Search deadline | 90 seconds / 3 minutes |
| Concurrent searches | 2 / 8 |
| Additional queued searches | 4 / 16 |
| In-memory search snapshots | 64, kept up to 10 minutes; oldest completed snapshots evicted when full |
| Upload file size | 20 MiB / 100 MiB |
| Concurrent uploads | 2 |
| Upload receipts | 200, expire after 24 hours |
| Metadata cache | 5 minutes, at most 2,000 items per vocabulary; one bounded refresh at a time |

Metadata refreshes do not hold the cache mutex during network requests, and
waiting callers can cancel independently. Failed refreshes never silently
return expired privacy metadata. Result polling uses the vocabulary captured
with its search snapshot, so it performs no metadata requests and labels remain
stable. Completed history cannot block new searches while execution capacity is
available. Invalid or oversized page numbers explicitly show the first page.

Recent/newest intent protects strong title/filename relevance from newer
incidental OCR matches. A year mentioned in a query is not automatically
converted into an issue-date filter.

This section describes the default in-process runtime; see
[Shared remote runtime](#shared-remote-runtime-optional) for remote mode.

Each AI search gets a private session directory and conversation on the
shared runtime. Empty-mode defaults, an explicit allowlist, runtime tool-list
verification, pre-tool hooks and denied permission requests prohibit
shell/filesystem/web/MCP/delegation. After a search the session is disconnected
(aborted first on cancellation) and its directory, including the transcript, is
removed and verified gone. Teardown errors are logged by stage without raw
error payloads. A failed abort followed by a confirmed disconnect affects only
that search. A disconnect that fails or hangs, or state that cannot be verified
as removed, marks AI unavailable and makes Paperlens drain and **exit**
non-zero, so Docker restarts it. A background ping does the
same after three consecutive failures. Paperlens chooses each session ID before
creating it; a session whose creation never returned is reaped by the runtime's
5-minute idle timeout. A dedicated runtime root is exclusively locked before
orphan cleanup at startup, including keyword-only startup. A second process
must use a different runtime directory; it cannot sweep another server or
evaluator's active sessions.

Sharing one runtime has trade-offs compared with a process per search. A native
runtime crash takes the whole server down until it restarts, keyword search
included. The runtime's process-wide caches (its user cache and a search-tool
cache under `PAPERLENS_RUNTIME_DIR/home`) outlive individual searches until the
next restart, when startup removes them. The runtime receives the process
environment, so before loading it Paperlens removes credentials and
`OTEL_*` exporter settings from that environment and passes the Copilot token
explicitly.

Only the signing key and bounded receipts persist in app storage. Queries,
document snippets and results live in memory until snapshot expiry; no search
history is written server-side. Search URLs contain the query and filters, so
they appear in browser history, bookmarks and any reverse-proxy access logs;
the recent-searches list stores the same URLs in the browser only. Logs do not include prompts/OCR/model answers or upstream
error bodies. The runtime's telemetry is disabled. Local cleanup does **not** revoke
data already processed by GitHub/model providers; review their applicable data
handling terms separately. For disk-backed local runs, deleted files are not a
secure erase. Docker uses a tmpfs runtime directory.

## Upload recovery

`POST /api/documents/post_document/` accepts a file and returns a task UUID. HTTP
200 is **not** a stored document. Paperlens polls the v10 paginated task response,
using `status`, `result_data.duplicate_of` and `related_document_ids`.

- **Accepted/processing:** keep the receipt link or revisit Upload in the same
  browser. Closing the page does not resubmit the file.
- **Stored:** a successful task provided an actual document ID.
- **Duplicate/failed:** no new stored document is claimed.
- **Unknown:** a connection failed after dispatch, a restart interrupted
  dispatch, or Paperless returned an unrecognized result. Check Paperless's task
  list and archive **before uploading again**.

Reservations are fsynced before dispatch, repeated submissions reuse the receipt,
and upload forms expire with their receipt window. No non-idempotent request is
automatically retried. Temporary multipart files are removed after the request.
Receipts store browser scope, task/status/ID/timestamps, not filenames or OCR.
Deleting browser cookies loses the receipt association, not the document.
Without HTMX, valid submissions redirect to a full receipt page and validation
errors retain a complete upload page with a fresh form nonce.

## Docker / Compose

For released images and later Komodo deployment, use
[compose.release.yaml](compose.release.yaml) and the digest-pinned environment
asset from [GitHub Releases](https://github.com/guigui42/paperlens/releases).
The image embeds the pinned Copilot runtime; the Docker host needs no CLI install.
See [Docker releases and Komodo](docs/docker-release.md) for registry access,
secret files, updates, rollback and the Actions publication workflow.

For a local source build, see [compose.yaml](compose.yaml) and
[.env.example](.env.example). Copy the example
environment, supply `.secrets/paperless_token` and `.secrets/copilot_token`
locally, and protect those files. Container UID/GID 10001 must be able to read
mounted secret files. Do not commit them.

```sh
docker compose build
docker compose up -d
docker compose logs --tail=50
```

The example publishes only loopback, drops capabilities, uses a read-only root
filesystem, runs non-root, persists receipts/keys in `/data`, and uses tmpfs for
runtime state. `/runtime` needs the `exec` mount option because the bundled
runtime library is extracted and loaded there (unused in remote mode). Upload temporary storage remains on
the separate `noexec` `/tmp` mount. This permits the trusted runtime's native
library loading, not model shell/filesystem tools. Put a LAN/VPN reverse proxy
in front if needed, preserving the
configured Host. The example is not a household-stack deployment.

`/healthz` checks the HTTP process and reports the AI state in its body.
`/readyz` checks access to the metadata vocabulary (subject to its short
cache). Copilot failures degrade search rather than taking keyword search
offline.

## Install on your phone

Paperlens is an installable web app: it ships a
[web app manifest](https://developer.mozilla.org/en-US/docs/Web/Progressive_web_apps/Guides/Making_PWAs_installable),
home-screen icons and a small service worker. Install it from the exact address
in `PAPERLENS_ORIGIN`; other hosts are rejected.

- **iPhone (Safari):** open Paperlens, tap Share, then **Add to Home Screen**
  ([Apple guide](https://support.apple.com/guide/iphone/bookmark-a-website-iph42ab2f3a7/ios)).
  It opens full screen without browser bars, over HTTP or HTTPS.
- **Android (Chrome):** open Paperlens, then the menu, then **Install app**
  (or **Add to Home screen**). Chrome only offers a real install over HTTPS
  ([install criteria](https://web.dev/articles/install-criteria)); over plain
  HTTP you get a browser shortcut instead.

HTTPS matters because service workers only run in a
[secure context](https://developer.mozilla.org/en-US/docs/Web/Security/Secure_Contexts)
(HTTPS, `localhost` or `127.0.0.1`). Over plain LAN HTTP, Paperlens skips the
service worker and everything else still works. To get HTTPS on a private
network, put a [reverse proxy such as Caddy](https://caddyserver.com/docs/quick-starts/reverse-proxy)
in front, or use [Tailscale Serve](https://tailscale.com/kb/1312/serve), and set
`PAPERLENS_ORIGIN` to the resulting `https://` address.

The [service worker](https://developer.mozilla.org/en-US/docs/Web/API/Service_Worker_API)
caches only the app shell: stylesheet, scripts, icons and an offline notice.
It never stores the home page (it carries a CSRF token and archive metadata),
documents, thumbnails, previews, downloads, search results, upload receipts or
any form submission. Pages always come from the network first. Installing the
app adds no offline copy of your archive, but files you download, the Recent
searches list in `localStorage`, and anything the browser or OS keeps on its
own (such as app-switcher snapshots) still live on the phone. Offline, it shows
"You're offline" instead of a browser error. The cache is replaced on each
release. Open in Paperless links still open in the browser, outside the app.

The icons are generated from the header logo by `scripts/icons.sh`
(needs `rsvg-convert`); the PNGs are committed, so there is no build step.
The maskable icon keeps the logo inside the
[80% safe zone](https://web.dev/articles/maskable-icon).

## Development and validation

```sh
go test -race -coverprofile=coverage.out ./...
go vet ./...
golangci-lint run                 # config targets v2.15.0
go run ./cmd/evaluate             # fake-agent contract evaluation only
npm ci                           # browser-test dependency only
npx playwright install chromium
npm run test:browser
bash scripts/smoke-docker.sh
```

For an already installed Chrome, use
`PAPERLENS_BROWSER_CHANNEL=chrome npm run test:browser`.

The deterministic relevance corpus has 24 answerable and six no-match prompts.
It compares original **synthetic lexical** ranking with the complete pipeline.
The fake agent is not proof of AI performance or of real Paperless search recall.

An explicit live evaluation uses the same fictional archive and incurs model
usage. It never connects to `PAPERLESS_URL`:

```sh
PAPERLENS_DEMO=true \
  COPILOT_GITHUB_TOKEN_FILE=/absolute/path/to/copilot_token \
  COPILOT_CLI_PATH=/absolute/path/to/pinned/copilot \
  go run ./cmd/evaluate -live
```

The synthetic corpus scores 100% even with plain keyword search, so it cannot
show whether a search change helps. Two ungated modes report per-case results
(whether Paperless returned the expected document, whether the model was shown
it and read its excerpt, rank, Paperless calls, AI credits with whether
billing was complete, partial or unavailable, and why an AI ranking was
rejected) for iterating on relevance:

- `-set hard` uses fictional queries that keyword search misses under a
  simplified all-words proxy (each query word must start a document word). It
  approximates Paperless matching; it is not its search index. Some cases are
  marked `holdout` and are scored separately.
- `-private labels.json` runs your own labelled queries
  (`[{"query":"…","expected":123,"holdout":false}]`, `expected` required, 0 for no match)
  against the configured `PAPERLESS_URL`. Keep the file out of git, for example
  under `.state/`. With `-live`, matching document text is sent to Copilot, as in
  normal AI search.

Both modes work with the fake agent (free, retrieval only) or `-live`.

See [validation results and remaining boundaries](docs/validation.md) and the
[approved implementation plan](plan.md). UI prior art:
[scan-hub](https://github.com/guigui42/scan-hub#web-ui).
