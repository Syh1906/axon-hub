# Channel Configuration Guide

This guide explains how to configure AI provider channels (like OpenAI, Anthropic, DeepSeek) in AxonHub.

## Intercept provider notices delivered as successful replies

Open **System settings → Request processing → Reply rules** and select the global scope or a channel. The channel actions menu also opens its rules. The default configuration has no active rules.

1. Add the Gemini suspension notice example. Under the sample test tab, paste assistant text, a client record containing `message.content`, or a Gemini response containing `candidates`. Run the test to see the matching rule and client message.
2. The example checks the notice’s opening sentence and appeal URL before the first visible output. It handles split text, nonbreaking spaces, newlines and an optional leading `image`. An ordinary answer containing the appeal link alone passes.
3. Save the rule to activate it. A match returns HTTP 502 and the configured message, and stops gateway retries by default. The execution in request details shows the matching rule names.

Channels inherit global rules by default. Custom mode merges both scopes. Smaller priority numbers run first within each stage, with channel rules first in a tie. Off disables all reply rules for the channel. Saving a channel rule in inherited mode selects custom mode. Rules saved while the scope is off take effect when you select custom mode.

| Stage | Available operation |
| --- | --- |
| Upstream response received | Inspect status, headers, a non-streaming response body or an upstream error body. Successful streams expose response metadata at this stage. |
| Before first output | Buffer and join visible text before the stream starts. Configured prefixes release ordinary replies as soon as their start differs. |
| Stream event | Replace or remove visible text in the current event, or end the stream with an error. Previous events have already reached the client. |
| Before retry | Match earlier rule names in this attempt, the upstream status or the attempt number. Each new attempt starts with an empty match history. |
| Before final error | Set the HTTP status, message and optional JSON error body. After streaming starts, the gateway keeps the committed HTTP status and sends the configured content in the final error event. |

First-output inspection defaults to 4096 buffered bytes and 1500 milliseconds after the first event, with a maximum of 256 events. The Gemini example returns its configured error if a possible notice prefix remains unresolved at the limit. A slow ordinary reply sharing that prefix can also trigger the fallback. Increase the limit or turn off the rule’s incomplete-prefix option to change this behavior. If only metadata has arrived at the limit, pass mode releases it and still checks the first visible text when it arrives. A match then ends the stream with a protocol error because the HTTP status has already been sent.

Advanced JSON edits the same rule as the form. A header condition takes the header name in `path`. A JSON condition takes a GJSON path such as `error.message`. Regular expressions use Go’s RE2 syntax. A rule can record a match before running its terminal action. Set `body` to a JSON object on a pre-stream error action to supply a complete client error body. The sample tester evaluates supplied content. Live streaming also depends on chunk boundaries and timing.

The Gemini example still inspects the first visible text after leading newlines or nonbreaking spaces, even when the inspection timeout releases that whitespace. For a rejected reply, execution details can show up to 1024 bytes of redacted text. Disabling response-body storage also disables excerpt storage.

To test a previously matched rule, enter a sample such as `{"stage":"retry","status":403,"attempt":1,"matchedRules":["Suspension notice"]}`. The **Test sample** button in the footer runs the current form or JSON draft.

## Distinguish upstream rate limits from key budget errors

If a client treats upstream rate limits as an exhausted local key budget, configure the gateway to return HTTP 503 after it runs out of eligible fallback channels.

1. Open **System settings → Request processing → Reply rules**. Select the global scope or a channel and set the rule mode to **Custom**.
2. Add a rule at **Before final error**. Under **Conditions and actions**, set **HTTP status** to match `429` exactly.
3. Choose **Return protocol error**. Enter status `503`, code `server_is_overloaded` and a message such as “The model is busy. Please try again later.” Enable and save the rule.

This rule covers both upstream 429 responses and the gateway's `channel_upstream_cooldown` errors while the provider asks it to wait. Request details distinguish the two sources. To match only cooldowns, select **All conditions** and add an exact match on the JSON path `error.code` for `channel_upstream_cooldown`.

Local key and group budget denials still return `429 insufficient_budget`. The rule also leaves local channel requests-per-minute limits and queue rejections unchanged.

## Duplicate channel names and tags

Channel names may repeat. The existing channel ID remains the stable identity; names, providers and tags are display and classification fields. Creation, duplication and bulk import preserve the requested name. Creating separate channels for multiple API keys also keeps that name without automatically numbering it. Renaming or retagging a channel does not merge its requests, costs or bindings. Tag-based routing still responds to tag changes.

API-key profiles, profile templates, project profiles and model exclusions select and save channels by ID. Same-named options include tags, provider and `#ID`, with search by name, tag or ID. Adding another channel or removing one selection does not replace a selected same-named channel. Model associations and API-key channel priorities also distinguish these options.

In channel settings, drag a tag by its grip or text to change its display order. After saving, the channel list and consumption leaderboard use that order.

For channels with the same name, the consumption leaderboard shows the first two tags and the provider under the name, with a `+N` count for any remaining tags. Click this line to see all tags, the remark and the channel ID. You can search by name, tag or provider. The details stay visible even when a search leaves only one of the same-named channels. Historical periods also use the current tag order.

Display fields are fetched in one batch, never per row. Channel edits refresh only the channel leaderboard. Current channel labels are attached separately from cached usage aggregates, so retagging does not recompute historical costs. Dashboard costs are matched by channel ID, keeping same-named channels separate.

### Restoring same-named channels

JSON backup format 1.7 and later include a credential-free channel manifest, also for price-only, model-only, key-configuration-only and usage-only backups. New-format channel restores create new records with new target database IDs by default. Under **Storage & operations → Backup → Choose channel restore targets**, select source and target channels by name and tags, then select skip, overwrite or error for conflicts. Overwriting or reusing an existing channel requires an explicit target. Multiple source channels cannot share one target. Partial backups without channel configuration offer existing targets only; the server also rejects attempts to create channels without restorable configuration. Older price-only backups expose source names from their price entries, allowing an explicit choice between same-named targets.

The actual source-to-target ID mapping is reused for prices, requests, usage, model associations, API-key channel priorities and pending budget tasks. Older formats still match unique names; ambiguous names require a target instead of selecting the first match. Older configuration backups without sufficient channel references require a channel backup or explicit targets; IDs from another database are never assumed to identify the same channel.

Every usage entry for a request is restored, including retries within one channel and attempts across channels, instead of keeping only the first entry. Restoring to the same targets again preserves existing entries and fills missing ones; an older backup does not overwrite later settlement updates. When restoring a 1.7 channel backup again, explicitly select the original target channels, or the new-format default still creates new channels.

Ent upgrades the channel-name index from unique to non-unique while preserving channel IDs and data. Once duplicate names exist, the old unique constraint cannot represent them. Resolve duplicate names or restore a pre-upgrade backup before downgrading.

The channel list loads in batches and renders only rows near the viewport, measuring expanded details at their actual height. Trailing batches are released after upward scrolling stops. The back-to-top button occupies space in the footer instead of covering its text. Appended batches check upstream refresh state only for new channels; today's usage aggregation is restricted to the requested channels before grouping.

Hover, focus or click **Today's usage** to see requests, tokens, historical cost and cache-hit rate by actual model. Hit rate divides cache-read tokens by all input tokens; no input displays an em dash. Missing execution models fall back to request models, and missing prices remain marked. Today's totals and model details load together on entry or explicit refresh. Hover, focus and reopening display that prepared result without a statistics request. The explicit balance refresh also refreshes today's usage independently of provider success.

The card shows actual and standard totals separately, with **Standard cost (1×)** for each model. Standard cost retains historical prices, accelerated modes, tiers and schedules while removing channel/key cost multipliers; it never reprices using today's model catalog. It uses persisted amounts before cost multipliers, or historical snapshots/versions for older records, including zero and mixed multipliers. Missing evidence displays an em dash or a clearly marked partial total. On page entry or explicit refresh, the server aggregates models for the requested channels and day together. Standard pricing evidence is parsed only for unprepared or changed usage rows; later reads reuse the internal numeric values. Hovering issues no query, and actual billing and budgets remain unchanged.

The channel list refreshes every 5 seconds at the top and pauses while browsing farther down. Today's totals and model details update on entry or explicit refresh. Probe records are cached for one minute without periodic polling. Upstream balances and multipliers follow each channel's synchronization settings, rather than the list's 5-second cycle.

JSON backup 1.8 includes plugin packages, configuration, and storage when **Include system configurations and plugins** is selected. New imports receive new installation IDs, remain disabled, and have permissions and network grants cleared for review before enabling. An existing plugin with the same plugin ID and its storage are preserved. Older backups without plugin data leave installed plugins unchanged.

## Tag priorities and quick list settings

The channel list shows tags and displays **Priority**, **Weight**, and **Cost multiplier** together by default. Clicking a priority opens a compact popover with the global value above all of the channel's tag overrides. A list filter never hides or disables other tags in this editor. Empty tag values inherit the global value; an empty global value inherits model associations. Save writes all values atomically. Cancel, Escape, or clicking outside discards drafts. Long tag lists scroll while the title and actions remain visible.

Without a single-tag filter, the list shows the global value. Channels without a global value retain their previous display: the smallest configured priority on their own tags. A single-tag filter shows its override or inherited global value; **Inherit** means neither is configured. This display does not broaden request tag scope.

**Priority and weight** saves both columns for a tag in one transaction. Global and tag priorities accept integers from -2147483648 to 2147483647 and may repeat; smaller values are tried first (for example, -1 precedes 0). An empty priority or **Reset all priorities** restores only priority inheritance and preserves channel weight. Weight is shared across the channel, with larger values first. Quick multiplier changes retain existing model cost items and create the normal price-history version.

Effective priority is **API Key override → matching tag default → channel global value → model association**. Key tags take precedence over project tags. Requests without tags also use the global value, falling back to model associations when unset. Exclusion-mode tags provide no tag defaults. Overlapping tags use the smallest explicitly configured tag priority, then the global value when none is configured. For example, with global 10, tag A set to 14 and tag B empty, A uses 14, B uses 10, and A+B uses 14. Only already permitted, model-compatible candidates are reordered. Availability, failure backoff, and existing session reuse still apply; the configured load balancer chooses among equal priorities and weights.

Column headers temporarily change list order. **Default sorting** stores a field and direction in the current browser for subsequent visits. Priority sorting uses the displayed value described above. Entries inheriting model associations follow configured numbers. Priority and multiplier sorting covers the entire filtered result before pagination. List order never changes request routing.

## Channel prices and model prices

Requests without an independent channel price use the resolved model's standard price and the channel/selected key's effective multiplier. Creating, editing, bulk creating/importing channels and synchronizing supported models never copy model prices into channel overrides automatically. Model price changes affect new requests while historical requests retain their pricing evidence.

**Sync model prices** in the pricing dialog is explicit: it matches concrete supported channel model IDs against exact, prefix, suffix and regex model rules, replaces matching prices in the form, and creates independent overrides only on Save. Unmatched prices remain unchanged; a standard price can also be selected manually.

Runtime requests match enabled models only. Manual sync retains the management reference scope: enabled and disabled model prices are eligible, while archived models are excluded.

For example, client ID `gpt-6.1-sol` may match `^gpt-.*-sol$` and map to upstream alias `vendor-sol`. Automatic fallback uses the client-matched rule's price unless the channel has an explicit `vendor-sol` price. Manual sync instead matches `vendor-sol`; it does not infer which of potentially several client models maps to that alias. Exact matches win, then rule priority and ID determine the winner. A winning model without a price remains unpriced rather than falling through to another rule.

Existing channel prices, including previously copied prices, remain independent; explicit zero prices also take precedence. Delete a channel price and save to restore model fallback; supported-model synchronization will not recreate it. Duplicating a channel copies its existing independent prices only. Historical request pricing snapshots remain and do not write channel price rows.

## Add supported models from model management

In the channel create/edit form, click **Add from model list** below supported models. Search, select individual entries, or select/clear the current filtered results. Already supported IDs cannot be added twice. Exact models expose their model ID; rule models expose only concrete configured public IDs. Rules without public IDs require manual concrete names, never the rule expression itself.

**Add selected** updates the form; saving the channel persists the change. Entries are manual models and survive automatic synchronization. This does not create model associations or verify provider support.

## Upstream balances and per-key rates

When a New API console and its model endpoint use different addresses, open **Balances and rates → Accounts and authentication** and edit **New API management URL**. Save the console's base URL, including its installation path, before adding an account. All New API account checks, balances and rate lookups on the channel share this address. Model requests use the channel URL. Clear the management URL to restore the default.

Click **Upstream balance** in the channel list, then open **Sync settings**. Existing channels start with queries disabled. The URL, proxy and API keys are reused from channel configuration; supported endpoints are detected automatically.

When identifying a site for the first time, AxonHub uses a source that returns a balance. If several succeed, it prefers New API, then Sub2API, then Billing. Channels with a known source or a linked account keep using that source.

The channel list refreshes balances, rates, and today’s local usage independently. If a query fails, the list keeps any balances returned by successful queries and identifies what could not be updated. New API account balances and key quotas are queried separately. If account authentication fails, the rate details show that the rate lookup was skipped.

On entry, the list shows saved balances and rates and automatically refreshes only channels due for a check. Manual refresh still requests fresh data. During a batch refresh, each row shows its result and becomes available for another refresh as soon as that channel finishes. If a Sub2API balance and rate arrive far apart, one may appear while the refresh icon is still spinning for that channel.

AxonHub requests Sub2API balances with `GET /v1/usage?view=balance`. Sites that support this view can skip historical, daily and per-model statistics. Wallet and subscription results may omit lifetime spending. For a rate-only key or missing subscription, an explicit `balance_available: false` clears the previous amount and shows the balance as unavailable. AxonHub also reads the full response from older sites that ignore the parameter, without making a second request. Response time depends on the upstream implementation.

| Provider | Additional configuration | Query support |
| --- | --- | --- |
| New API | No account is required for key limits. Current group rates require an account access token. The account ID is filled automatically when possible; otherwise the form asks for it. | Key limits, verified account balance and the user-specific rate of the key's current group |
| Sub2API | No additional account token or ID | Wallet balance, key limits or subscription allowance; versions exposing `/v1/sub2api/billing` also return the current effective token multiplier |
| Official DeepSeek | Reuse the channel URL and key | Wallet balances from `/user/balance`, preserving every currency; no group rate |
| Moonshot / Kimi API platform | Reuse the channel URL and key | Available balance from `/v1/users/me/balance`; CNY for the Chinese endpoint and USD for the international endpoint; no group rate |
| Compatible Billing gateway | Reuse the channel URL and key | Direct balance, or limit and usage; remaining allowance is calculated only for an explicitly matching period; no group rate |
| Unsupported or older versions | Keep the manual multiplier | Unsupported endpoints stop automatic attempts and can be detected again manually |

One channel represents one upstream, group or plan, and multiplier. Its keys may belong to different accounts. Put different rates in separate channels; key selection inside a channel does not prefer the lowest rate.

Add accounts under **Accounts and authentication**, then assign keys in **Key management**. New API account access tokens come from the upstream personal settings and are distinct from calling keys. Saving verifies the account; its keys share that authentication. Key lookup runs directly within the authorized account, including newly created keys without usage logs. Unverified identity or rate information stays explicit; names, suffixes and matching amounts are not identity evidence. Sub2API needs no additional token, and only explicitly returned account balances are totaled. Creating a New API or Sub2API account automatically assigns the sole unassigned channel key to that account; existing assignments are preserved. For Sub2API, DeepSeek, Moonshot and compatible Billing, the first successful query creates a default local account if no account or legacy authentication exists, and assigns only the queried key. Other keys retain their assignments or remain unassigned. This local grouping does not establish a remote account ID. New API retains its account authorization flow.

Saved New API tokens and channel keys can be revealed, hidden and copied through explicit actions requiring channel management permission. Tokens change only when replaced; reopening or verifying a connection does not require re-entry. Missing account authentication or assignments affect balance and rate queries without blocking otherwise valid model calls.

Selecting an account in Key management immediately saves that assignment. New API account balances are queried independently using that account's authentication. Key search failures, unsupported groups or missing rates do not undo your selection or hide a retrieved account balance. Failed group checks are labeled **Group unconfirmed**, rather than **Unmatched**, and use the manual multiplier. If account authentication itself fails, the previous balance is retained with a stale status and the error; multiple keys still count the same account only once.

The main list displays account totals and, for multiple keys, the actual key count. Hover to preview up to three keys or click to open the full details. Channel balance refreshes query only enabled keys linked to an account. The refresh button reports the result, including when the check was skipped because no keys qualified. Unassigned keys remain visible in the details and do not affect the completeness of linked account totals.

Each account is counted once, key quotas are excluded, and different currencies remain separate. Missing, failed, or stale account balances are marked as partial or unavailable. Disabling a key preserves its known account balance. Unknown units remain raw quota units.

Official wallet hostnames select their native endpoint directly, removing inference path suffixes such as `/v1` and `/anthropic`. Gateways preserve their mount path and are detected from the response structure. For an unlinked wallet channel previously marked unsupported, use **Detect endpoints** or **Detect again** in sync settings, or query an individual key in the details.

The three new sources query balances independently of rates and use the manual cost multiplier. Unassigned wallet results remain visible in key details but are excluded from account totals. Billing responses with unspecified ownership scope are shown per key as upstream allowance, not added to wallet totals; a single-key channel can show this allowance in the list. If the limit period is unavailable, details show the calendar-year usage query range, limit and usage without subtracting them. A period with time-of-day or timezone offsets must exactly match the usage request's UTC date boundaries before a remainder can be calculated; the displayed usage range reflects the dates actually sent. Unlimited allowance is not unlimited wallet money.

**Key management** includes labels, account assignments, key priorities, individual enable/disable, reveal/copy, bulk import, tests and deletion. New channels can contain multiple keys, which are queried individually after saving. Each management action takes effect when submitted; at least one key remains enabled, and disabling a key does not interrupt in-flight requests. Click a priority number to edit its integer value. The default is 0, and lower values take precedence. Selection first narrows enabled keys to the lowest priority value. **Reuse session key** reuses a key only within that group; disabling reuse selects randomly within the group for each request. Channel-level session routing is unchanged.

- Opening Channels or changing pages displays cached data first. Channels with automatic sync on query only enabled, linked keys whose results are due for refresh. The default interval is 10 minutes.
- The row refresh button queries one channel immediately; the details view can query one key. **Query once** remains available with sync disabled.
- **Refresh current page** only refreshes channels shown on the current filtered page, skipping disabled sync. It does not query other pages and is disabled while replacement filter results are pending or empty. Entering another page queries only due results and reuses fresh snapshots. Unsupported key endpoints do not prevent querying a configured New API account balance.
- Keys refresh sequentially within each channel, with up to three channels in parallel. A failed key does not stop the remaining keys or roll back successful results. The page reports failures so they can be refreshed again.
- Enabled channels following upstream rates also synchronize rates in the background. Query failures do not affect channel availability or other keys.
- Saving with sync disabled switches to manual mode and retains the previous results. Temporary failures may retry when due. Authentication failures and unsupported endpoints stop automatic attempts until configuration is corrected or a manual refresh is requested.

Manual mode always uses the manual value; refreshing only updates the reference. Following mode applies the actual selected key's multiplier. A channel normally shows one rate; inconsistent groups or rates remain visible in details with a prompt to split channels. Saving a quick multiplier edit switches back to manual mode. List sorting uses the currently applied rate, taking the minimum only when an inconsistent range exists; it does not affect request routing.

Successful rates survive temporary failures for at most 30 minutes. Expiry or a known upstream time boundary switches to the manual fallback, marked as estimated. Price, request time and multiplier are fixed for each attempt; see [cost tracking](cost-tracking.md#fixed-per-key-cost-multipliers).

## Multiple upstream addresses and interface paths

While creating or editing a channel, choose **Manage addresses** below Base URL. Add primary and backup addresses for the same upstream, each with a name, enabled state and priority. Smaller priorities are tried first, and at least one address must remain enabled. Changes save with the channel; cancel discards the draft. Connectivity tests originate from the AxonHub server without generating model output or changing priorities. An HTTP response does not prove credentials or model availability.

With **Automatic failover** enabled, connection failures, response timeouts and 5xx responses can move a model request to the next address while keeping its model and key. Attempts consume the existing same-channel retry budget and overall deadline. HTTP 401, 403 and 429 do not trigger address changes. Exhausting addresses returns control to normal channel handling. Streams are not replayed after content reaches the client. Account synchronization still uses the channel Base URL.

**Interfaces and paths** combines default and custom interfaces, showing paths, selected addresses and final URLs. Interfaces inherit the channel address list unless an explicit interface-specific address is configured. Per-model interface settings remain in the advanced section.

Data migration `v1.0.0-beta10-fork.7.syh.5` turns ordinary legacy single addresses into the first address and retains existing authentication as an account. Only keys with proven ownership in historical snapshots are assigned automatically. Backup restore preserves authentication, labels, assignments and address settings; query caches are excluded.

Regular channel rows are 88px high. Model summaries show at most two lines plus `+N`; hover or focus to preview full names, or click the summary to open the existing model editor. Tags are also bounded. Creation time is hidden by default and can be enabled in column settings. Priority, weight and multiplier editors focus and select the numeric input immediately.

A **channel** is AxonHub's connection to an AI provider. Think of it as a "provider connection line" — each channel connects to one AI service (like OpenAI, Claude, or DeepSeek).

Through channels, you can:
- Connect to multiple AI providers simultaneously
- Set up model name conversion rules
- Enable or disable providers
- Configure multiple API Keys for load balancing

## Where Channel Model Mapping Fits in the Request Flow

Channel model mapping is the **last** step in a three-layer pipeline. For the full picture, see [Request Processing Guide](../getting-started/request-processing.md#core-concept-three-layers-of-model-settings).

In short: **API Key Profile renames → Model Association selects channel → Channel renames → Send upstream**

## Creating a Channel

### Basic Steps

1. Go to AxonHub management interface → **Channel Management**
2. Click **New Channel**
3. Fill in basic information:
   - **Name**: Give your channel a name (e.g., "OpenAI Main", "DeepSeek Backup")
   - **Type**: Select provider type (OpenAI, Anthropic, DeepSeek, etc.)
   - **Base URL**: API address (usually use the default)
   - **API Key**: The key from your provider

### Configuration Examples

**OpenAI Channel:**

| Field | Value |
|-------|-------|
| Name | OpenAI Main |
| Type | openai |
| Base URL | https://api.openai.com/v1 |
| API Key | sk-your-openai-key |
| Supported Models | gpt-4o, gpt-4o-mini, gpt-5 |

**DeepSeek Channel:**

| Field | Value |
|-------|-------|
| Name | DeepSeek China |
| Type | deepseek |
| Base URL | https://api.deepseek.com/v1 |
| API Key | sk-your-deepseek-key |
| Supported Models | deepseek-chat, deepseek-reasoner |

## Multiple API Keys

Multiple API keys for the same upstream, group or plan, and multiplier can share one channel. Assign keys from different accounts to their respective accounts. Put keys with different multipliers in separate channels.

Simply add all keys in the API Keys field, one per line:
```
sk-key-1
sk-key-2
sk-key-3
```

### Load Balancing

- Selection first narrows enabled keys to the lowest priority value; priorities default to 0 and lower values take precedence.
- With session key reuse enabled, the same Trace ID prefers its previous key while that key remains enabled and belongs to the current best-priority group.
- With reuse disabled or no Trace ID, each request randomly selects a key within that group; selection is not round-robin.
- Disabled keys are excluded from subsequent requests. Switching to a backup address within a request keeps the already selected key.

## Model Renaming

AxonHub provides multiple mechanisms to rename or alias models at the channel level. When a request arrives, the channel resolves the request model to the actual upstream model through the following priority chain:

1. **Direct match** — the request model is directly in the Supported Models list
2. **Extra Model Prefix** — adds a prefix alias for all supported models
3. **Auto-Trimmed Model Prefixes** — strips known prefixes from supported models to create trimmed aliases
4. **Model Mappings** — explicit `from → to` alias pairs

> **Note**: If multiple mechanisms produce the same request model name, the first match wins (based on the order above).

### Model Mappings

**When do you need model mappings?**

When you want the client to use one name, but send a different name to the upstream provider.

**Common Scenarios:**

1. **Client uses simplified names**: Client requests `gpt-4`, but OpenAI receives `gpt-4o`
2. **Unify model names across channels**: Both `claude-sonnet` and `gpt-4` point to the same actual model
3. **Legacy compatibility**: Old model names automatically map to newer versions

**How to Configure:**

In the channel's **Settings** → **Model Mappings**, add `from → to` pairs:

| From (Client Requests) | To (Sent to Provider) |
|------------------------|----------------------|
| gpt-4o-mini | gpt-4o |
| claude-3-sonnet | claude-3.5-sonnet |

**Note**: The target model (`to`) must be in the Supported Models list. If the target model is not supported, the mapping is silently ignored.

### Extra Model Prefix

Adds a **prefixed alias** for every model in the Supported Models list, allowing clients to request models with or without the prefix.

**Use case**: You want to namespace all models in a channel under a common prefix (e.g., `deepseek/`).

**Example:**
- Supported Models: `deepseek-chat`, `deepseek-reasoner`
- Extra Model Prefix: `deepseek`

The channel now accepts **both** of the following request formats:
- `deepseek-chat` → sends `deepseek-chat` upstream
- `deepseek/deepseek-chat` → sends `deepseek-chat` upstream

This is useful when you want to differentiate models from different channels that share the same name — clients can prefix the model with the channel's namespace.

### Auto-Trimmed Model Prefixes

Automatically **strips specified prefixes** from model names in the Supported Models list, creating trimmed aliases. This is the inverse of Extra Model Prefix.

**Use case**: Providers like OpenRouter or SiliconFlow add vendor prefixes to model names (e.g., `openai/gpt-5.4`). You want clients to request using the short name `gpt-5.4` without manually creating mappings for every model.

**Example:**
- Supported Models: `openai/gpt-5.4`, `anthropic/claude-sonnet-4`, `deepseek-ai/deepseek-chat`
- Auto-Trimmed Model Prefixes: `openai`, `anthropic`, `deepseek-ai`

The channel now accepts both the original and trimmed names:
- `gpt-5.4` → sends `openai/gpt-5.4` upstream
- `claude-sonnet-4` → sends `anthropic/claude-sonnet-4` upstream
- `deepseek-chat` → sends `deepseek-ai/deepseek-chat` upstream
- `openai/gpt-5.4` → still works as a direct match

> **Tip**: This is the recommended approach for providers that use vendor-prefixed model IDs. It enables batch model ID rewriting without having to create individual model mappings.

### Lowercase Model Name

When enabled, model name matching keys are converted to lowercase. Enable when channel-provided model names contain uppercase letters, to balance load with other lowercase model names. The actual model name sent to the provider retains its original casing.

**Example**: Converts `GLM-5.1` to `glm-5.1`, allowing the channel to share load with other channels that provide `glm-5.1`.

> **Note**: When enabled, model names that differ only in case (e.g., `GPT-4` and `gpt-4`) are treated as the same model. In case of collision, the highest-priority entry wins (direct > auto_trim > mapping > prefix).

### Visibility Controls

Two options control which model names are exposed in the model list (e.g., when clients call the `/v1/models` endpoint):

| Option | Effect |
|--------|--------|
| **Hide Original Models** | Hides the original (direct) model names. Only transformed names (from prefix, auto-trim, or mapping) are shown. |
| **Hide Mapped Models** | Hides the `from` names of model mappings. Only the original model names are shown. |

**Example — Hide Original Models:**
- Supported Models: `openai/gpt-5.4`
- Auto-Trimmed Prefixes: `openai`
- Hide Original Models: enabled

The `/v1/models` response only shows `gpt-5.4`, not `openai/gpt-5.4`. Both names still work for requests.

**Example — Hide Mapped Models:**
- Supported Models: `gpt-4o`
- Model Mapping: `gpt-4` → `gpt-4o`
- Hide Mapped Models: enabled

The `/v1/models` response shows `gpt-4o` but hides `gpt-4`. Both names still work for requests.

## Testing and Enabling Channels

### Test Connection

Before enabling a channel, test the connection:

1. Find your channel in the channel list
2. Click the **Test** button
3. Wait for the result
4. If successful, proceed to enable

### Enable Channel

After testing passes, click **Enable**. The channel status changes to **Active** and can now receive requests.

## Base URL Special Configuration

### Default URLs

| Provider | Default Base URL |
|----------|-----------------|
| OpenAI | `https://api.openai.com/v1` |
| Anthropic | `https://api.anthropic.com` |
| DeepSeek | `https://api.deepseek.com/v1` |
| Gemini | `https://generativelanguage.googleapis.com/v1beta` |

### Custom URLs

For proxies or private deployments, you can modify the Base URL.

**Disable automatic version appending**: Add `#` at the end
```
https://custom-proxy.example.com/api#
# Actual request: /api/messages (no /v1 added)
```

**Fully raw mode**: Add `##` at the end
```
https://custom-gateway.example.com/api##
# Actual request: /api (no version or endpoint added)
```

## Multi-Protocol Endpoints and Model Protocol Overrides

Clients send requests to AxonHub, which selects a channel and sends an upstream request. Configure the two protocol surfaces separately. Using the same protocol does not imply raw-body pass-through.

### Endpoint Configuration

Define upstream capabilities in the channel menu under **Endpoints & Protocols → Upstream endpoints**:

- Each endpoint consists of `api_format`, an optional `base_url` (inherits the channel Base URL when empty), and an optional `path` (replaces the protocol's default path; version appending is skipped when set).
- Each channel type ships with built-in default endpoints (e.g. zhipu provides `openai/chat_completions`, `zhipu_anthropic` provides `anthropic/messages`); custom endpoints can add other formats or override same-named ones.

### Endpoint Auto-Detection

Enter a Base URL and API key in **Add Channel**, then expand **Endpoints and protocols** to probe the draft. For an existing channel, open **Endpoints and protocols → Upstream endpoints**. **Probe and adapt** sends real requests that may incur upstream charges, including image and audio generation. Enter a test model or use automatic selection. With multiple channel addresses, probes use the highest-priority enabled address and respect endpoint-specific URLs. A video probe submits a job and checks whether the upstream accepted it.

Each row shows the outcome and evidence for the tested model. Codex search requires search results, the Responses image tool requires an image, and WebSocket requires a completed response over a native connection. Authentication failures, rate limits, unavailable models, timeouts and unexpected responses are inconclusive.

Newly discovered capabilities start disabled. Enable or disable individual rows. Repeating the probe preserves configured endpoints and previous choices. **Create** or **Save** applies the changes to routing. Cancel discards the edits.

### Model Protocol Overrides (ModelProtocols)

Further restrict a model's upstream formats in the **Model upstream protocols** tab:

```json
{ "model": "glm-5.3-flash", "apiFormats": ["openai/responses", "openai/chat_completions"], "enabled": true }
```

- `apiFormats` expresses priority in configuration order. An exact client-format match wins; otherwise use the first format allowed by the channel policy that can preserve the request's requirements. Same-protocol mode never forces conversion to another protocol.
- Enabled overrides may only reference `api_format`s the channel already provides (default or custom endpoints), validated on save; overrides are cleaned up automatically when a model is removed from the channel's supported list.
- Endpoints, ingress policy and model overrides are saved atomically. Cancel leaves them unchanged.

### Client protocol access and conversion

Configure two independent options under **Endpoints & protocols → Ingress & conversion**:

| Setting | Default | Effect |
| --- | --- | --- |
| Allowed client protocols | All compatible protocols | Selecting specific protocols allows only the checked Chat Completions, Responses, Messages and Gemini formats to use this channel. |
| Cross-protocol conversion | Allow conversion | Same-protocol mode skips a channel without a matching upstream. Model retries and final dispatch enforce the same policy. |

For example, to keep a Messages-only channel from serving converted requests, allow only **Messages** and select **Same protocol only**. Chat requests may still use other channels. Channels without a policy retain automatic conversion.

Responses HTTP and WebSocket belong to the same protocol family and may adapt transport. Same-protocol mode does not guarantee that native tools, server state or encrypted content work across providers; raw-body pass-through remains a separate setting. This policy applies only to chat, not dedicated image or audio APIs. Existing AI SDK chat adapters remain available under “All compatible protocols” but are excluded by a specific four-protocol allowlist.

The existing settings JSON stores `protocolPolicy`: `allowedProtocols: []` allows all protocols and `sameProtocolOnly: false` permits conversion. Restoring these defaults removes restrictions. No database migration is needed.

### Protocol routes overview

Open **Gateway → Protocol routes** in the administration navigation to inspect enabled public chat models by client protocol. Expand a model for upstream model IDs, protocols, channels and exclusion reasons. Responses offers separate HTTP/SSE and WebSocket ingress views.

- Same-protocol, converted, conditional and excluded counts are deduplicated by channel, using its best usable route when multiple upstream models match. Conditional routes are counted separately and show their conditions in the detail view. Aliases for the same actual model are filtered by protocol before retaining the first usable alias. When unknown request conditions may change the outbound protocol, separate rows show those branches; association order and request conditions determine which is used.
- This is a service-wide view requiring system-level `read_channels`; it does not inherit the current project. API key permissions, projects, quotas, health gates, request tools and continuation state can further restrict actual candidates.
- History requires system-level `read_requests`. It reads only successful execution metadata from the last seven days matching ingress, public model, channel, actual model and upstream format, and only executions started after the model and channel's last edit. The displayed time is the successful request's start, not its completion; later body cleanup or metadata changes do not count as a new success. Missing permission or a failed read shows “History unavailable”; no record shows “Unverified in last 7 days”. Past success does not establish live availability or support for every feature.
- Lists use 20-model pages, debounced search and on-demand channel/history details. Entering the page refreshes configuration; there is no background polling or automatic upstream call. Regex models expose only explicitly published IDs, not regex expressions as model names.

### Requests whose meaning cannot be preserved

Automatic conversion requires an upstream that preserves the requested controls. Chat accepts only an omitted `n` or `n: 1`; other values are explicitly rejected. Requests with `stop` do not select Responses. Probability requirements exclude the current Messages, Gemini and Ollama adapters and prevent Chat/Responses cross-protocol conversion; this includes Responses `include: ["message.output_text.logprobs"]`. Native Chat and Responses HTTP/WebSocket probability requests remain supported. DeepSeek Chat now rejects `json_schema` instead of silently weakening it to `json_object`; custom Chat paths retain DeepSeek thinking adaptation. Chat requests do not fall back to image-only or other non-chat endpoints.

### Responses HTTP and WebSocket endpoints

Responses has two distinct endpoint formats:

| `api_format` | Transport | Default request path |
|---|---|---|
| `openai/responses` | HTTP | `/v1/responses` |
| `openai/responses-ws` | WebSocket | `/v1/responses` |

Configure both formats on the same channel when the channel can serve both
transports. The endpoint format is the source of truth for the outbound
transport. A WebSocket scheme in a legacy endpoint is normalized to
`openai/responses-ws`; a legacy HTTP Responses endpoint remains
`openai/responses`. Existing explicit HTTP-only and WebSocket-only endpoint
sets remain single-mode until they are saved with a new configuration.

For a request whose inbound format matches an allowed endpoint on the selected
channel, AxonHub selects that exact format first. If no same-format endpoint is
available, it selects the first allowed endpoint using the configured endpoint
order and converts the Responses request, response, or event envelope between
HTTP and WebSocket. This fallback does not change the channel ranking or make
an Images or Models request a Responses request.

For model protocol overrides, list the exact formats the model may use:

```json
{
  "model": "gpt-5",
  "apiFormats": ["openai/responses", "openai/responses-ws"],
  "enabled": true
}
```

The override may reference only endpoint formats already available on that
channel. Use the same channel for a Responses continuation whenever possible.
If the selected transport or channel changes and AxonHub cannot certify the
complete prior input, the request is rejected before upstream dispatch rather
than sent with incomplete history.

### Responses continuation and bounded recovery

`previous_response_id` is bound to the channel, endpoint origin, model,
authentication identity, and WebSocket connection generation that produced it.
Native WebSocket continuation sends the next delta on its matching live
upstream session. A stale, missing, expired, or over-budget context cannot be
silently replayed on another endpoint or channel.

When the complete context is unavailable, AxonHub returns HTTP 400 or a
WebSocket error with code `previous_response_not_found` and asks the client to
resend the full input without `previous_response_id`. This recovery error does
not enter ordinary channel failover. One failed WebSocket lane does not close
unrelated lanes on the same downstream connection.

The current bounded defaults are 16 MiB for one retained HTTP record or stream
capture, 64 MiB for aggregate retained payload, and 128 MiB for one frame or
queued frame per downstream connection. Exceeding a retention budget removes
optional replay history, but keeps valid native response identity when the
provider session can continue. If a later turn needs history that was not
retained, the client must resend the full input.

**Example** (GLM Coding Plan channel, three endpoints + override):

| endpoint | api_format | base_url |
|---|---|---|
| 1 | `openai/chat_completions` | `https://open.bigmodel.cn/api/coding/paas/v4` |
| 2 | `openai/responses` | `https://open.bigmodel.cn/api/v1` |
| 3 | `anthropic/messages` | inherits channel Base URL (`https://open.bigmodel.cn/api/anthropic`) |

| Client | Inbound protocol | Selected outbound | Converted? |
|---|---|---|---|
| Claude Code | `anthropic/messages` | `anthropic/messages` | No |
| Codex | `openai/responses` | `openai/responses` | No |
| OpenAI SDK | `openai/chat_completions` | `openai/chat_completions` | No |
| Codex (override limited to chat) | `openai/responses` | `openai/chat_completions` | Yes |

### Provider Family Routing

Custom chat endpoints select the channel family's native transformer instead of the generic OpenAI one (the generic transformer assumes `/v1` and produces wrong URLs for non-`/v1` upstreams):

| Channel types | Transformer | URL version |
|---|---|---|
| zhipu / zai (incl. `*_anthropic`) | zai | v4 |
| xiaomi (incl. `xiaomi_anthropic`) | zai | v1 |
| doubao / volcengine (incl. `*_anthropic`) | doubao | v3 |

Family transformers also apply provider dialect handling: strip `metadata`, clamp `user_id` to 6–128 characters, and convert `reasoning_effort` to `thinking.type`.

## Reasoning Effort

Unified effort values: `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`.

### Channel Mapping (ReasoningEffortMapping)

Configure `{from, to}` entries in the channel **Transform Options**; the first matching `from` wins. The mapping is applied once before outbound conversion and affects every client and every outbound protocol (chat / responses / messages), including the native effort marker in Anthropic metadata.

### Conversion Rules

- Anthropic messages: the client's native expression wins (`adaptive` / `budget_tokens` round-trip verbatim); explicit effort passes through unchanged (including `max` and `xhigh`); `minimal` is normalized to `low` (the only automatic conversion).
- OpenAI chat / responses: `reasoning_effort` / `reasoning.effort` pass through unchanged.
- If the upstream rejects a level, its original error is forwarded to the client; incompatible levels can be remapped via the channel mapping.

## Force 1-Hour Prompt Cache

Anthropic prompt caches expire after 5 minutes by default. In human-agent collaboration, gaps between requests often exceed 5 minutes while waiting for a reply or stepping away, and the whole prefix must then be written again. With **Force 1-Hour Prompt Cache** checked in the channel edit dialog, every existing cache breakpoint in Anthropic Messages requests sent to that channel (`tools`, `system`, message content including `tool_result` content, and the top-level `cache_control`) is set to `ttl: "1h"`, including breakpoints added by AxonHub and pass-through request bodies.

- Only the TTL of existing breakpoints changes; no breakpoints are added, and requests without prompt caching are unchanged.
- Only requests sent in Anthropic Messages format are affected; other outbound formats are not.
- No `anthropic-beta` header is added; add one with a header override if the upstream requires it.
- Whether the upstream actually caches for 1 hour is up to the upstream. Billing follows the 5-minute / 1-hour cache write split reported in the upstream response, not the request; responses reporting only a total are billed at the base cache write price. See [Cost Tracking](cost-tracking.md#cache-write-variants-anthropic) for 1-hour write pricing.
- In request logs, the model column shows a 1-hour cache icon after the outbound protocol and pass-through icons. It lights up when the request's billing includes 1-hour cache writes and stays gray otherwise, so it always matches billing and does not depend on this switch. In that case the Usage card in request details also shows a "1h cache" badge. Requests that only read an existing 1-hour cache without writing do not light it up.

## Channel request settings

Open **Request settings** from a channel row's action menu.

Enable the channel’s Responses WebSocket endpoint to choose its upstream transport in Request settings. Automatic uses recent model verification. Prefer WebSocket lets ordinary HTTP requests try WS after verification expires and allows HTTP fallback after eligible handshake failures before dispatch. WebSocket only requires WS for ordinary Responses requests. Background jobs and the compact endpoint continue to use HTTP.

- **Stream first response timeout** waits for the first upstream stream event. It does not limit later event gaps or specifically measure the first visible token.
- **Non-stream response timeout** waits for the complete non-streaming response.
- **Request tier (Responses)** defaults to **Use supported tiers** with Fast and Ultrafast unchecked and downgrades allowed. Alternatively, force standard, Fast or Ultrafast.
- **Do not reuse session channel** prevents session-based preference or ownership binding to this channel. Normal selection can still choose it.
- **Allow built-in image generation** is enabled by default. When disabled, requests containing the `image_generation` tool skip this channel and continue selecting another permitted channel. The tool remains in the request.

Forced tiers run after generic body overrides and apply to pass-through requests. Each outgoing Responses HTTP/WebSocket attempt uses its own channel settings. Standard, Fast and Ultrafast send `default`, `priority` and `ultrafast` respectively. New channels and channels explicitly saved with the new policy also apply it to eligible Responses-to-Chat Completions conversions. Messages, Gemini and Ollama chat adapters can serve standard requests, including accelerated requests when a downgrade is allowed or standard is forced. Messages sends `standard_only`. Direct Chat Completions, image requests and `/responses/compact` retain their own handling.

With both boxes unchecked the channel supports only standard. Eligible matches for the requested tier take priority. When none remain and retry limits permit, Ultrafast can fall back to Fast or standard, and Fast to standard. A standard downgrade omits `service_tier`. Select **Skip this channel** to prohibit downgrades. A pool of legacy forced-tier channels retains its routing order until an operator saves the new request policy. Existing channels retain their configuration. Saving the new request settings replaces legacy pass-through.

Choose the billing policy in the same dialog. **Prefer upstream response** is the default for new channels. A reliable final tier determines the charge. Responses estimates and unconfirmed settlements use the tier actually sent. A Fast request downgraded to standard with no upstream tier costs the standard rate. **Client request** uses the original tier. **Fixed tier** estimates and settles using the chosen model rate regardless of the tier sent or returned.

Tool permission filtering stays within the project and API key's channel scope and applies regardless of request body pass-through.
If every eligible candidate disables the tool, the gateway returns HTTP `503` with code `image_generation_tool_not_allowed` and message `没有允许内置生图工具的可用渠道。` (no available channel allows the built-in image generation tool). The request is recorded as a routing failure without an upstream attempt.
Ordinary requests without this tool and standalone image endpoints such as `/v1/images/generations` and `/v1/images/edits` are unaffected. Existing channels without the setting remain enabled.

Leave timeouts empty to inherit the system setting, enter `0` to remove that channel-specific timeout, or enter a positive integer in seconds.
The overall request deadline still applies. Every attempt uses the selected channel's values, including after failover.
Explicit channel timeouts work even when retries are disabled; inherited system values retain their existing retry-policy activation rule.
Once content has been sent to the client, a timeout does not replay the request through another channel.

The session switch covers both ordinary stickiness and health-gated ownership. It does not disable Responses `previous_response_id` context restoration,
exclude the channel, or guarantee a different channel on every request. It is off by default.

## Streaming Pass-Through and Retry

With retry enabled, stream metadata stays private until the first meaningful content event.
Pass-through buffers raw events during this pre-read phase without blocking the transformed stream.
Each attempt is limited to 4096 raw events and 64 MiB of event data, type, and ID bytes before
the consumer attaches, including events ignored by protocol conversion. Exceeding either limit
fails the request without retrying or exposing partial attempt data. After attachment, events
remain ordered and the bounded delivery channel applies backpressure.

This prevents long empty-thinking streams from deadlocking, but does not send early heartbeats
or shorten the wait for meaningful content. Client and proxy timeouts still apply to that wait.

## FAQ

### Q: Connection test failed?

- Check if the API Key is correct (no extra spaces when copying)
- Verify the Base URL is accessible
- Check if your provider account has sufficient credits

### Q: "Model not found" error?

- Confirm the model is in the Supported Models list
- Check if model mapping is configured correctly
- Verify the channel is enabled

### Q: How to set up multiple API Keys?

Enter all keys in the API Keys field, one per line. The system will automatically rotate them.

### Q: How to restore a disabled API Key?

Go to channel details, find the key in the **Disabled List**, and click **Restore**.

## Related Documentation

- [Model Management Guide](model-management.md) - Configure model-channel associations
- [API Key Profiles Guide](api-key-profiles.md) - Configure model mappings and permissions
- [Request Processing Guide](../getting-started/request-processing.md) - Understand the full request flow

## Default tags and stable rows

**Default provider**, next to **Default tags**, lets you search and select one provider group, with image groups selected separately. **Save and apply** filters the list immediately and returns to the first page. Reopening the channel page restores the provider, shows the provider tabs, and applies default tags as well. The preference is saved in the current browser only. Save **All** or **Clear (all)** to remove the default restriction. Cancelling, closing the dialog, or temporarily switching providers does not change the saved default. A provider with no matching channels shows an empty list instead of all channels.

Default tags stores zero, one or multiple tags in the current browser and applies them when opening the page. Empty means all tags; multiple tags match any. Temporary filters and reset do not overwrite the saved preference. Multiple tags resolve matching IDs from channel summaries, followed by server filtering, ordering and pagination. A single tag shows its override or inherited global value; multiple tags follow the no-single-tag display rules above. Channel and model rows change background color on hover without scaling.
