# AI providers

AI search and semantic code search (#561, #562) send questions and code to a provider the site administrator chooses.
This page covers the provider settings; the features that use them come in later releases. Nothing is sent anywhere
until an administrator configures a provider and turns AI on.

## Settings

**Site administration → AI** (site administrators only; the dynamic setting `ai.providers`):

- **Chat provider** and **embedding provider**: the type (an OpenAI-compatible API, which covers OpenAI, LiteLLM,
  Ollama and vLLM, or Anthropic, which has no embeddings), the base URL (left empty, the provider's public API), the
  model and the API key.
  - Keys are stored encrypted with the instance's secret key and redacted from the logs. The page never shows them; a
    field left empty keeps the stored key.
  - A new type or base URL needs the key again, or the stored key removed, so a key never goes to an address the
    administrator didn't give it to.
  - The base URL is `http` or `https`, without user info, query or fragment.
- **Plain http hosts**: the host names or addresses to which a key may be sent over plain `http` (a self-hosted
  server on the cluster network). Listing a host doesn't allow it; the host list below still decides.
- **Data-retention acknowledgement**: AI can be turned on only after the administrator confirms having read the
  providers' data-retention and training terms.
- **Turn AI on**: off by default.
- **Test**: sends one fixed request to a saved provider (a one-word chat, or the embedding of one word; no repository
  content) and shows the status code or a class of failure (`status 4xx`, `connection failed`, `timeout`,
  `redirect refused`, `malformed answer`), never the provider's error text. At most one test per provider every 5
  seconds per instance.

Every change is in the audit log as `admin.ai.settings_changed` (changed fields only; a new key appears only as
`chat_key_changed`/`embedding_key_changed`).

## Requests to providers

- **Host list:** a provider must be allowed by `[webhook] ALLOWED_HOST_LIST` (default `external`). The resolved address
  is checked when the connection is made, so a name that points to an internal address is refused. A self-hosted
  server on the internal network needs its host (or its address, if the base URL is an IP) in that list. A base URL
  of this instance is refused.
- **No proxy and no redirects:** provider calls never go through `[proxy]` (the host check would only see the proxy),
  and a redirect is never followed.
- **Limits:** connect 10 s, answer headers 60 s, answers read up to a size cap. At most 2×CPU provider requests run
  at once per instance, and each user has at most 2 open at once over all instances (a global lock); past that the
  request answers busy.
- **Chat** streams the answer (server-sent events: OpenAI `chat/completions` with `stream_options.include_usage`,
  Anthropic `v1/messages`) and reads the input and output token counts from the stream. A stream that stays silent
  for 60 s or runs longer than 5 minutes is cut off, as is one over 4 MiB, an answer over 1 MiB or an event line over
  256 KiB; a malformed event or an end before the provider's end marker fails the request.
- **Embeddings** (OpenAI-compatible `embeddings`) send at most 64 texts per request, take at most 2 minutes, and
  refuse an answer whose vectors are missing, duplicated or of different lengths.
- **Errors:** a provider's error answer is read (up to 64 KiB) and dropped; users and logs only see its status class.
- A stored provider is checked again before every request, so a key is never sent over plain http to a host that
  isn't listed, whatever wrote the setting.
