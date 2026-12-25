# Design: AI search, repository chat and semantic code search

Status: **design for review by the owner** (#561, #562, epic #558). Nothing here is built yet. The open questions at
the end need a product decision before the slices that depend on them start.

Two features share one base:

- **#561 AI search and repository chat:** the user asks a question, gitdepo runs the user's *normal* search, sends the
  question and the top results to an LLM the site admin chose, and streams back an answer that cites its sources.
- **#562 semantic code search:** files are cut into chunks at index time, each chunk gets an embedding vector from an
  embedding model the admin chose, and a "semantic" search option ranks code by meaning, alone or mixed with keyword
  search. AI search then uses the mixed ranking for better retrieval.

Both send repository content to an outside service, so both go through one provider layer that holds the admin's
settings, the outbound policy, the quota and the audit entries. Nothing is sent anywhere until an admin configures a
provider.

## 1. Provider layer (shared)

### Packages

- `modules/ai`: the interfaces, request and response types, and a **fake provider** for tests. No settings, no
  database, so indexers and tests can import it.
- `services/ai`: the stored provider settings, the HTTP client, the concrete providers, the quota, usage counting and
  audit entries. Every call to a provider goes through `ai.Chat`/`ai.Embed` in this package; nothing else builds a
  provider client.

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
the audit and the citation check see what was sent). The fake provider (`ai.NewFake`) records every request it gets,
answers with a fixed or scripted text, and makes deterministic embeddings (a hash of word tokens projected into a
small vector space), so a test corpus finds "retry upload" near `retryFailedUpload` without a model.

### Providers

| Provider | Chat | Embeddings | Notes |
| --- | --- | --- | --- |
| OpenAI-compatible (`/v1/chat/completions`, `/v1/embeddings`) | yes | yes | Covers OpenAI, Azure OpenAI's compatible endpoint, LiteLLM, and the self-hosted **Ollama** and **vLLM**. Streaming is SSE. |
| Anthropic (Messages API) | yes | no | Embeddings come from another provider. |
| Amazon Bedrock (Converse / ConverseStream, InvokeModel for embeddings) | yes | yes (Titan, Cohere models) | Requests are SigV4-signed; see open question 2 for credentials. |
| Fake | yes | yes | Tests only; never offered in the admin form outside test binaries (`setting.IsInTesting`). |

Each provider is one file in `services/ai/provider_<name>.go` and is tested against an `httptest` server that
answers like the real API, as the vulnerability mirror and log shipping tests do. No test calls a real service.

### Settings

One dynamic setting, `ai.providers` (JSON), edited at **Site administration → AI**, applied like
`log_shipping.destinations` (`services/logshipping`):

- `enabled` (off by default), the **chat** provider and the **embedding** provider (each: type, model, base URL or
  region, credentials), `max_context_tokens`, `max_output_tokens`, `requests_per_hour` per user,
  `index_tokens_per_day` (embedding budget for indexing), `orgs_may_opt_out`, `audit_text` (off).
- Credentials (API keys, Bedrock keys) are stored with `secret.EncryptSecret(setting.SecretKey, …)` and every
  decrypted value is passed to `log.RegisterSecret` when loaded; the same length limits as log shipping apply (8 to
  1024 characters), because a registered secret is redacted process-wide. A changed base URL needs the key again
  (`Save` refuses otherwise), so a stored key is never sent to a new host the admin didn't re-enter it for.
- The admin form never shows a stored secret; a field sent empty keeps the stored value.
- Saving records one audit entry per change, like log shipping does for its destinations: `ai.providers` is left out of
  `SetSettings`' generic `admin.setting.changed` and `services/ai` records `admin.ai.settings_changed` itself in the
  same transaction (fields that changed, `key_changed: true`, never a value).
- A **Test** button sends one tiny request to a saved provider and answers a status class (`ok`, `status 4xx/5xx`,
  `connection failed`, `timeout`), never the error text (it can hold a resolved IP), at most once per 5 s per pod.

### Outbound requests (hardening)

- One `http.Client` per provider config, built in `services/ai/client.go`:
  - `DialContext: hostmatcher.NewDialContext("ai", hostList(), nil, nil)`, with the webhook host policy
    (`setting.Webhook.AllowedHostList`, default `external`), exactly as `logshipping.DialContext`. A self-hosted
    Ollama on the internal network needs the admin to allow its host there, as for an internal webhook.
  - `CheckEndpoint` at save time refuses an address literal the policy doesn't allow, and the instance's own host
    (`setting.IsInstanceHost`, like `checkLoop`).
  - **No redirects:** `CheckRedirect` returns `http.ErrUseLastResponse`, so a credential header never follows a
    redirect anywhere; a 3xx is an error.
  - No proxy from the environment (`Proxy: nil`), unless open question 6 decides otherwise.
  - Timeouts: dial 10 s, TLS 10 s, response header 60 s, a whole embedding batch 2 min; a chat stream may run up to
    5 min but fails after 60 s without a byte.
  - Response bodies are read through `io.LimitReader` (chat 1 MiB of text, embeddings sized for the batch).
- Provider error bodies are never shown to users or stored in the audit log; logs get a status code and a class.

### Quota, rate limit, audit

- **Rate limit:** every AI route (web and API) carries the `heavy` class (`common.RateLimitHeavy` /
  `RateLimitAPIHeavy`) after its permission checks, as code search does.
- **Quota:** a table `ai_usage(user_id, hour_unix, requests, input_tokens, output_tokens, purpose)`; a request takes a
  slot with one conditional `UPDATE … SET requests = requests + 1 WHERE … AND requests < ?` (insert-on-conflict for
  the first of the hour), so the limit holds across instances without a lock and is never counted twice. Over the
  limit: web message, API `429` with `Retry-After` until the next hour. Token counts are added after the answer.
  Indexing uses `user_id = 0`, purpose `index`, with the daily token budget. The same table feeds the cost view.
- **Audit:** catalog entries (`audit_model.Actions`, phrases `admin.audit.action.ai.*`):
  - `ai.request` (category `activity`), recorded with `audit_model.Record` **before** anything is sent, and the
    request fails if it can't be written (fail closed: no code leaves the instance without a trace). Data: purpose
    (`search`, `chat`, `semantic_query`), scope (repository, owner or site), provider type and model, the repository
    IDs whose content was sent, the number of snippets.
  - `ai.request.completed` through `RecordActivity` (fail open, it only adds facts): input and output tokens as the
    provider reported them, duration, status class. See open question 4.
  - Prompt and answer text only when `audit_text` is on, stored in `data.text`, capped by `audit_model`'s byte limits
    and passed through `log.Redact` and the secret detector (`modules/secretdetection`) first, since snippets may
    hold secrets. Turning `audit_text` on or off is itself an audit entry.

## 2. Permissions: the LLM only gets what the user's search returns

The rule of `services/codesearch` stays the only rule, for AI search and for semantic search alike:

1. `codesearch.ReadableRepoIDs(doer, ownerID, reducer)` decides the repositories (trash, unit policy, org units, 2FA,
   token reducer, token identities), and the **engine searches only those** (`opts.RepoIDs`). An empty set searches
   nothing, never "all".
2. Every result is checked against the live permission (`liveReadable` → `GetUserRepoPermission[WithReducer]`), and a
   stale set triggers one more search with a fresh one, so totals and counts never include a repository the user
   can't read. Hidden = missing.

For #562 the vector engine is one more engine behind `code_indexer.PerformSearch`: it gets `RepoIDs` and filters
**before** scoring (it never scores a chunk of another repository and then drops it), so ranking, totals and
language counts see only readable code, exactly as zoekt does.

For #561 the AI service never takes repository IDs, paths or text from the client. It calls `codesearch.Search` (and
for issue and pull request titles `issue_indexer.SearchIssues` with the same doer, then the usual permission filter of
the issue search API) **as the user**, and builds the prompt only from what those calls return, after the live check.
A snippet is cut from the result's own content (`SearchResult.Content`), never re-read from git with other rights.
Further rules:

- Org opt-out (when `orgs_may_opt_out`): the org setting `ai.disabled` removes the org's repositories from the set the
  AI path uses (an extra condition on `ReadableRepoIDs`' query for the AI purpose) and from embedding; normal search
  is unaffected.
- Citations in the answer are links the server builds from the snippets it sent (`[1]`, `[2]` → repository, path,
  lines); a link the model writes itself is rendered as text, so the answer can't point at anything the user wasn't
  shown.
- The answer page names the provider and model that answered (from the saved settings, not from the response).
- API: `POST /api/v1/search/ai` (and `/repos/{owner}/{repo}/search/ai`), `read:repository` scope, the token's reducer
  passed through as for `GET /search/code`; job tokens and token identities follow the same `ReadableRepoIDs` rules.
  MCP gets no AI tool in this plan (an assistant calling gitdepo already has its own model).

**Tests that prove it** (fake provider, which records everything it receives):

- a private repository with a marker string; a user who can't read it asks in AI mode at site, owner and repository
  scope: the marker is in no request the fake got, and no citation names the repository; a reader gets it;
- the same for a reducer (public-only token, repository-limited token), a trashed repository, a hidden unit, a
  2FA-blocked member and an org that opted out;
- a stale readable set (permission removed after caching): nothing of the repository reaches the provider;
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
- The text embedded is `path + language + chunk`, so file names count. A chunk's identity is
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
and branch (int8-quantized vectors plus chunk metadata: path, line range, hash), searched **exactly** (brute-force
dot product) over the readable set:

- it works on every database and on a single binary, which the epic requires (no install depends on a cloud service);
- the permission pre-filter is trivially exact: there is no approximate index that could skip or leak;
- it reuses the code index's ledger (a new `RepoIndexerTypeSemantic` in `repo_indexer_status`, written before the
  first segment, deleted only after the segments are gone), purge task, reindex actions and search pods.

Cost: 768 dimensions × 1 byte = 768 bytes per chunk; 1 million chunks ≈ 0.8 GB and a scan of that takes well under a
second on one core. A query over more than `MaxSemanticChunks` (default 2 million) answers "narrow your search"
the way `ErrRegexTooBroad` does; an approximate per-segment index (IVF) is a later step only if real sizes need it
(open question 3). pgvector stays a possible second backend behind the same engine interface, not part of this plan.

### Branches, re-indexing, caps, opt-out

- Indexed branches: the default branch only (open question 5); a branch indexed by zoekt (`IndexBranches`) may be
  added later with the same segment format.
- On push the existing `code_indexer` queue item also updates the semantic segment from the same diff
  (`nonGenesisChanges`), under the same per-repository lock; embedding calls run outside any transaction and lock
  hold that guards rows (CLAUDE.md: no mutex across a query).
- **Size cap:** `[indexer] SEMANTIC_MAX_CHUNKS_PER_REPO` (default 20,000). Past it, chunks are taken in a fixed order
  (non-test source files first, then by path) and the repository's status says `partial`.
- **Embedding budget:** indexing stops for the day when `index_tokens_per_day` is used up and resumes next day
  (status `waiting for budget`), so a mass import can't run up an unbounded bill.
- **Opt-out:** an org with `ai.disabled` gets no new chunks embedded, and its segments are dropped (queued like a
  trashed repository). Private repositories are embedded only if the admin's site setting allows it (open question
  1); public ones always when the feature is on.

### Ranking and search options

- The code search box gets a **Semantic** option next to fuzzy/exact/regex (`SearchModeSemantic`), and the API a
  `mode=semantic` value. The query is embedded with `EmbedKind` query, through `ai.Embed`, which takes the user's
  quota and writes the `ai.request` entry (purpose `semantic_query`: the query text leaves the instance).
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
test makes a paid call. Migrations take whatever numbers the supervisor assigns at the time.

| # | PR | Contents | Depends on |
| --- | --- | --- | --- |
| 1 | Provider core | `modules/ai` interfaces and fake; `services/ai` settings (encrypted keys, `RegisterSecret`, validation, `CheckEndpoint`, loop check), HTTP client (allowlist dial, no redirects, timeouts, limits); admin page **AI** (off by default), Test button; `admin.ai.settings_changed` | open q. 6 |
| 2 | OpenAI-compatible and Anthropic providers | chat with SSE streaming, embeddings; tests against fake HTTP servers (incl. a redirect that must not be followed, an over-long body, a stalled stream) | 1 |
| 3 | Quota and audit | `ai_usage` (migration), `ai.Chat`/`ai.Embed` wrapper: quota slot, `ai.request` (fail closed) and `ai.request.completed`, `audit_text`; `heavy` class on the routes | 1, open q. 4 |
| 4 | AI search API | retrieval through `codesearch.Search` and the issue search as the user, org opt-out condition, prompt builder with `max_context_tokens`, server-built citations; `POST /api/v1/search/ai` and the repository form, streaming answer; the permission tests of §2 | 2, 3 |
| 5 | AI search web | Normal/AI toggle on the explore, owner and repository code search pages, streamed answer with citations and the provider name; org setting **AI off for our repositories** | 4 |
| 6 | Repository chat | panel on the repository page, short multi-turn history kept in the browser only (each turn is a new retrieval as the user), same quota and audit | 5, open q. 7 |
| 7 | Bedrock provider | Converse/ConverseStream and embeddings with SigV4; fake HTTP server tests | 2, open q. 2 |
| 8 | Semantic index | chunker, segment format and engine (exact int8 scan, `RepoIDs` pre-filter), `RepoIndexerTypeSemantic` ledger, queue integration on push, size cap, budget, opt-out drop; corpus test with the fake embeddings | 3 |
| 9 | Semantic and hybrid search | `SearchModeSemantic`, RRF hybrid, API `mode=semantic`, AI search switches to hybrid; permission tests of §2 for semantic | 4, 8 |
| 10 | Status, cost view, search pods | admin section and API fields, price inputs, reindex/purge include semantic, segment distribution on search pods | 8, 9 |

#561 is done after slice 7 (Bedrock and an OpenAI-compatible endpoint configurable, cited answers, permission, quota
and audit tests). #562 is done after slice 9, with slice 10 for the admin view the issue asks for.

## 5. Open questions for the owner

1. **Private code to the embedding provider.** Should indexing embed private repositories by default once an embedding
   provider is set, or only after the admin ticks a separate box ("send private repository code to the embedding
   provider")? Recommendation: a separate box, off by default, since indexing sends *all* private code, not only what
   a user asked about.
2. **Bedrock credentials.** Static access keys in the settings are simple; IAM roles (IRSA, instance profiles) mean
   either the AWS SDK for Go (a large dependency set, `make tidy` and licence review) or reading the web-identity
   token ourselves. Which do you want first? Recommendation: static keys and the web-identity token file, signed with
   a small in-tree SigV4 signer, no SDK.
3. **Target scale for semantic search.** How many repositories and chunks should one instance (or the search pod set)
   serve? Exact search is fine up to a few million chunks per query; beyond that an approximate index is needed.
4. **Audit shape.** Two entries per request (`ai.request` before sending, fail closed; `ai.request.completed` with the
   token counts after), or one entry after the answer (token counts in it, but a failed audit write can no longer stop
   the code leaving)? Recommendation: two entries.
5. **Branches.** Default branch only, or also the branches zoekt indexes? More branches multiply the embedding cost.
6. **Proxy.** Should provider calls use the instance's outbound proxy (`[proxy]`) when one is set? The webhook policy
   still checks the target either way, but a proxy hides the resolved address from the dial check.
7. **Chat history.** Is repository chat stateless per turn (history in the browser, sent back each turn and counted
   against the context limit), or should conversations be stored server-side (retention, deletion, audit)?
   Recommendation: stateless for now.
8. **Who may use AI.** All signed-in users once an admin enables it, or only members of selected organizations or
   teams? Anonymous users: never (recommendation), since the quota is per user.
9. **Prices.** Is an admin-entered price per million tokens enough for the cost view, or is a monthly hard cap in
   money wanted (then indexing and chat stop at the cap)?
