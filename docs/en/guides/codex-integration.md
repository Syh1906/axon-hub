# Codex Integration Guide

---

## Overview
AxonHub can act as a drop-in replacement for OpenAI endpoints, letting Codex connect through your own infrastructure. This guide explains how to configure Codex and how to combine it with AxonHub model profiles for flexible routing.

### Key Points
- AxonHub performs AI protocol/format transformation. You can configure multiple upstream channels (providers) and expose a single OpenAI-compatible interface for Codex.
- You can aggregate Codex requests from the same conversation by enabling `server.trace.codex_trace_enabled` (uses `Session_id`) or adding extra headers via `server.trace.extra_trace_headers`.

### Prerequisites
- AxonHub instance reachable from your development machine.
- Valid AxonHub API key with project access.
- Access to Codex (OpenAI compatible) application.
- Optional: one or more model profiles configured in the AxonHub console.

### Configure Codex
1. Edit `${HOME}/.codex/config.toml` and register AxonHub as a provider:
   ```toml
   model = "gpt-5"
   model_provider = "axonhub-responses"

   [model_providers.axonhub-responses]
   name = "AxonHub Responses"
   base_url = "http://127.0.0.1:8090/v1"
   env_key = "AXONHUB_API_KEY"
   wire_api = "responses"
   model_catalog_url = "http://127.0.0.1:8090/codex/models"
   supports_websockets = true
   query_params = {}

   [features]
   api_key_model_discovery = true
   ```
2. Export the API key for Codex to read:
   ```bash
   export AXONHUB_API_KEY="<your-axonhub-api-key>"
   ```
3. Restart Codex to apply the configuration.

#### Client and upstream WebSockets

Codex can keep its connection to AxonHub open while a channel streams over HTTP. For a new endpoint, credential and model combination, one turn tries the first WS handshake. While it is in progress, other turns that need a new connection can fall back to HTTP if allowed. WS-only turns may receive `503 websocket_dial_protected`. A successful upgrade allows concurrent connections before that turn finishes. Restrictions on new connections do not prevent reuse of healthy sockets.

Two AxonHub instances can be chained. The first gateway can connect to the second gateway’s `/v1/responses` over WS while the second streams over HTTP to its provider. A successful WS probe at the first gateway verifies the hop to the second. Check the execution at the second gateway for the final transport.

Open **Channels → Endpoints and protocols → Upstream endpoints** and expand **Verify model WS**. Opening the panel reads existing evidence. Clicking the verification button can send one billable model request using the saved configuration, even when the WS switch is off. Generic Responses probes request at most 64 output tokens. Native Codex rejects that parameter, so its probe asks for a short `OK` reply and the provider controls the output length. In the bulk health check, select WS verification to choose a model per channel and view the maximum request count. Fresh matching results can be reused.

A successful upgrade or an empty warmup only establishes connection-level evidence. A completed response with meaningful output verifies the model for six hours. An explicit upgrade rejection lasts ten minutes. Write timeouts, disconnects and model errors do not revoke verification. After a restart the management view looks up the latest decisive result. An expired result does not restore an older verification. Live routing uses local memory only.

Three new connections failing within 30 seconds without a successful handshake pause new dials for 10 seconds. Network errors, timeouts, handshake 502/503/504 and a 400 with an empty body or just `Bad Request` count. One trial is allowed after the pause. Further qualifying failures extend the pause to 30 and then 60 seconds. Success clears it. Eligible requests can use HTTP. WS-only requests receive `websocket_dial_protected`.

Administrators can set `responsesHeartbeat` per channel through the GraphQL `updateChannelSettings` mutation. Use lowercase enum values. It applies only to pooled upstream sockets and defaults to `off`. Start with `observe` to measure heartbeats while idle and while waiting for the first frame after upload. In `enforce`, two missed probes retire a socket only if the same channel, endpoint and credential received a matching reply within 24 hours. Five consecutive misses across at least two connections within 10 minutes despite normal data frames switch enforcement back to observation for 30 minutes. A matching reply ends this early. Real write failures still retire sockets in observation mode.

HTTP requests bridged to WS (including `WS_ONLY`), explicit probes, reconnections after history restoration and ordinary WS turns with an HTTP alternative use an adaptive handshake budget. It starts at 8 seconds and adjusts to 5–12 seconds based on actual handshakes. Use the GraphQL `updateChannelSettings` mutation to set `responsesHandshakeLegacy` to `true` on the channel for the previous 3-second initial and 2–5-second adaptive budgets, or `false` to switch back. Changes do not reset deadlines for turns in progress. New native WS sessions on WS-only channels retain the 30-second handshake limit. All handshakes remain bounded by the remaining turn and address budgets.

If measured upload costs predict that the final HTTP body cannot fit the remaining time, the gateway returns `503 http_upload_budget` before sending. Routes without samples remain eligible. See [upload and response budgets](load-balance.md#separate-upload-and-response-budgets).

When both gateways support turn correlation, match `transport.websocket.connection_id` and `turn_seq` to `downstream_ws_connection_id` and `downstream_ws_turn_seq` at the next hop. Each connection numbers `response.create` messages from 1, including warmups and queue rejections but excluding interrupts and keepalives. `write.flushed_bytes` measures complete frame payloads written locally, not proof of upstream execution.

`transport.timeout.timer` distinguishes upload, address startup (`start_deadline`), first event, non-streaming response, heartbeat and overall request limits. `at` is the firing time and `remaining_ms` is the remaining local budget. `awaiting_peer=true` means only that the gateway timed out after sending and before the first frame. `upstream_websocket_heartbeat_timeout` means two unanswered probes. Execution is uncertain; do not replay automatically.

Assign `outer_timeout_first` during aggregation, after matching both logs. Mark it false if the inner gateway timed out and returned its error first, or true if the outer timeout interrupted a still-running inner turn. For two timeouts, compare clock-corrected `at` values. Keep missing pairs, differences within clock uncertainty and ambiguous ordering separate as unknown, not normal. Count each outer request once if either gateway timed out. Report simulations separately.

When an HTTP client submits full history to a Responses WS upstream, the gateway can reuse a connection within the same session, identity and endpoint. The gateway compares the previous input and output using the HTTP history format. Ordinary output items lose their top-level `status` when submitted as history. Web search call status and tool content must still match. If the prefix matches exactly and the suffix is valid new input, the gateway sends only the suffix and the previous response ID. A rewritten history can start an independent turn on the same connection at the official OpenAI Responses endpoint or a peer that returns `X-Axonhub-Ws-Independent-Requests: 1` in the opening handshake. For other peers, a rewrite, a string input or unavailable history requires a fresh connection before sending a full request. Two upgraded AxonHub instances negotiate this automatically. Both outer hops can use HTTP.

Inspect `transport.websocket` in execution transport logs. `connection` reports a new, reused or unpooled connection. `reason` records the history decision or the reason pooling was unavailable. `checkout_ms` includes waiting for a session slot and dialing. `payload` distinguishes full and incremental requests. `frame_bytes` counts a successfully written business message, excluding WS framing and TLS. Normal WS executions are sampled at about 1 in 32 at info level. Checkouts of at least two seconds, failures and existing large-request cases are logged separately.

Live native continuation requires the same upstream connection and identity. An HTTP bridge needs recoverable history. Eligible handshake failures can use the configured HTTP endpoint before sending a generation frame. After an uncertain send, the gateway does not replay the turn.

For latency analysis, group non-empty `continuation_key` values within the same site, project and API key. Join each request ID to the structured request-delivery and upstream-transport logs. The timestamps distinguish completed intake, upload, HTTP response headers, meaningful model output, gateway event and terminal writes, and a committed budget settlement. Missing timestamps mean the corresponding event was unobserved. Gateway writes measure the server side of delivery.

Configure log collectors to use `axon_request_id` for the local database row ID. Older entries could contain two `request_id` keys in the same line. The numeric value was the database ID and the string was the trace identifier.

For Responses, `first_responses_event` observes the first decoded event the orchestrator reads from the upstream transport. WS control frames handled inside the transport and SSE comments fall outside this observation. `first_responses_delta` and `gateway_first_responses_delta_write` independently observe the first non-empty text, reasoning, tool argument/input or refusal delta read and successfully written. They store the event category, data byte count and timestamp. Streams returning only complete items can have meaningful model output with no delta observation. Measuring rendering requires a client-side clock.

`attempt_prepared_at` marks the prepared attempt. `upstream_dispatch_at` marks executor entry after admission. Together with completed intake they distinguish preparation from admission time. `gateway_first_content_write` records the first successfully written text, reasoning, tool or refusal content, including whole-item responses. Its event type can differ from the first delta. The same field also covers streaming OpenAI Chat, Anthropic Messages and Gemini Contents.

#### Catalog URL and response format

Place `base_url` and `model_catalog_url` in the selected provider table. The former routes inference, normally ends in `/v1`, and uses `wire_api = "responses"`; the latter must target `/codex/models`, not `/v1/models`. For a static token, replace the example's `env_key` with `experimental_bearer_token = "<AxonHub API Key>"`. Never commit a real key in configuration or documentation.

| Purpose | Request | Successful response root |
| --- | --- | --- |
| OpenAI model names | `GET /v1/models` | `{"object":"list","data":[{"id":"model-id"}]}` |
| Full Codex catalog | `GET /codex/models?client_version=0.166.0` | Root `models` array; each entry uses `slug` and includes complete instructions, capabilities and tool metadata |
| Inference | `POST /v1/responses` | Responses protocol; separate from catalog discovery |

Catalog requests use `Authorization: Bearer <AxonHub API Key>`. The client appends `client_version`: the tested bundled `0.166.0-alpha.5.1` executable requests `0.166.0`. Use the actual three-part request version when importing the matching format; once saved, it records import provenance. An effective `model_catalog_json` takes precedence and prevents remote fetching; see the [official remote catalog guidance](https://learn.chatgpt.com/docs/enterprise/roll-out-a-gateway#serve-a-remote-catalog).

A 200 response from the ordinary list does not establish Codex catalog availability. Check the instance's key for a catalog 401, and model definitions, sources and import errors for a 503 with omitted models. Models without a manual override generate their catalogs automatically. Acceptance requires an authenticated catalog request and a real client's model list.

#### Trace aggregation by conversation (important)
Enable the built-in Codex trace extraction to reuse the `Session_id` header as the trace ID:

```yaml
server:
  trace:
    codex_trace_enabled: true
```

If Codex sends a different stable conversation identifier header (for example `Conversation_id`), you can configure AxonHub to use it as a fallback trace header in `config.yml`:

```yaml
server:
  trace:
    extra_trace_headers:
      - Conversation_id
```

**Note**: Enabling this also ensures that requests from the same trace are prioritized to be sent to the same upstream channel, significantly improving provider-side cache hit rates (e.g., Anthropic Prompt Caching).

#### Continuations in the request list

The request list groups continuations under the final request. Click “Resumed N” beside its ID to page through the original statuses, details and usage of earlier requests. Cost statistics retain all original records.

Filters, pagination and status counts use the final request. A continuation across midnight belongs to the date of the final request. Filtering by client session ID shows the full session as individual requests.

GraphQL `requestLogs` returns individual requests by default. Set `filter.collapseContinuations=true` to group them. The `requestContinuations` query returns the history under the original access rules.

On PostgreSQL, grouped request lists, grouped status counts and continuation queries disable just-in-time compilation within their own read-only transactions to reduce refresh latency. No global database setting needs to change.

##### Full input after a local history miss

When the gateway cannot find the previous history, the client can remove `previous_response_id` and resend the full input. The list groups the local failure under the successful request when all of the following conditions hold. Expand the history to see `previous_response_not_found`. The local failure has no upstream execution and does not affect channel success rates.

- The previous request failed during the local continuation check, has `billing_dispatched=false` and has no execution records. An upstream error with the same code does not qualify.
- The next request started within 10 seconds of the failed record's last update. Its adopted execution confirms that the client sent the full input. History restored by the gateway alone does not qualify.
- Both requests used the same streaming Responses protocol, project, API key, trace, client session, thread and model. No other request from the same caller in that trace intervened or overlapped.
- The retry must identify a client turn. If the first request identifies a turn, both must match. When neither request identifies a turn, the list keeps them separate even in the same session.
- A WebSocket prewarm handshake may lack a turn ID. In that case, matching `Thread-Id` headers or a shared, recorded routing thread must establish the link. A verified turn can match when only one request carries `Thread-Id`. Conflicting thread IDs keep requests separate.

##### Continuations after client cancellation

Only adjacent requests in the same project, API key, trace and explicitly supplied client session, thread and turn can match. Turn metadata must include `request_kind="turn"`. The preceding logical request must be canceled and its adopted execution must have a positive measured duration. Legacy records without a failure require a canceled execution. With the exact diagnostic `stage=delivery`, `type=gateway_error`, `code=stream_delivery_canceled`, the execution may be canceled or completed: upstream completion can coexist with client cancellation. Delivery timeout, write failure, unconfirmed delivery and actual upstream failure do not qualify through this rule.

The next request must start within 10 seconds after the adopted execution's estimated end. Missing markers, overlapping work, an intervening normal request or missing timing leave requests separate. The estimate uses execution creation time plus total latency, so an extremely fast continuation may conservatively remain separate. Cancellation diagnostics, upstream execution statuses and original costs remain intact; folding changes only the display relationship.

The `v1.0.0-beta12-fork.3` migration backfills the internal normalized identity from saved client headers in batches. It is idempotent and preserves current statuses and timestamps. It does not restore deleted headers or invent usage.

#### Testing
- Send a sample prompt; AxonHub's request logs should show a `/v1/responses` call.
- Enable tracing in AxonHub to inspect prompts, responses, and latency.

### Working with Model Profiles
AxonHub model profiles remap incoming model names to provider-specific equivalents:
- Create a profile in the AxonHub console and add mapping rules (exact name or regex).
- Assign the profile to your API key.
- Switch active profiles to alter Codex behavior without changing tool settings.

<table>
  <tr align="center">
    <td align="center">
      <a href="../../screenshots/axonhub-profiles.png">
        <img src="../../screenshots/axonhub-profiles.png" alt="Model Profiles" width="250"/>
      </a>
      <br/>
      Model Profiles
    </td>
  </tr>
</table>

#### Example
- Request `gpt-4` → mapped to `deepseek-reasoner` for getting more accurate responses.
- Request `gpt-3.5-turbo` → mapped to `deepseek-chat` for reducing costs.

### Troubleshooting
- **Codex reports authentication errors**: ensure `AXONHUB_API_KEY` is exported in the same shell session that launches Codex.
- **Unexpected model responses**: review active profile mappings in the AxonHub console; disable or adjust rules if necessary.

---

## Provider Quota Tracking

AxonHub automatically tracks quota usage for Codex provider channels, displaying the current status with battery icons in the interface.

### How It Works

- **Automatic Polling**: AxonHub periodically polls your Codex account to check quota status
- **Storage**: Quota data is stored in the database and updated based on the configured check interval
- **Visual Indicators**: Battery icons show your remaining quota at a glance.

### Quota Windows

Codex uses multiple quota windows:
- **Primary window**: Main usage limit with a configurable duration (e.g., 5 hours, 1 day)
- **Secondary window**: Optional secondary usage limit with its own duration and reset schedule

The system shows both window percentages including the primary window duration and reset time.

### Configuration

Adjust the quota check interval in `config.yml`:

```yaml
provider_quota:
  check_interval: "5m"           # Check every 5 minutes (default)
```

Or via environment variable:

```bash
export AXONHUB_PROVIDER_QUOTA_CHECK_INTERVAL="30m"
```

Supported intervals: `1m`, `2m`, `3m`, `4m`, `5m`, `6m`, `10m`, `12m`, `15m`, `20m`, `30m`, `1h`, `2h`, etc.

**Recommendations:**
- **Development**: Use shorter intervals (e.g., `5m`) for quick feedback
- **Production**: Use `5m` (default) for timely quota detection; increase to `10m` or `20m` to reduce API calls

### Refreshing Quota Data

You can manually trigger a quota refresh by clicking the refresh icon in the quota status popover.

### Viewing Quota Status

1. Look for the battery icon next to the settings gear in the header
2. Click the battery icon to view detailed quota information including:
   - Primary window usage percentage and duration
   - Primary window reset time
   - Plan type (if available)
   - Secondary window usage (if configured)

### Codex Model Catalog

`GET /codex/models?client_version=0.159.2` authenticates with an AxonHub API key and returns Codex's `{"models": [...]}` structure. The client supplies a three-part numeric version. `/v1/models` retains its OpenAI `data` format and is not a Codex catalog.

Configure **Endpoints and Paths → Responses** on each channel:

- **Custom Codex catalog JSON** supplies complete metadata and takes precedence over the remote URL. Each `slug` identifies the actual upstream model. Include model instructions, tool capabilities, and reasoning levels, not just model names.
- **Codex model catalog URL** supplies the complete trusted upstream URL. AxonHub sends channel credentials and `client_version`; redirects are rejected.
- With both fields empty, official OpenAI API and Codex channels automatically use `https://chatgpt.com/backend-api/codex/models`. No extra gateway catalog setting is needed. Third-party Codex channels use their `/models` endpoint; other Responses channels try their same-origin `/v1/models`, respecting existing `/v1` and `#` URL rules. If a third party only serves an ordinary OpenAI model list, its routes can share complete metadata from associated routes for the same actual model. A trusted catalog URL or definition is needed when neither channel sources nor an official release snapshot describes the exact model. Third-party credentials are sent only to the configured catalog service.

The catalog applies current project/key channel restrictions, allowed models, and aliases. Public slugs match callable model IDs. Reasoning choices follow the model-profile rules below. Other capabilities and context bounds follow the selected catalog source and the routes visible to the key. Instructions and client tool policies use the selected source. Missing metadata is counted in `X-AxonHub-Catalog-Omitted`. If all visible models lack metadata, the endpoint returns `503 codex_catalog_unavailable`; no visible models returns an empty list. Catalog failures do not block inference.

Remote fetches have a 1 MiB limit and a three-second timeout, leaving transport and decoding time within the Codex client's five-second deadline. Cache entries are separated by channel, credentials, URL, and client version, respect `no-store`, `no-cache`, `max-age`, and `Age`, and expire within five minutes. Visibility is checked on every request; stale metadata is not served.

### Automatic discovery and optional overrides

By default, model configuration, associations and key permissions produce the catalog without a JSON import. Each request recomputes visible models, aliases and routes and fetches upstream metadata for its `client_version`. Source cache controls are honored with a maximum five-minute TTL. `no-store` and `no-cache` disable caching. Clients see changes when they fetch a fresh catalog.

Automatic discovery first excludes profiles whose tool protocol cannot be served by any caller-visible route. For example, a richer profile requiring Responses tools cannot displace a usable profile when the key only has Chat Completions routes. Each concrete public model then selects a complete source independently. An actual-model match to the public target wins. Among profiles for the same actual model, prefer more distinct non-`none` reasoning effort IDs; equal counts retain the stable association-priority, channel-ID and actual-model-ID order. Do not combine efforts from different actual models or infer choices from model names. Instructions, client tool policies and multi-agent parameters remain a complete source profile. Routes missing a catalog first look up the **same actual model** in the complete catalogs of associated channels, even if a source channel is not configured to route that model. If no exact entry exists, the model page's explicit association allows the route to inherit the selected public-model profile, including opaque upstream aliases such as `codex-auto-review`. This does not grant inference access to the source channel.

Reasoning choices, their default and support for dynamic effort updates belong to the selected model profile, rather than the intersection of route snapshots. If a complete source declares `low/medium/high/xhigh/max/ultra` and another only declares `none`, retain the complete profile's choices and default. Manual overrides use the administrator's saved model profile without selecting a remote replacement. For official and channel-sourced profiles, explicit `limits` on caller-visible routes intersect for choices not explicitly set on the model page; sparse `capabilities` snapshots no longer substitute for administrator limits. All sources follow the model capability precedence rules below. Client-tool compatibility filtering does not remove their source metadata; actual upstream aliases still reuse their own context limits.

Earlier local simulated requests with Codex `0.166.0-alpha.6` verified that Ultra sends the selected profile's `multi_agent_reasoning_effort`. When the model page leaves the relevant efforts unspecified, route `limits` that remove the underlying effort also remove Ultra. When the model page explicitly sets efforts, its field priority applies before the catalog checks whether Ultra's underlying effort is available. The catalog publishes Ultra only when the model profile declares it with a known mapping. Automatic and manual catalogs share these rules. Inference uses the selected channel's parameter settings. Recheck the Ultra mapping when upgrading the client.

**Persistent mode** works alongside Fast. If the selected Codex profile lists `persistent` in `supported_reasoning_levels`, selecting ordinary reasoning levels alone does not disable it. For example, selecting only `high` for GPT-6.3 Astra still offers Persistent when all eligible routes support it. Disabling reasoning, removing `persistent` in a manual override, or excluding it through the applicable route limits hides the option. For an older fixed definition that lacks Persistent, update the definition or inherit a catalog that includes it.

[Codex 0.177.1 requests in Persistent mode](https://github.com/openai/codex/blob/rust-v0.177.1/codex-rs/core/tests/suite/remote_models.rs#L641-L754) use `reasoning.effort=disabled` and can include instructions for long-running tasks. If any eligible channel maps `disabled` to another value, the GPT-6.3 Astra catalog hides Persistent. Persistent has no separate billing tier. Existing channel and pricing rules still apply to `service_tier`.

The catalog preserves `model_messages.persistent_instructions` and the optional `model_messages.persistent_turn_budget`. A supplied budget must include `instructions`, `deadline_template`, and `budget_seconds`. The `refresh_interval_seconds` field is optional.

Profiles declaring `freeform` patch tools or `code_mode_only` use visible Responses routes, including per-model protocol overrides. Inference requests containing Responses custom tools or their call history also exclude incompatible endpoints, avoiding silent tool removal. Ordinary requests retain existing protocol selection.

Automatic results are not stored in `settings.codexCatalog`. New associations, key permissions and client versions do not require reimport. A valid manual override takes precedence; clear it to restore automatic discovery. In automatic mode, a model is omitted only when neither its associated channels nor official release snapshots provide a usable complete profile. If every model is unavailable the endpoint returns 503. Third-party models can continue using channel metadata, inherited overrides or fixed complete definitions.

### Choose a baseline catalog

Open **Integrations → Codex compatibility → Import model catalog**. Previewing leaves the current source active. Applying a preview selects exactly one baseline for this instance.

| Source | How updates work |
| --- | --- |
| Official repository (default) | Scheduled and manual checks update the official baseline as before. |
| Catalog URL | Use a public HTTPS link that returns JSON directly, such as a GitHub Raw URL. Save it as a subscription to check this URL on the configured schedule. Open Import to preview and apply changes. |
| Local snapshot | Run the supplied command on the Codex machine and paste its output, or select a JSON file. An import without a URL subscription also creates a snapshot. Remote checks pause until a remote source is selected. |

Provide a JSON object with a nonempty `models` array of complete Codex profiles. The catalog limit is 1 MiB. The local command checks `CODEX_HOME` first and then the current user's `.codex` directory. It copies or prints the existing cache without refreshing it. The import stores the model list and optional `client_version` without requiring account credentials. The top-level `client_version` records which client captured the catalog. Only a model's own `minimal_client_version` sets a lower bound. For example, a `0.166.0` client can use a model without a declared minimum from a catalog captured by `0.171.0`. Select **Official repository**, preview and apply to return to the default source.

When an import or subscription changes a model’s effective minimum client version, the preview shows its old and new minimum. Older clients can still use compatible bundled or previously archived releases. Replicas sharing a database use the same saved source. A check started before a source switch cannot overwrite it.

The catalog URL is prefilled with [the catalog maintained in this repository](https://raw.githubusercontent.com/Syh1906/axon-hub/refs/heads/release/v1.0.x/catalogs/codex/models.json). You may replace it or use **Restore repository URL** to reset the input. New installations still use the official repository until you preview and apply another source.

**Model capability precedence.** The official repository, official release snapshots, catalog URLs and local JSON all resolve fields in the same order. Explicit outer model-card and context settings take precedence over handwritten Codex overrides. Unset fields inherit the baseline selected for the client version. The same order applies when a channel supplies a model missing from the official catalog. A dedicated maximum takes precedence over the context limit on the card. Blank form fields inherit. Codex accepts text, image and audio inputs. A card listing text, image and PDF therefore publishes text and image. Fixed profiles retain their saved baseline and apply current card and context settings when served. New previews include `catalogDefaults` for each model to identify edited capability fields. Use per-model `overrides` to force a value identical to its original catalog value. Older fixed definitions use their saved model values as the baseline.

When neither the outer form nor the handwritten override sets a field, official and channel-sourced profiles use existing route capability merging. Profiles imported from a URL or JSON keep their declared capabilities unless every compatible route visible to the key explicitly rules one out. For example, forcing Standard on every route removes Fast. If one route inherits the model declaration, Fast remains available. If every route has a maximum context limit, the largest available limit bounds the model window. Key permissions, tool protocol admission, Node REPL disablement and mandatory review still apply. Inference follows the selected channel's actual settings.

The preview compares baseline profiles. It does not publish model IDs, edit channel permissions or overwrite saved model definitions. A fixed model definition continues to use its saved profile. An inherited model follows the selected baseline with its field overrides, context settings and visible route restrictions. An explicit release pin still selects that release. Changes become visible when the client next requests its catalog.

### Official release snapshots and rollback

For a synchronized official-source entry, the model page sets the default and maximum context independently. When the model page and handwritten override leave the windows unset, an explicit maximum on a visible route's actual model (including a channel alias) caps the inherited values. For example, a route limited to 128,000 cannot advertise an upstream maximum of 872,000. Admin previews and automatic catalogs select profiles using the same tool protocol requirements. A saved definition is also checked against the caller's current routes before publication: a chat-only route cannot advertise Responses-only tools.

The last check records the most recent attempt, including unchanged or failed checks, and survives a restart. Neither case rewrites the catalog body. When the panel reads a later successful result, it clears the earlier check error.

Under **Integrations → Codex compatibility → Official model catalog sync**, Axon anonymously checks the [public Codex model file](https://github.com/openai/codex/blob/main/codex-rs/models-manager/models.json). Checks default to every 15 minutes; choose 5, 15, 30 or 60 minutes, or turn them off. **Check now** works independently of the schedule. Only a fully validated file replaces the saved copy. The panel shows upstream context, available reasoning levels and the default level; it does not represent an account-specific catalog or prove what a provider accepts.

Automatic discovery prefers an exact public model entry if it declares a compatible minimum client version and its tool protocol works on a visible route. Default and maximum context independently use the value on the model page, inheriting each blank field from upstream without writing to the model. Manual definitions, pins and caller visibility still apply. Changes appear on the next client fetch; the public source reports `official_public` and the content digest.

Available since `v1.0.0-beta10-fork.7.syh.19`. Existing automatic catalog configurations need no reimport: the rules below apply after upgrading. Complete third-party definitions remain supported.

AxonHub bundles the complete `models.json` from OpenAI Codex releases 0.166.0, 0.167.0 and 0.177.3. Original bytes, source URLs and SHA-256 digests are in `internal/server/biz/codexdata/`. Reading these snapshots requires no OpenAI credentials. Project, key and channel permissions still govern model access.

Gateway-initiated Codex model fetches and default request headers use 0.177.3. Supply your actual client version when querying the catalog. The official GPT-6.3 Astra profile requires at least 0.177.0 and a compatible catalog. With only the bundled files available offline, client 0.177.0 cannot use the newer 0.177.3 snapshot.

Dated variants of GPT-6.2 Sol, GPT-6.2 Astra and GPT-6.3 Astra can inherit the base profile while retaining their full outbound model ID. For these models, the catalog keeps Responses Lite and the persistent preset only when all eligible routes reach the same model family through official Codex. Audio input is currently omitted.

If an option is missing, check the endpoint-specific Responses URL first. If none is set, check every enabled upstream address, including backups. For GPT-6.3 Astra, each eligible route must support a fixed effort after applying its channel mapping.

Lookup uses the model page's exact **public model ID**, after resolving key aliases. An inherited definition can explicitly select a `sourceModelId`. No model names are guessed from prefixes, regexes or similarity, and no inference routes are added. Existing equally complete same-model channel metadata retains precedence. Official metadata fills missing profiles, different-model alias profiles, or a smaller set of non-`none` reasoning choices. Client tool protocols must still be compatible with a caller-visible route.

On the first request for a new client version, fetch `https://raw.githubusercontent.com/openai/codex/rust-v<version>/codex-rs/models-manager/models.json`, never `main`. Official and channel fetches run independently within the three-second catalog deadline. Public downloads have a 1.5-second timeout and a 1 MiB limit, send no channel credentials or caller authentication headers, and reject redirects. Validate the complete catalog before archiving immutable original bytes and their digest by version in the existing systems table. Archives are revalidated after restart. Failed updates never replace valid versions and are not retried for one hour.

If the exact release is unavailable, use the newest valid archive or bundled release no newer than the client. The `axonhub_catalog` entry records the official snapshot and requested client versions. If none applies, channel metadata can still be used; missing metadata only omits affected models and never blocks inference. Test each supported client's parsing: version ordering alone is not a compatibility guarantee.

Set these options in the server configuration and restart after changes:

```yaml
codex_catalog:
  disabled: false
  offline: false
  version: ""
```

`offline: true` uses bundled and archived snapshots without public downloads. `disabled: true` disables official snapshots. `version: "0.166.0"` pins the official source; an unavailable or too-new pin does not float to another official version, while channel metadata can still be used. Environment equivalents are `AXONHUB_CODEX_CATALOG_DISABLED`, `AXONHUB_CODEX_CATALOG_OFFLINE` and `AXONHUB_CODEX_CATALOG_VERSION`. Offline, disabled and server-pinned modes do not poll the public repository.

### Keep custom changes while following source updates

Use the existing **Codex manual override** JSON editor to save:

```json
{
  "mode": "inherit",
  "sourceModelId": "gpt-6.1-terra",
  "overrides": {
    "description": "My Terra configuration",
    "default_reasoning_level": "high"
  }
}
```

`sourceModelId` defaults to the public target ID. `overrides` follows JSON Merge Patch: objects merge recursively, arrays replace, and null removes fields. Other fields follow the source. `slug` cannot be overridden; the gateway assigns the callable name. The picker uses `display_name` from the model definition or its overrides. A missing or blank name falls back to the callable name. The gateway clears `upgrade` and removes `prefer_websockets` so the client controls transport. For every baseline, explicit outer model fields take precedence over `overrides`, as described under [Choose a baseline catalog](#choose-a-baseline-catalog). Tool compatibility uses the patched declarations. The final profile must pass catalog parsing and tool compatibility checks; a bad override affects only its model and cannot mutate the base snapshot. For modern instructions, patch `model_messages.instructions_template`, not only legacy `base_instructions`.

Add `"snapshotVersion": "0.166.0"` to pin this model to an official release for rollback. Its base model must exist in that version; failure does not silently select another model or a channel definition. Remove the pin to follow the client version again. Existing complete `clientVersion/model/models/routes` definitions remain fixed and are never automatically converted. **Preview available catalog metadata** returns a complete definition with official provenance and version when applicable.

Models absent from the official catalog, such as DeepSeek, continue using channel metadata or administrator-confirmed complete definitions. They can also use `mode: inherit` with an explicit third-party `sourceModelId` and custom differences. Official GPT instructions are never fabricated for unknown third-party models.

Official references: [Release snapshots and client schema](https://learn.chatgpt.com/docs/enterprise/roll-out-a-gateway#match-the-clients-schema), [Model catalog reference](https://learn.chatgpt.com/docs/enterprise/roll-out-a-gateway#model-catalog-reference).

The following workflow is optional.

### Configure catalog context windows

Set the default and maximum supported context windows in **Models → Edit → Model catalog context**, in tokens. Settings apply to every public ID under the model rule. The dedicated maximum takes precedence over the card’s context limit. The two window settings can be set independently.

Use **Channels → More → Model context** to configure windows for an actual upstream model. Channel settings and source metadata supply fields left unset by the outer form and handwritten override. Setting only the model maximum retains an available inherited default. The final default cannot exceed the maximum.

The Codex catalog uses only channels the key can access that also admit Responses clients. Models disappear when every associated channel denies this ingress. The base catalog supplies the candidate speed tiers, labels and order. For Fast or Ultrafast without a handwritten model override, the key must have a Responses route that can deliver the tier without a downgrade. An explicit model tier override changes the client catalog declaration. Inference still uses the selected channel’s actual tier configuration. An explicit channel tier setting takes precedence over upstream tier metadata. When a channel inherits its tier configuration, an imported profile supplies the model declaration. Official and channel-sourced profiles use route declarations and request-body overrides. For example, forcing `service_tier=default` prevents the channel from qualifying for Fast or Ultrafast. Saved route limits still apply. For official and channel-sourced profiles, omitted search, experimental tool and input modality declarations inherit the model profile. An explicit restriction narrows the result. Fixed definitions from those sources honor the saved capabilities of each channel and actual model before applying its explicit route limits. A saved route can enable search even if the model baseline disables it. Node REPL auto-review stays required if the base model or a visible route requires it.

For official and channel-sourced profiles, the gateway resolves each available route before merging their common capabilities for the requesting API key. In manual catalogs, missing context metadata on one route does not erase window limits or compaction thresholds declared by other visible routes. The model and channel context settings apply to automatic catalogs and existing manual definitions, changing only `context_window` and `max_context_window`. Clients see updates when they next fetch the catalog.

A channel model may serve several public models or aliases, so inherited limits depend on the model rule matched by each request. The channel dialog displays explicit channel overrides and labels blank fields as inheriting from the request-matched model. It does not infer a unique effective value from the channel model ID.

Published values do not increase the provider's actual capacity. Unconfigured fields are not replaced by hardcoded numbers; for example, `872000` is not a built-in default. Context settings cannot supply missing model instructions or tool metadata.

### Manual multi-channel model definitions

To pin or customize metadata, open **Models → Edit → Codex manual override (optional)**, enter the actual client request version used for import, and preview available catalog metadata. Import selects a complete client profile for each concrete public ID, keeping its instructions and tool settings separate from other IDs published by the same regex. It does not save model or channel configuration; newly fetched official snapshots are still archived as described above.

Review the profiles in `models`, the differences in `sourceDifferences`, and any route overrides you want to keep. Different source instructions, patch tools, web-search types, tool modes or multi-agent modes do not prevent previewing. Confirm, apply, then save. The catalog does not change channel capabilities: for example, `freeform` generates Responses custom tools, and the inference path still checks which routes can carry them.

Import does not pre-intersect source capabilities. `models[public ID].model` keeps that ID's instructions and inheritance baseline; each catalog-backed route stores its own `capabilities`. Only permitted routes constrain the result, and key aliases select profiles using their mapped target IDs. Edit route `limits` for manual reductions. `truncation_policy` clips local tool output and stays with the selected client profile; bytes and tokens are not interchangeable upstream context limits.

`settings.codexCatalog` stores the import request version in `clientVersion` and a `models` map keyed by public target ID. Each profile has `sourceChannelId`, `sourceModelId` and a complete `model`. `sourceDifferences` records source identities and differing field names without copying instruction text. Root `model` and provenance retain the legacy baseline; published definitions remain readable without forced migration. The optional `routes` array stores overrides. Each entry has integer `channelId`, actual upstream `modelId`, optional source `capabilities`, and narrowing `limits`, for example:

```json
{"channelId": 12, "modelId": "actual-model-id", "limits": {"context_window": 16000}}
```

Limits support context bounds, reasoning/service tiers, input modalities, experimental tools and API/verbosity/parallel-tool booleans. Official and channel-sourced profiles intersect route limits for fields without explicit model settings. For fields without an explicit model-page override, imported profiles keep each value allowed by at least one available route. Unknown limit fields are rejected; unknown model metadata is preserved. Reasoning and service tiers match by identity rather than description text.

An enabled model visible to the current project and key uses its saved definition directly. When you add a channel or change an upstream model mapping, any association without a matching route override inherits the model definition. It does not need reimport, separate confirmation, or a live channel catalog. Only visible associations contribute limits. The import version records the source; update the definition after a client upgrade if there is a real format difference. Clearing the definition restores automatic discovery.

The read-only admin GraphQL query `previewModelCodexCatalog(id, clientVersion)` requires channel-write permission. Save/clear through `updateModel.settings.codexCatalog`. Source request failures and invalid definitions retain warnings. Channels without a Responses catalog are not probed; valid ordinary model lists indicate absent metadata. Models omitted solely for absent metadata produce debug logs. `X-AxonHub-Catalog-Omitted` remains included in success and failure responses. Remote refresh has concurrency 4 and a total three-second budget. Inline JSON is read first, followed by explicit catalog URLs, Codex channels and official catalogs, then ordinary compatible endpoints. Valid OpenAI `data` lists are remembered as lacking complete metadata under the same identity, version and upstream cache rules. Authentication, connection and malformed-response errors are reported immediately. Known fields and complete model-message structures are validated before saving and after merging; malformed remote entries are isolated. Equivalent shell aliases and documented capability defaults are normalized. If no permitted model has a usable definition, the endpoint still returns an explicit 503 rather than inventing instructions.

### WebSocket Capability and HTTP Fallback

Concurrent HTTP requests for the same session share the initial WebSocket handshake. When the primary socket is busy and the endpoint supports independent requests, requests with full input can use up to two additional WebSockets. Both count toward the pool limit. The transport log records `parallel_full_input` as the reason. If all eligible sockets are busy, the request waits for an available socket or cancellation.

Requests with `previous_response_id` continue only on the socket that owns that response. Provider-managed conversations and requests on the same native WS stream remain sequential.

When both AxonHub gateways negotiate `X-Axonhub-Ws-Progress: 1` during the WS handshake, the default stream can report the start of reasoning in a Pong control frame. Refresh the request list on the serving instance to see provisional progress. The peer withdraws the previous signal when it retries. When the final stream confirms reasoning, the first event is recorded as `axonhub.reasoning.started`. Hover over the first-token time to see when the gateway delivered the first content and the first answer text.

The signal contains no response ID, text or tool arguments. It does not affect retries, billing or content delivery timing. Clients that do not negotiate progress receive the original Responses events.

The channel's **Supports WebSocket** checkbox declares capability without forcing client transport or changing the base URL. The client provider's `supports_websockets` setting and client version control whether it uses WS. For ordinary Responses requests, an HTTP client can use an upstream WebSocket. The channel’s [upstream transport setting](channel-management.md) controls selection. Automatic can reuse a verified route. Prefer WebSocket can try an unverified route and allows eligible HTTP fallback. WebSocket only requires WS even when the client uses HTTP.

When both the client and the upstream use WebSocket, AxonHub assigns each stream a distinct `Session_id`. If the upstream handshake includes `Session-Id` or `X-Session-Id`, AxonHub sets each of those headers to the same stream ID so the upstream receives consistent session identifiers. AxonHub keeps the original outbound session headers when forwarding an HTTP request over WebSocket or falling back to HTTP after a failed handshake.

If the provider supports a separate account header, [configure a stable hint per channel](request-override.md#preserve-upstream-account-affinity-across-reconnects). Streams sharing a hint still have independent continuation state.

To investigate a sudden cache drop, join `usage_logs.execution_id` to `request_executions.id` and compare adjacent execution start times for the same caller, session, and model. Calculate `prompt_tokens - prompt_cached_tokens` only when `usage_logs.prompt_cached_tokens_reported` is true. Read `cache` in the `request_executions.selection` JSON column directly. It is not part of the diagnostics copied from the UI. Missing evidence does not imply a miss.

- Compare tags only within one `scope`. Process restarts and caller changes rotate it. `in` identifies the incoming cache key, `out` the key on a confirmed upload, and `handshake` the session headers used to open the actual WS connection. `conflict` means values differ. Omitted tags indicate no observed value; `unknown` means indeterminate.
- `tools` compares the JSON representation of tool definitions. WS samples it before final frame encoding, so structural whitespace may change the tag even if the transmitted definitions are identical. In `transport.websocket` logs, `session_tag`, `cache_key_tag`, and `tools_tag` correspond to `handshake`, `out`, and `tools`. Match by execution ID first: logs may include values prepared for an unconfirmed upload.
- Check `connection`, `reason`, and `pool_miss` against the actual transport. `mismatch_at` and `mismatch_index` locate a history difference. `mismatch_detail` identifies changes such as IDs, content, or tool arguments. `digest_only` avoids expanding large items. Hybrid history ignores only structural JSON whitespace in large items, never spaces inside tool argument strings.
- Compare channel, credential reference, reasoning effort, and time gap. A new socket, full upload, or changed key alone does not prove account rotation.

Before `response.create` is sent, connection failures and handshake statuses `404/405/426/501/502/503/504` (or a JSON `200`) can fall back to the same channel's HTTP endpoint. A handshake 400 with an empty body or plain `Bad Request` can also fall back when a dual-transport channel has a configured HTTP endpoint. Authentication, rate-limit, and ordinary parameter errors do not trigger protocol fallback. Subsequent independent turns use fresh evidence for the selected endpoint, credential and model.

Safe fallback reuses the same request and execution record, retaining the fallback reason in the channel process. A successful HTTP result does not create a separate failed request. A `1013: no available account` disconnect after sending leaves the request outcome unknown and is not a pre-send fallback. This close message does not establish that the channel lacks WS support, so it does not permanently disable the channel's WS setting. A new request initiated by the client retains its own record.

If the upstream explicitly rejects a delta, AxonHub can send full input once on the same channel, model, endpoint and credential, even when ordinary retries are disabled. The client stays connected on success. Recovery requires a top-level `error` as the first WS event, code `previous_response_not_found` and status 400, 409 or absent. Codes and statuses must agree across fields. Neither the event nor its `error` object may contain `response` or `usage`, even if null. A 409 on the handshake or an ordinary HTTP request does not trigger continuation recovery.

- A matching live WS connection can continue by ID without a snapshot. If recovery needs missing history, the client receives `previous_response_not_found`. Remove `previous_response_id` and submit full input. If AxonHub compressed an HTTP client's full input to a delta, it reuses that input directly.
- `413 websocket_message_too_large` means the final request exceeds the target connection's advertised limit. No business frame was sent. Reduce the input and retry with the same parent response ID.
- A `response.failed` event, an error after `response.created` or any other event, a post-write disconnect, a timeout or a decoding failure leaves execution uncertain. AxonHub does not replay these requests. Recovery still requires budget and media checks and stops on failure.
- Continuation refusals, invalid input, output limits and cancellations do not force other sessions back to HTTP. In-stream 429, 401 and 403 errors still report rate limits or authentication failures without overriding a valid WS verification. Handshake failures follow the existing policy. An explicit management probe still requires meaningful model output and normal completion.

- Tool calls and reasoning count as meaningful output when the model completes normally. An empty traffic response neither shortens nor extends an existing WS verification. Token counts alone are not output evidence.

Open **Error details** in the request log drawer and select the failed attempt to inspect the WS phase, assessment, error frame status and close code. In copied diagnostics, a zero `webSocket.status` or `webSocket.closeCode` means no corresponding valid code was available. `seenEvent` indicates earlier events. `hasResponse` and `hasUsage` refer only to the failing frame. These fields do not require body storage and are not backfilled for older records.

`upstream_websocket_closed_1011` indicates an unexpected upstream disconnect. Across gateways you may see both error frame status 502 and close code 1011. Once the request was sent, lack of a first event does not prove non-execution. Check execution and usage records before resubmitting.

Check the channel process in request details for two executions of one request. The first shows “Upstream did not recognize the previous response ID”. The decision “Upstream rejected the delta; attempting recovery with full input” means recovery started, not that it succeeded. An explicit refusal releases the first reservation. Recovery has a separate budget check.

In the copied diagnostics, the first execution shows `delta` / `upstream_missing` with decision `continuation_recovery`. Successful recovery shows `full` / `restored`. To investigate upstream history loss, compare rejected deltas as a share of all deltas by channel and prior input token range. Include both executions in latency measurements. Adjust retention and capacity for frequent local expiry or eviction based on idle times and available memory. A larger local cache cannot prevent upstream history loss.

When both sides use WS, two consecutive explicit delta refusals followed by successful full recovery each time make AxonHub prefer full history for the next four turns. Request details show “Full history selected after repeated upstream continuation refusals”. Copied diagnostics show `adaptive_full` in `execution.transfer.history`.

The fifth turn tries a delta with the real request, not a separate probe. A successful delta restores normal operation. Each further refusal followed by successful recovery increases the interval to eight and then sixteen full turns, capped at sixteen. If the snapshot is incomplete or full history is estimated to exceed the peer's advertised message limit, AxonHub still prefers a delta on an available original connection.

The interval follows the last response on the same client connection, stream and upstream identity. A successful full restoration after losing the upstream socket counts as a full turn. `verified` confirms WS generation. To verify incremental continuation, check that the execution completed using `delta`.

Open **Admin → Request Handling → Forwarding → Responses WebSocket**. Each change saves only the selected setting. The instance checks for updates on incoming requests and keepalives. Existing connections reset their timers when the instance reads a new interval.

- **Local conversation cache** is on by default. For example, upload an image, then send just the tool result and the previous response ID. For a stateless Responses HTTP channel, the gateway restores the image and tool call, removes the ID and sends full input. Turning off caching leaves WS and live native continuation available. If restoration is required but unavailable, resend full input without the ID.
- **Idle retention** defaults to 30 minutes after the last completed response or warm-up on that stream. Choose **Until disconnect** to disable idle expiry. Shortening the interval uses the original completion time.
- **Cache limit per instance** defaults to 512 MiB across connections. It covers WS history, warm-ups and in-progress cache reservations, not total process memory. Expired entries go first. The gateway evicts the oldest idle streams only if it can free enough space. Active and queued streams remain protected. Lowering the limit may temporarily leave usage above it, blocking further growth. Reaching the 64 MiB connection limit does not evict unexpired history on other streams to make room for a new request.
- Even with caching off, `generate: false` requires temporary input storage. Idle retention and size limits still apply and remain adjustable. If the gateway cannot reserve space, it returns `websocket_context_limit_reached`.
- **Keepalive interval** defaults to 30 seconds. Keep it below the reverse proxy idle timeout. Gateway Ping and client Pong frames extend neither history retention nor the wait for model output.

The `x-codex-websocket-max-message-bytes` handshake header advertises 64 MiB per complete client WS message. Fragmentation does not increase the body limit. HTTP fallback may also require compacting the context first. Response events over 16 MiB use multiple frames within one JSON message. The WS writer returns `response_too_large` for a message over 64 MiB. Separate upstream limits can reject an event earlier: the default HTTP SSE decoder and the pass-through buffer after consumer attachment each allow 32 MiB per event. The upstream may have executed the request, so do not replay it automatically.

In request details, **Routing → Request transfer** compares client upload, restored body and upstream send sizes for each attempt. The restored size appears only when restoration occurred. Native continuation does not expand history for diagnostics. Compressed sizes appear separately. Counts exclude protocol headers and TLS overhead. An unrecorded send is not a zero-byte send.

Codex may send `response.interrupt` when new input or a subagent result arrives during generation. AxonHub acknowledges this control event on the client WS connection and stops the corresponding upstream call, including HTTP-only upstreams. By default it waits for the current output item to finish. Both Codex’s `mode: "discard_partial_items"` and the older `discard_partial_items: true` immediately discard unfinished items.

With this `mode`, the gateway sends `response.incomplete`. Older clients that omit `mode` still receive `response.completed`. Both include `incomplete_details.reason: "interrupted"`. The gateway retains completed reasoning items and tool calls for continuation without replaying the interrupted request. Interrupts affect only the specified response on the same connection. Late interrupts racing with normal completion are also acknowledged.

Normal native WS continuations prefer the original upstream socket, preserving `previous_response_id` and incremental input. The gateway also retains bounded recovery history as immutable per-turn segments: each turn's new input and complete output are retained once, sharing preceding segments. Healthy continuations do not flatten history. The existing 64 MiB retention budget is shared across lanes on each client connection and includes JSON, segment bookkeeping, and item indexes; existing output-capture limits still apply. Exceeding the budget disables complete local recovery without blocking incremental continuation on a valid original socket and response ID.

With a Responses HTTP or WS upstream and complete history, intentional interruptions register completed output items as recoverable history for the current lane. Chat Completions, Anthropic, and other converted upstreams are not certified as complete Responses recovery history and do not gain response-ID continuation through this change. When the next turn references that ID, or the gateway knows before sending that the original socket expired or was evicted, complete retained history can be expanded into a new response with the old ID removed. Following turns return to incremental sends. Recovery preserves current parameters and input after plugin/body overrides, does not replay the interrupted generation, and does not require disk body storage. Page notifications retain their original representation under the channel-neutral contract below and are adapted before sending to the final selected channel. A valid credential or final account/address change on the same permitted channel releases the old strict origin binding only after complete history is expanded and the old ID removed; missing history still fails. Incomplete history returns `previous_response_not_found`; the client must clear the old ID and send full context. A disconnection discovered only during this turn's write or read still has a potentially ambiguous execution outcome and is never automatically replayed.

Local WS recovery is restricted to the same client connection and `stream_id`. Cross-connection recovery, cross-lane forks, and `response.steer` are not supported. Closing the client connection releases its WS history and upstream connections. A same-lane continuation that returns a 4xx or 5xx clears the referenced parent response. Send full input without the old ID on the next turn. The only exception is a local `413 websocket_message_too_large` before dispatch: reduce the input and retry with the same ID. An upstream 413 does not qualify.

If the original socket disappears just before sending and a new handshake fails after history restoration, HTTP fallback requires proof that the request was not sent, both protocols on the same upstream, and successful identity, media and billing checks. If the HTTP upstream disconnects after receiving the request and the outcome is unknown, the gateway does not automatically retry or switch channels.

HTTP continuation uses a separate history cache. An HTTP request in the same project with the same API key may reuse complete history from WS even after the WS cache is disabled or the connection closes. Disk copies for continuation require both request and response body storage to be enabled.

Published legacy `transport=websocket` and WS URLs are read as capability declarations. Editors recognize both the published `supportsWebSockets` flag and persisted standalone `openai/responses-ws` endpoints. Unchecking also removes the standalone WS endpoint while preserving ordinary Responses configuration. HTTP and WS share the Responses address, which should accept both POST and Upgrade requests.

Upstream Responses error events may omit an HTTP status. When a request fails before output starts, AxonHub's HTTP error response uses 502 while retaining the upstream error code and message; explicit upstream error statuses remain unchanged. This conversion only determines the client response and does not alter the recorded upstream status or retry decisions. Streams that have already started continue to report failure through error events.

An explicit `upstream_stream_read_error` without an available HTTP error status can enter the existing retry flow. Output must not have started, replay must remain safe, and retry budget must remain. Complete-history continuations prefer their original source and can use eligible fallback channels or addresses. Unresolved upstream response IDs retain origin requirements. Delivered output or an uncertain send outcome prevents replay.

For an upstream 429, AxonHub sets a channel cooldown from the seconds or date in `Retry-After`, capped at five minutes. A missing or empty header sets no cooldown. An invalid nonempty value sets a 60-second cooldown. A blocked attempt does not reach the channel, consume RPM, incur charges, extend the cooldown or trigger credential disabling. Ordinary requests and complete-history continuations can use eligible fallback channels. Requests that still depend on an upstream response ID stay with their original source.

When a cooldown leaves no channel available, the default response is 429 with the remaining wait in `Retry-After`. A [final error rule](channel-management.md#distinguish-upstream-rate-limits-from-key-budget-errors) can turn both upstream 429 responses and cooldown errors into 503 responses. The gateway still observes the cooldown but omits the original 429 wait header on the 503 response. Unmatched upstream errors follow the system's upstream error policy.

### Native tools and routing

Tool search, deferred loading, custom tools, and encrypted tool arguments require an eligible Responses endpoint. This also applies to ordinary functions and tool history when the channel maps the request to `gpt-6.1-sol`, `gpt-6.1-terra`, `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6.3-astra` or a dated `-YYYY-MM-DD` snapshot of the last three models. Routing for text-only requests stays the same.

If the matching model associations offer only Chat endpoints, AxonHub rejects these tool requests before dispatch. For `no_compatible_endpoint`, check the mapped model, the Responses endpoints, the disabled endpoint list, and the conversion policy. WebSocket is optional.

Channel restrictions on web search and image generation also apply to `additional_tools` at the top level and inside `input`. To restrict which tools may run, use `allowed_tools` in `tool_choice`. AxonHub excludes endpoints that cannot preserve the restriction.

An item's `id` identifies the item itself. The `call_id` pairs the call with its result. For client-side search, return the same `call_id` and preserve the `status` and the array of tool definitions in `tool_search_output`. Server-side search can have a null `call_id`. When item events conflict with the final result or a tool call is still marked incomplete, AxonHub skips automatic history reconstruction from that data. Supply the full history to continue.

### Claude Code tool search and media input

Enable individual capabilities under **Channels → Transform options → Responses tools and media**. All four default to off. Changes apply to new requests. Check support on the mapped model and provider account before enabling them.

| Option | Behavior |
| --- | --- |
| Claude Code tool search | Maps client `ToolSearch` in Messages to `tool_search` on eligible Responses models. The client returns authorized deferred tools through `tool_reference` blocks. Forcing a deferred function through `tool_choice` sends its ordinary declaration. If the conversation already contains `tool_reference` blocks, the gateway preserves them and keeps other unloaded functions hidden. |
| Native audio input | Forwards inline `input_audio.audio_url` data or an authorized `file_id`. The `has_audio` model association condition recognizes `input_audio`. The gateway neither fetches external URLs nor calls transcription. |
| Client video reads | Use `execution: client` on both `input_video_reference` and `video_read`. The client retains the video and returns metadata, frames or audio segments with the matching `call_id`. |
| Hosted video reads | Use `execution: server` on both. The gateway forwards an authorized upstream file reference. The provider extracts frames. |

The `has_video` model association condition recognizes `input_video_reference`. Declaring `video_read` alone does not count as video input.

Native media requires a Responses endpoint mapped to `gpt-6.3-astra` or a dated snapshot. Register upstream files in the server's `server.responses_file_grants` list and restart to load changes. Each entry requires the numeric project, user, API key and channel IDs (`project`, `user`, `key_id`, `channel`), the execution's `upstream_ref` derived from the [endpoint and account](../../../internal/server/biz/responses_continuation_route.go), and the lowercase hexadecimal SHA-256 digest of the exact file ID (`file_sha256`). Missing or mismatched grants block dispatch. Debug request bodies retain a media summary. Continuation history follows the session storage policy.

- For standard API key channels, set `key_ref` to the upstream credential reference `keyRef` from the same execution. Changing keys requires a new grant. Never enter the raw key.
- For OAuth channels, omit `key_ref`. The gateway checks the upstream account ID and refuses dispatch if it cannot identify the account.
- Client video results must match the parent call's type, ID and requested interval. Include both the call and its result in the current input when using compact.

#### Local MP4 files with Codex OAuth

This feature defaults to off and is independent of hosted video reads. Under **Channels → Settings → Codex OAuth video reads**, set the global default or suspend reads. Each direct Codex OAuth channel represents one account and can inherit, enable or disable the feature. Suspension takes precedence and blocks new uploads and subsequent rounds while allowing deletion. Local video requires direct HTTP access. WebSocket-only channels, custom proxies, alternate addresses and header overrides prevent local reads.

1. Authenticate with an API key and send multipart `POST /v1/files` with `purpose=user_data` and one `file` field. The gateway accepts MP4 files with a video track up to 32 MiB. Files stay in process memory for 15 minutes and disappear on restart. Route upload, inference and deletion to the same instance.
2. Use the same project, user and key for non-streaming `POST /v1/responses`. Include a single user message with text and a file reference, and a single server-side `video_read` tool. This path excludes WebSocket, compaction, other tools and audio tracks. Replace the example model and file ID.

```json
{
  "model": "gpt-6.3-astra",
  "stream": false,
  "input": [{"role":"user","content":[
    {"type":"input_text","text":"Summarize the visible actions."},
    {"type":"input_video_reference","execution":"server","file_id":"file-axon-video-example"}
  ]}],
  "tools": [{"type":"video_read","execution":"server"}]
}
```

3. After admission, the gateway uploads the original to ChatGPT once per external request. A request can run up to four reads and five separately billed model rounds, with at most 12 frames per read and 16 MiB of encoded frames in total. Each round uses its own pricing and usage. Earlier charges remain if a later step fails. Before extracting more frames, the gateway checks the caller's request, token and cost quotas. The final `usage` aggregates all rounds. With cost injection enabled, `usage.cost` sums the individual charges.
4. Delete the local copy with `DELETE /v1/files/{file_id}`. Both file operations also support the `/files` prefix. The gateway attempts to end the remote read session. Local deletion or expiration does not guarantee deletion of the copy on ChatGPT.

### Cross-Thread Delivery and Tool Outputs

Codex can represent a task delivered by another thread as a standalone tool output with `id`, `namespace`, `name`, and `output`. If the receiving thread did not make the corresponding tool call, the output has no `call_id`. The output item's own `id` must not substitute for a call ID.

When `function_call_output` omits `call_id` or provides a blank string, supply a nonempty `name`. These notifications require Responses. They retain `retain_across_windows`, sender, recipient and extension fields while using the output processed by prompt protection. A null `call_id` triggers a parameter error.

Tool results with a real `call_id` still match by call ID. A `custom_tool_call_output` retains its type even when its matching call exists only in the response referenced by `previous_response_id`.

This does not require enabling WebSocket on the client. Direct HTTPS and safe WSS-to-HTTPS fallback before sending share these conversions. The upstream must still support standalone tool outputs. For a missing-`call_id` error, first compare these fields in the inbound and outbound requests, then check upstream support. Switching transport does not establish field compatibility, and ordinary HTTP parameter errors do not trigger protocol fallback.

### Per-channel Page context compatibility

Codex Desktop may attach standalone `agent.codex_apps_open_page` and `agent.codex_apps_selected_page_part_N_of_M` outputs when submitting a message. Even without an open Page, it sends `page_id: null` to clear earlier Page state. These notifications do not answer a model-issued tool call and have no `call_id`, so a new chat can still receive HTTP 400 from a provider that requires one.

For a Responses channel with this confirmed incompatibility, enable **Channels → Transform Options → Codex Page context compatibility**. It defaults to off and is stored as `settings.transformOptions.codexPageContextCompatibility`. Matching standalone Page outputs are represented as user-role text explicitly marked as untrusted external data, retaining the original notification fields, content, ordering, fragments, and null state. They are not user instructions, are never promoted to system/developer messages, and receive no fabricated call IDs.

Ordinary tool results, cross-thread deliveries, and unrecognized inputs retain their existing behavior. Adaptation runs immediately before dispatch for this channel, covering body pass-through, reconstructed requests, and restored continuation history. A fallback channel with the option off still receives the original input. Execution details record the adapted body actually sent. Turning the option off restores the original forwarding behavior without a client transport change or database migration.

### Persistent reasoning and effort updates

To use [persistent reasoning](https://developers.openai.com/api/docs/guides/persistent-reasoning) with GPT-6.3 Astra on a compatible Responses channel, set `reasoning.experimental.persistent.deadline` to `"24h"`, include `{"type":"clock"}` in `tools` and omit `reasoning.effort`. AxonHub rejects `background: true` for persistent requests because it lacks background task retrieval and cancellation. Connection timeouts and concurrency limits still apply.

To renew a deadline, explicitly append a `configuration_update` with the new deadline after the tool result. History recovery preserves existing clock and deadline items without requesting a renewal.

With `store: false`, AxonHub includes `reasoning.encrypted_content` in `include` from the first persistent request. Append every item in `response.output` to the existing input in order, then add the new message and send the tool list again. Keep encrypted reasoning, clock and deadline items, and each assistant message’s `phase`.

Fixed effort levels are `low`, `medium`, `high`, `xhigh` and `max`. For example, if a request starts at `low`, later selects `max` and the channel maps `max` to `high`, the initial effort stays `low`. The last effort update and execution record use `high`. Summary-only updates leave effort unchanged. Service speed is tracked separately.

When you use `previous_response_id`, channel mappings apply only to effort settings submitted in the current turn. For GPT-6.3 Astra, omit `temperature`, `top_p`, `top_logprobs` and the `message.output_text.logprobs` entry in `include` to avoid a field error.

### Complete Continuation History and Mode Billing

Restoration follows `previous_response_id` through every ancestor until a complete starting request or cached ancestor is available. Each lookup retains the current key and project scope. The 1 MiB limit controls cache admission, not usable history size: larger records can be used directly for the current request. Missing, cyclic, or malformed ancestors never produce partial input.

Native HTTP may retain the ID for upstream restoration. Transports requiring complete local input, including Codex HTTP and WS-to-HTTP bridging, reject missing history. Storage failures preserve their real cause and stop ineffective retries; cancellation stops immediately. Database failures are not mislabeled as missing history.

Only historical input and output are restored. The current model, `service_tier`, and other parameters remain current; previous usage and billing tiers are not inherited. See [Cost Tracking](cost-tracking.md#fast--ultrafast-and-long-context-costs) for pricing and markers.

### Related Documentation
- [Tracing Guide](tracing.md)
- [OpenAI API](../api-reference/openai-api.md)
- README sections on [Usage Guide](../../../README.en-US.md#usage-guide)


## beta12 compatibility endpoints

When Codex compatibility is enabled in system settings, use `/codex/responses`, `/codex/models`,
and `/codex/api/codex/accounts/check`. Existing `/v1/responses` and model catalog configurations remain available.
The compatibility model list uses this fork's aggregated catalog and the caller's model permissions.
Catalog metadata never grants inference access. Image generation and editing use `/codex/images/generations`
and `/codex/images/edits`; the selected inference channel must support the corresponding native image endpoint.
