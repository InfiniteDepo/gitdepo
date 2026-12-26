# Design: AI search, repository chat and semantic code search

Status: **design, reviewed by the owner** (#561, #562, epic #558). The owner's decisions are in section 5; nothing
here is built yet.

Two features share one base:

- **#561 AI search and repository chat:** the user asks a question, gitdepo runs the user's *normal* search, sends the
  question and the top results to an LLM the site admin chose, and streams back an answer that cites its sources.
- **#562 semantic code search:** files are cut into chunks at index time, each chunk gets an embedding vector from an
  embedding model the admin chose, and a "semantic" search option ranks code by meaning, alone or mixed with keyword
  search. AI search then uses the mixed ranking for better retrieval.

Both send repository content to an outside service, so both go through one provider layer that holds the admin's
settings, the outbound policy, the quota and the audit entries. Nothing is sent anywhere until an admin configures a
provider, and no repository content is sent before the fail-closed audit entry of slice 3 exists.

## 1. Provider layer (shared)

### Packages

- `modules/ai`: the interfaces, request and response types, and a **fake provider** for tests. No settings, no
  database, so indexers and tests can import it.
- `services/ai`: the stored provider settings, the HTTP client, the concrete providers, the quota, usage counting,
  masking and audit entries. Every call to a provider goes through `ai.Chat`/`ai.Embed` in this package; nothing else
  builds a provider client.

```go
// modules/ai
type ChatProvider interface {
	// Chat streams the answer; onDelta gets text as it arrives. The result carries the token counts the provider reported.
	Chat(ctx context.Context, req *ChatRequest, onDelta func(string) error) (*ChatResult, error)
}

type EmbeddingProvider interface {
	// Embed returns one vector per input, in order, all of Dimensions() length.
	Embed(ctx context.Context, inputs []string, kind EmbedKind) (*EmbedResult, error) // kind: document or query
	Dimensions() int
	ModelID() string // provider + model + dimensions; vectors of another ModelID are never compared
}
```

`ChatRequest` holds a system prompt, messages, `MaxOutputTokens` and the context documents as separate values (so
the audit and the citation check see what was sent). It has **no tools or function calling**: the model can only
write text, never fetch anything. The fake provider (`ai.NewFake`) records every request it gets, answers with a
fixed or scripted text, and makes deterministic embeddings (a hash of word tokens projected into a small vector
space), so a test corpus finds "retry upload" near `retryFailedUpload` without a model.

### Providers

| Provider | Chat | Embeddings | Notes |
| --- | --- | --- | --- |
| OpenAI-compatible (`/v1/chat/completions`, `/v1/embeddings`) | yes | yes | Covers OpenAI, Azure OpenAI's compatible endpoint, LiteLLM, and the self-hosted **Ollama** and **vLLM**. Streaming is SSE. |
| Anthropic (Messages API) | yes | no | Embeddings come from another provider. |
| Amazon Bedrock (Converse / ConverseStream, InvokeModel for embeddings) | yes | yes (Titan, Cohere models) | Requests are SigV4-signed; static keys or a web-identity token file, in-tree signer, no AWS SDK (decision 2). |
| Fake | yes | yes | Tests only; never offered in the admin form outside test binaries (`setting.IsInTesting`). |

Each provider is one file in `services/ai/provider_<name>.go` and is tested against an `httptest` server that
answers like the real API, as the vulnerability mirror and log shipping tests do. No test calls a real service.

### Settings

One dynamic setting, `ai.providers` (JSON), edited at **Site administration → AI**, applied like
`log_shipping.destinations` (`services/logshipping`):

- `enabled` (off by default), the **chat** provider and the **embedding** provider (each: type, model, base URL or
  region, credentials), `max_context_tokens`, `max_output_tokens`, `requests_per_hour` per user,
  `index_tokens_per_day` (embedding budget for indexing), `orgs_may_opt_out`, `embed_private` (off by default, decision 1),
  `audit_text` (off), and `plain_http_hosts`: the exact host names (or addresses) to which a key may go over plain
  `http` (empty by default), `allowed_orgs`/`allowed_teams` (empty = every signed-in user; decision 8),
  `price_input`/`price_output` per million tokens and an optional `monthly_cap` (decision 9), and the provider
  data-retention acknowledgement (decision 14).
- Credentials (API keys, Bedrock keys) are stored with `secret.EncryptSecret(setting.SecretKey, …)` and every
  decrypted value is passed to `log.RegisterSecret` when loaded; the same length limits as log shipping apply (8 to
  1024 characters), because a registered secret is redacted process-wide. A changed base URL needs the key again
  (`Save` refuses otherwise), so a stored key is never sent to a new host the admin didn't re-enter it for.
- The admin form never shows a stored secret; a field sent empty keeps the stored value.
- Saving records one audit entry per change: `ai.providers` is added to `selfAuditedKeys` (`models/system/audit.go`),
  so `SetSettings` leaves it out of its `admin.setting.changed`, and `services/ai` records `admin.ai.settings_changed`
  itself in the same transaction (fields that changed, `key_changed: true`, never a value). Its data keys are listed
  in `audit_model.Fields`, or they are dropped.
- A **Test** button sends one tiny fixed request to a saved provider and answers a status class (`ok`,
  `status 4xx/5xx`, `connection failed`, `timeout`), never the error text (it can hold a resolved IP), at most once
  per 5 s per pod. It is the only call slices 1 and 2 make; neither sends repository content.

### Endpoint validation

- Base URL: `http` or `https` only, a host, no userinfo, query or fragment; compared as raw text for the "key again"
  rule. Bedrock region: `^[a-z0-9-]+$`, and the host is built from it (`bedrock-runtime.<region>.amazonaws.com`).
- A credential is never sent over plain `http`, except to a host listed in `plain_http_hosts` (for a self-hosted
  Ollama or vLLM on the cluster network); otherwise `Save` refuses. Listing a host there doesn't allow it: the host
  policy below still decides.
- `CheckEndpoint` at save time refuses an address literal the host policy doesn't allow and the instance's own host
  (`setting.IsInstanceHost`, like `checkLoop`). As for log shipping, this is only an early answer: **the dial check is
  the real check**.

### Outbound requests (hardening)

- One `http.Client` per provider config, built in `services/ai/client.go`:
  - `DialContext: hostmatcher.NewDialContext("ai", hostList(), nil, nil)`, with the webhook host policy
    (`setting.Webhook.AllowedHostList`, default `external`), exactly as `logshipping.DialContext`, so the resolved
    address is checked at connect time (DNS rebinding is caught). A self-hosted endpoint on the internal network
    needs the admin to allow its host there, as for an internal webhook. An Ollama or vLLM server given as an IP
    address needs that address (or its range) in the webhook `ALLOWED_HOST_LIST`, since `CheckEndpoint` refuses an
    address literal the policy doesn't allow.
  - **No proxy** (`Proxy: nil`): through a proxy the dial check would only see the proxy's address, and
    `MatchHostName` never matches a host name against the default `external` builtin, so the real target would go
    unchecked. Provider calls never use a proxy (decision 6).
  - **No redirects:** `CheckRedirect` returns `http.ErrUseLastResponse`, so a credential header never follows a
    redirect anywhere; a 3xx is an error.
  - Timeouts: `hostmatcher.NewDialContext` has a fixed 30 s dial timeout, so the shorter connect limit (10 s) is a
    context deadline around the dial; TLS 10 s, response header 60 s, a whole embedding batch 2 min; a chat stream
    may run up to 5 min but fails after 60 s without a byte.
  - Response bodies are read through `io.LimitReader` (chat 1 MiB of text, embeddings sized for the batch).
- Provider error bodies are never shown to users or stored in the audit log; logs get a status code and a class.
- At most `2×GOMAXPROCS` provider calls run at once per process (`aiSlots`, like `searchSlots` in
  `modules/indexer/code/search.go`); past a short wait the request answers busy (web message, API 503 +
  `Retry-After`). Indexing uses its own smaller share so a reindex can't starve users.
- Besides `aiSlots`, each user may have at most 2 provider streams open at once, over every instance: a request takes
  one of the global locks `ai_stream_<user>_0` and `ai_stream_<user>_1` with `globallock.TryLock` (memory or Redis, as
  `[global_lock]` says) and holds it for the stream; the lock's context ends the stream if the lock is lost. A third
  request answers busy instead of waiting, so one user can't hold every slot.

### Masking before sending

Every text that goes to a provider (snippets, file chunks, issue titles, the user's question, client-sent history)
passes `ai.Mask` first: findings of `modules/secretdetection` (built-in and custom rules, as the secret scanner runs
them) and every `log.RegisterSecret` value are replaced by `[secret]`. A scan that can't complete (work budget) drops
the text rather than sending it unmasked (decision 10).

### Quota, rate limit, audit

- **Rate limit:** every AI route (web and API) carries the `heavy` class (`common.RateLimitHeavy` /
  `RateLimitAPIHeavy`) after its permission checks, as code search does.
- **Quota:** a table `ai_usage(user_id, hour_unix, requests, input_tokens, output_tokens, purpose)`; a request takes a
  slot with one conditional `UPDATE … SET requests = requests + 1 WHERE … AND requests < ?` (insert-on-conflict for
  the first of the hour), so the limit holds across instances without a lock and is never counted twice. Over the
  limit: web message, API `429` with `Retry-After` until the next hour. Token counts are added after the answer.
  Indexing uses `user_id = 0`, purpose `index`, with the daily token budget. The same table feeds the cost view.
- **Token identities:** an org, project or repository token acts as a synthetic doer per token, so each token would
  get a quota of its own. AI is refused for token identities and the Actions user (decision 11).
- **Who may use AI:** signed-in users only, never anonymous; when `allowed_orgs`/`allowed_teams` is set, only members
  of those organizations or teams (decision 8). The check runs in `ai.Chat`/`ai.Embed` before the quota slot, and the
  Normal/AI toggle is hidden for everyone else.
- **Monthly cap:** with `monthly_cap` set, the estimated cost of the month (from `ai_usage` and the prices) is checked
  before every request and every indexing batch; past it, chat and indexing stop until the next month (web message,
  API 429) and the admin page says so (decision 9).
- **Audit:** catalog entries (`audit_model.Actions`, phrases `admin.audit.action.<key>`):
  - `activity.ai.request`, recorded with `audit_model.Record` **before** anything is sent, and the request fails if
    it can't be written (fail closed: no code leaves the instance without a trace). Data: purpose (`search`, `chat`,
    `semantic_query`), scope (repository, owner or site), provider type and model, the repository IDs whose content
    was sent, the number of snippets.
  - `activity.ai.completed` through `RecordActivity` (fail open, it only adds facts): input and output tokens as the
    provider reported them, duration, status class.
  - Every new data key goes into `audit_model.Fields`. Strings there are capped at 255 bytes (`maxText`), so the
    prompt and answer text don't fit in the entry: with `audit_text` on they go to a separate table
    `ai_request_text(audit_id, repo_ids, prompt, answer)`, masked as above. Turning `audit_text` on or off is itself
    an audit entry.

### Stored prompt and answer text (`ai_request_text`)

- **Who reads it:** site administrators only, on the audit entry's page in the web UI. Auditors (`admin.AuditReq`)
  do **not** see it (decision 12); the page shows them that text was stored,
  not the text. A site admin may read private code anyway (`GetUserRepoPermission` gives them every repository),
  which is why reading the snippets here adds no access; it is still the sole reason the reader is restricted.
- **Not exported or shipped:** `GET /api/v1/admin/audit`, `admin audit export` (CSV and manifest) and the hash chain
  leave it out; it is not in the audit stream to log-shipping destinations (`ship-<id>-audit`, Loki, New Relic). The
  entry's data only says `text_stored: true`. The setting's help text says all of this.
- **Erase:** the rows that name a repository in `repo_ids` are deleted when that repository is deleted for good,
  moved to the trash, secret-purged (`backup-pull-requests-and-purge.md`), or its organization turns `ai.disabled`
  on; one `DELETE` by repository through a JSON/ID-list match, run in the same transaction as that change, or queued
  after it when the change can't take the extra work (purge). A restore from the trash doesn't bring them back.
- **Retention:** `PurgeBatch` (`models/audit/purge.go`) deletes the rows of the audit IDs it purges, by `audit_id`, in
  the same transaction, so text never outlives its entry.
- **Failure:** the request entry before sending is fail closed; writing the text after the stream is **fail open**
  (logged, counted in `WriteErrors`): the answer has already been shown, and the missing text is visible as
  `text_stored` absent.

## 2. Permissions: the LLM only gets what the user's search returns

The rule of `services/codesearch` stays the only rule, for AI search and for semantic search alike:

1. `codesearch.ReadableRepoIDs(doer, ownerID, reducer)` decides the repositories (trash, unit policy, org units, 2FA,
   token reducer, token identities), and the **engine searches only those** (`opts.RepoIDs`). An empty set searches
   nothing, never "all".
2. Every result is checked against the live permission (`liveReadable` → `GetUserRepoPermission[WithReducer]`), and a
   stale set triggers one more search with a fresh one, so totals and counts never include a repository the user
   can't read. Hidden = missing.

Changes this needs in `services/codesearch`:

- **A purpose.** `readableKey` gets a `purpose` field (normal, AI), so AI and normal sets never share a cache entry.
  For the AI purpose the set leaves out opted-out organizations' repositories (and private ones while
  `embed_private` is off, for semantic results), and `liveReadable` checks the same opt-out per result, because a
  repository can be transferred into an opted-out org within the cache's 30 s.
- **A repository-scoped entry point.** The repository search page calls `code_indexer.PerformSearch` directly
  (`routers/web/repo/search.go`) and `Search` takes only an owner. A `codesearch.SearchRepo(doer, repo, reducer,
  purpose, opts)` takes the route's permission as given, applies the opt-out and runs the same live check, so the
  repository AI and chat paths never call the engine themselves.
- **Raw text.** `PerformSearch` returns only highlighted HTML lines (`ResultLine.FormattedContent`); the plain text is
  dropped there. Slice 4 passes the raw lines of each kept chunk through (a field set only when the caller asks), so
  prompts are built from plain text, never from HTML.

For #562 the vector engine is one more engine behind `code_indexer.PerformSearch`: it gets `RepoIDs` and filters
**before** scoring (it never scores a chunk of another repository and then drops it), so ranking, totals and
language counts see only readable code, exactly as zoekt does.

For #561 the AI service never takes repository IDs, paths or text from the client. It calls `codesearch.Search` or
`SearchRepo` **as the user**, and builds the prompt only from what those calls return, after the live check. Further
rules:

- **Issues and pull requests.** The issue search API (`AllPublic: true`, only `FilterHiddenUnits`, async indexer) is
  not a safe source. The AI path builds its issue set like `ReadableRepoIDs` (`OrgUnitRepoCond` takes one unit type, so two
  conditions ORed: `OrgUnitRepoCond(…, TypeIssues)` OR `OrgUnitRepoCond(…, TypePullRequests)`, each result kept only
  for its own unit; `AllPublic` off, opt-out applied) and checks every result live with
  `CanRead(TypeIssues/TypePullRequests)` through the reducer. This is a separate slice (4b).
- **Token identities and scope.** `GET /search/code` refuses negative-ID doers with 403 at site and owner scope and
  allows them at repository scope; AI search follows the same split (and refuses them entirely until open
  question 11).
- **Org opt-out** (when `orgs_may_opt_out`): the org setting `ai.disabled` (web form and an API field on the org)
  removes the org's repositories from the AI purpose's set and from embedding; normal search is unaffected. Personal
  repositories have no opt-out; the site settings (`enabled`, `embed_private`) cover them (decision 13).
- **Client history is user input.** Repository chat sends earlier turns back; they are masked, counted against the
  context limit and never treated as retrieved content. Citations refer only to this turn's snippets.
- **Output rendering.** The answer is rendered as escaped text with a minimal Markdown subset (paragraphs, lists,
  code blocks): no images, no raw HTML, no autolinks and no links written by the model, also while streaming. An
  image URL injected through a public repository's text could otherwise carry private snippets out in the browser's
  request. Citations (`[1]`, `[2]`) are links the server builds from the snippets it sent (repository, path, lines).
- **No caching or sharing** of answers across users or requests.
- The answer page names the provider and model that answered (from the saved settings, not from the response).

### Routes

- API: `POST /api/v1/search/ai` and the repository form, registered through `mountRepoRoutes` so the project and ID
  forms exist and `TestRepoRouteParity` passes; `read:repository` scope, the token's reducer passed through as for
  `GET /search/code`. MCP gets no AI tool in this plan.
- The POSTs only read, so they go into `ArchivedOrgOpenRoutes` (`services/context/org.go`; archived orgs stay
  searchable) and
  `MaintenanceReadRoutes` (`routers/common/maintenance.go`; `TestMaintenanceAllowed` checks them).
- Streaming: the answer is flushed with `http.ResponseController` after each chunk, and the write deadline is renewed
  per chunk as `serveExport` does, so a client that stops reading frees its slot. The session writer
  (`common.sessionWriter`, `routers/common/middleware.go`) has no `Unwrap` on purpose and implements `Flush` and
  `SetWriteDeadline` itself; gzhttp and `context.Response` unwrap. Slice 4a tests that both reach the connection.

**Tests that prove it** (fake provider, which records everything it receives):

- a private repository with a marker string; a user who can't read it asks in AI mode at site, owner and repository
  scope: the marker is in no request the fake got, and no citation names the repository; a reader gets it;
- the same for a reducer (public-only token, repository-limited token), a trashed repository, a hidden unit, a
  2FA-blocked member, an org that opted out, and a repository transferred into an opted-out org after caching;
- private issues and pull requests the same way;
- a stale readable set (permission removed after caching): nothing of the repository reaches the provider;
- a secret in a snippet arrives as `[secret]`; an answer with an image, raw HTML or a model-written link renders as
  text;
- semantic search: totals and results of a non-reader don't change when a private repository with a near-identical
  chunk is added.

## 3. Semantic code search (#562)

### Chunking

- Files come from the code indexer's own change list (`modules/indexer/code/git.go`: `getRepoChanges`,
  `isIndexable`, the same size limit and vendored/generated filters), so semantic indexing sees exactly the files
  keyword search sees.
- **Symbol boundaries** when #560's symbol data exists for the file (ctags output from the zoekt indexing): one chunk
  per function, method or type; a long one is split into windows.
- **Fixed windows** otherwise (today, for every file): about 60 lines with 10 lines of overlap, cut at a blank line
  near the window end when there is one, at most ~1,500 tokens (6 KiB) per chunk.
- The text embedded is `path + language + masked chunk`, so file names count. A chunk's identity is
  `sha256(ModelID, text)`: branches and forks that share a file share its vectors, and a push re-embeds only chunks
  whose hash is new.

### Storage options

| | PostgreSQL pgvector | Embedded pure-Go index next to the code index | External store (Qdrant, OpenSearch/Elasticsearch k-NN) |
| --- | --- | --- | --- |
| SQLite/MySQL installs | no (feature off) | yes | yes, if they run the store |
| New dependency | the `vector` extension in the database | none (a small Go package in-tree) | a service to run and secure |
| Permission pre-filter | `WHERE repo_id = ANY(…)` with HNSW: filtered ANN can lose recall (needs pgvector ≥ 0.8 iterative scans) | exact: only the readable repositories' segments are opened | per-store filter syntax; recall depends on the store |
| HA / scale | database's | per instance, or on the existing **search pods** (`ID % n`, same signing, same busy answer) | the store's |
| Load on the main database | high (vectors are large; backups grow) | none | none |
| Follows the code index lifecycle (ledger, purge, reindex) | needs its own | yes, same `Delete` call and ledger | needs its own |

**Recommendation: the embedded index**, stored under `REPO_INDEXER_PATH/semantic/`, one segment file per repository
and branch (int8-quantized vectors plus chunk metadata: path, line range, hash, the commit it was cut from), searched
**exactly** (brute-force dot product) over the readable set:

- it works on every database and on a single binary, which the epic requires (no install depends on a cloud service);
- the permission pre-filter is trivially exact: there is no approximate index that could skip or leak;
- it reuses the code index's ledger, purge task, reindex actions and search pods.

**Snippet text.** Segments hold no code. A semantic or hybrid hit is turned into text after the live check by reading
the lines from git at the segment's commit (the file's blob at that commit, the chunk's line range), then masked. This
keeps the vector files free of source (search pods hold vectors only) at the cost of one blob read per shown hit.

Cost: 768 dimensions × 1 byte = 768 bytes per chunk; 1 million chunks ≈ 0.8 GB and a scan of that takes well under a
second on one core. Large sets: the scan runs per segment in the readable set with a per-query work budget; when it
runs out, the search returns the best hits found so far marked as partial, instead of refusing (a fixed chunk cap
would refuse every explore search once ~100 large public repositories exist). Totals and language counts count only
hits above a fixed similarity threshold, so they are stable and not "every chunk". An approximate per-segment index
(IVF) is a later step only if real sizes need it (decision 3). pgvector stays a possible second backend behind
the same engine interface, not part of this plan.

### Indexing, branches, caps, opt-out

- Indexed branches: the default branch only (decision 5).
- Its own queue `semantic_indexer` and lock `semantic_indexer_<repo>`, not under `code_indexer_<id>`: embedding is slow
  and remote, and must never hold up keyword indexing. A push queues both; the semantic item computes its diff from its
  own last commit. Embedding calls run outside any transaction and outside locks that guard rows.
- Ledger: a new `RepoIndexerTypeSemantic` row in `repo_indexer_status`, written before the first segment and deleted
  only after the segments are gone (as in `code-search.md`). That table has only `commit_sha`, so the `partial` and
  `waiting for budget` states need a migration (slice 8b).
- **Size cap:** `[indexer] SEMANTIC_MAX_CHUNKS_PER_REPO` (default 20,000). Past it, chunks are taken in a fixed order
  (non-test source files first, then by path) and the repository's status says `partial`.
- **Embedding budget:** `index_tokens_per_day`, shared fairly: each owner gets an equal share of what is left, and
  unused shares pass to the next owner in the queue, so one large import can't take the whole day. A repository whose
  owner's share is used up waits (`waiting for budget`) and resumes next day.
- **What drops segments** (queued like a trashed repository, under the semantic lock): a repository made private while
  `embed_private` is off; a transfer or project move into an org with `ai.disabled`; an org turning `ai.disabled` on;
  delete and trash as for code. Between the event and the drop, the query-time filter of §2 (purpose set and live
  check) already hides them.
- **Rebuilt** (queued as a new index, from scratch, within the daily budget): when an org turns `ai.disabled` off
  again, a repository becomes public, `embed_private` is turned on, or a repository is restored from the trash or
  transferred out of an opted-out org. Nothing of the old segments is kept, so a rebuild never revives a dropped one.
- **Secret purge:** removing objects rewritten out of history (`backup-pull-requests-and-purge.md`) also drops and
  re-embeds the repository's segments, chunk hashes included, so a purged secret leaves no vector behind.

### Ranking and search options

- The code search box gets a **Semantic** option next to fuzzy/exact/regex (`SearchModeSemantic`), and the API a
  `mode=semantic` value. The query is masked and embedded with `EmbedKind` query, through `ai.Embed`, which takes the
  user's quota and writes the audit entry (purpose `semantic_query`: the query text leaves the instance).
- **Hybrid** (used by AI search, and as the semantic mode's default): reciprocal rank fusion of zoekt's top 50 and the
  vector top 50, `score = Σ 1/(60 + rank)`, both from the same readable set; hits of the same file whose lines
  overlap are merged. The live re-check of `codesearch.Search` runs on the fused list.

### Admin status and cost view

**Site administration → Monitoring → Code search** gets a semantic section and `GET /api/v1/admin/code_search` the
same fields: repositories indexed / partial / queued / opted out / waiting for budget, chunks, segment bytes, and
from `ai_usage` the embedding and chat tokens of today and of the last 30 days, with a cost estimate from prices per
million tokens the admin enters (gitdepo doesn't know provider prices). Reindex and purge work as documented in
`code-search.md` and also clear the semantic segments.

## 4. Slice plan

Each PR is at most ~1,500 lines of non-test code, tests use the fake provider or an `httptest` server only, and no
test makes a paid call. Migrations take whatever numbers the supervisor assigns at the time. Slices 1 and 2 send no
repository content (only the Test button's fixed request).

| # | PR | Contents | Depends on |
| --- | --- | --- | --- |
| 1 | Provider core | `modules/ai` interfaces and fake; `services/ai` settings (encrypted keys, `RegisterSecret`, endpoint validation, loop check), HTTP client (allowlist dial, no proxy, no redirects, timeouts, limits, `aiSlots`); admin page **AI** (off by default), Test button, data-retention acknowledgement; `admin.ai.settings_changed` via `selfAuditedKeys` | — |
| 2 | OpenAI-compatible and Anthropic providers | chat with SSE streaming, embeddings; tests against fake HTTP servers (a redirect that must not be followed, an over-long body, a stalled stream, a key over plain http) | 1 |
| 3 | Quota, masking and audit | `ai_usage` and `ai_request_text` (migration; site-admin-only reading, erase, retention with `PurgeBatch`, left out of export and shipping), `ai.Chat`/`ai.Embed` wrapper: signed-in users only and the `allowed_orgs`/`allowed_teams` limit, quota slot, monthly cap, token identities refused, `ai.Mask`, `activity.ai.request` (fail closed) and `activity.ai.completed`, `audit_text` kept out of shipping; `heavy` class on the routes | 1 |
| 4a | AI search API (code) | `readableKey` purpose, opt-out in the set and the live check, `SearchRepo`, raw text through `PerformSearch`, prompt builder with `max_context_tokens`, server-built citations, safe rendering; `POST /api/v1/search/ai` via `mountRepoRoutes`, archived/maintenance lists, streaming flush and deadline; org `ai.disabled` (web and API); the permission tests of §2 | 2, 3 |
| 4b | AI search: issues and pull requests | the issue set built like `ReadableRepoIDs` with the Issues/PR units, live `CanRead` per result through the reducer; tests | 4a |
| 5 | AI search web | Normal/AI toggle on the explore, owner and repository code search pages, streamed answer with citations and the provider name | 4a |
| 6 | Repository chat | panel on the repository page, history in the browser only (decision 7), masked and counted as user input, same quota and audit | 5 |
| 7 | Bedrock provider | Converse/ConverseStream and embeddings with SigV4, region check; fake HTTP server tests | 2 |
| 8a | Semantic engine | chunker, segment format and engine (exact int8 scan with work budget, `RepoIDs` pre-filter, similarity threshold for totals), snippet text from git at the segment's commit; corpus test with the fake embeddings | 3 |
| 8b | Semantic indexing | `semantic_indexer` queue and lock, `RepoIndexerTypeSemantic` ledger and its state columns (migration), purge, size cap, fair daily budget, the drops of §3 (visibility, opt-out, transfer, secret purge) | 8a |
| 9 | Semantic and hybrid search | `SearchModeSemantic`, RRF hybrid, API `mode=semantic`, AI search switches to hybrid; permission tests of §2 for semantic | 4a, 8b |
| 10 | Status, cost view, search pods | admin section and API fields, price inputs, reindex/purge include semantic, segment distribution on search pods | 8b, 9 |

#561 is done after slice 7 (Bedrock and an OpenAI-compatible endpoint configurable, cited answers, permission, quota
and audit tests). #562 is done after slice 9, with slice 10 for the admin view the issue asks for.

## 5. Decisions

The owner decided the open questions of the review draft:

1. **Private code to the embedding provider:** only behind a separate admin box (`embed_private`), off by default.
   At chat time, AI search sends the user's own readable results once AI is on, as #561 describes.
2. **Bedrock credentials:** static keys or a web-identity token file, signed with an in-tree SigV4 signer; no AWS SDK.
3. **Scale:** exact search for now; an approximate index (IVF) is documented as later work.
4. **Audit:** two entries per request, the first (before sending) fail closed.
5. **Branches:** the default branch only.
6. **Proxy:** no proxy for provider calls; the target check can't see through a proxy.
7. **Chat history:** stateless, kept in the browser only and treated as user input.
8. **Who may use AI:** signed-in users only, never anonymous, with an admin option to limit AI to chosen
   organizations or teams.
9. **Cost:** an admin-entered price per million tokens, plus an optional monthly cap.
10. **Masking:** secret-detector findings and registered secrets are masked before anything is sent, with no switch.
11. **Token identities:** org, project and repository tokens (and the Actions user) are refused.
12. **Stored text:** prompts and answers in `ai_request_text` are for site admins only, never exported or shipped.
13. **Personal repositories:** no opt-out of their own; the site settings cover them.
14. **Provider data retention:** the admin must acknowledge the provider's data-retention and training terms (a
    checkbox, recorded in the audit log) before any request is sent, and the AI pages show which provider answers.
