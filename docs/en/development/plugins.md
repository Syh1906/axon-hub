# Plugins

---

An AxonHub plugin is a `.axplugin` zip. An owner uploads it under **Plugins** (`/plugins`), grants a subset of the manifest, and enables it. This guide describes the revised, unpublished contract. Hook signatures, registration, and return handling are implemented in the runtime and example scripts; see the [implementation status](../../solutions/plugin-system/README.md#9-任务管理). pluginApiVersion remains 1.

## What a plugin can do

- **Events.** Export `onEvent` and list any of the eight open events in `events`.
- **Request hooks.** `onRequest` runs once per request, before quota enforcement, model permission checks, model mapping, and routing. `onAttempt` receives the target protocol JSON body on each matching attempt, after protocol conversion, pass-through, and body adaptation, before channel overrides. A change from `onAttempt` applies only to that attempt.
- **Pages.** Each `ui.pages` entry is a sidebar item and a full-page iframe.
- **Plugin KV.** `ctx.kv` and the page GraphQL KV fields read and write the same rows. Keys belong to this installation.
- **Host-proxied fetch.** `ctx.fetch` in `plugin.js` and `axonhub.fetch` in a page send HTTP through the host. The URL must match a granted `network` rule.

`onRequest` may change `model`. The model permission check and model mapping that follow use the new model. Both request hooks leave `stream` equal to the input. `onAttempt` also leaves `model` equal to the input for that attempt.

The eight events:

| Event | When it is published |
| --- | --- |
| `channel.auto_enabled` | A channel is enabled again automatically |
| `channel.credential_disabled` | An upstream credential is disabled |
| `channel.credential_enabled` | An upstream credential is enabled |
| `request.attempt_failed` | One upstream attempt fails |
| `request.failover` | Routing switches away from the current channel |
| `request.failed` | The request fails after its attempts |
| `request.completed` | The request succeeds |
| `api_key.quota_exceeded` | An API key exceeds its quota |

The event object uses camelCase. Credential events carry a fingerprint and a mask, never the credential text. Events do not include the request body or the response body. Delivery is at most once. A plugin does not receive an event it caused. `onEvent`'s return value is not applied; a throw or a timeout drops that delivery and does not retry it.

These four names belong to the existing webhook notifier and are rejected in `events`: `channel.auto_disabled`, `provider.quota.warning`, `provider.quota.exhausted`, `provider.quota.recovered`.

### Event payloads

`event` in `onEvent(ctx, event)` is a plain JS object. Every event has these fields:

| Field | Type and meaning |
| --- | --- |
| `id` | string, event UUID |
| `type` | string, one of the event names above |
| `severity` | string; current events use `info`, `warning`, or `error`, as listed below |
| `occurredAt` | string, UTC RFC 3339 timestamp |
| `subject` | object containing related entities; unavailable members are omitted, not set to `null` |
| `data` | object containing event-specific data; `{}` when there is none |
| `origin` | string; `""` for ordinary business events, `"plugin:<plugin id>"` for plugin-caused events |
| `depth` | number; `0` for ordinary business events, incremented for subsequent plugin-caused events |

The shapes of `subject` members are below. Every `id` here is numeric, and `model` is a string; these IDs are not GraphQL global IDs.

| Member | Shape |
| --- | --- |
| `channel` | `{ id, name, type, baseUrl, status }`; all fields except id are strings |
| `credential` | `{ fingerprint, masked }`, both strings; an ordinary key's fingerprint is the first 12 hex characters of its SHA-256 hash; both values are `"oauth"` for OAuth |
| `model` | Model name; omitted when unavailable |
| `apiKey` | `{ id, name }`, with a string name |
| `project` | `{ id }` |
| `request` | `{ id }` |

The subject column lists members that may be provided. A member can be absent when the request has not been persisted, there is no API key (for example, Playground), or no upstream credential was obtained. Check for a member before reading its fields.

| `type` | `severity` | `subject` members | `data` fields and types |
| --- | --- | --- | --- |
| `channel.auto_enabled` | `info` | `channel` | `{}` |
| `channel.credential_disabled` | `warning` | `channel`, `credential` | `errorCode: number`, `reason: string`, `expiresAt: string or null` (UTC RFC 3339; null means no expiry) |
| `channel.credential_enabled` | `info` | `channel`, `credential` | `trigger: "manual" or "expired"` |
| `request.attempt_failed` | `warning` | `channel`, `credential`, `model`, `apiKey`, `project`, `request` | `attempt: number`, `statusCode: number`, `errorType: string`, `errorMessage: string` |
| `request.failover` | `warning` | `channel` (being left), `model`, `apiKey`, `project`, `request` | `toChannelId: number`, `toChannelName: string`, `attempt: number` (the attempt being left) |
| `request.failed` | `error` | `channel` (last channel), `model`, `apiKey`, `project`, `request` | `statusCode: number`, `errorType: string`, `errorMessage: string`, `attempts: number` |
| `request.completed` | `info` | `channel`, `model`, `apiKey`, `project`, `request` | `latencyMs: number`, `promptTokens: number`, `completionTokens: number`, `attempts: number`, `stream: boolean` |
| `api_key.quota_exceeded` | `warning` | `apiKey`, `project`, `model`, `request` | `profile: string` (quota profile name), `window: { start: string or null, end: string or null, endInclusive: boolean }` |

`attempt` is the attempt number; `attempts` is the attempt count. An unavailable count is `0`. `statusCode` is `0` when no HTTP status is available; `errorType` is `""` when unavailable. Request error messages are truncated to 512 UTF-8 bytes. Token counts are `0` when usage is unavailable, which does not prove that no tokens were consumed. Quota window start/end values are UTC RFC 3339 timestamps; `null` means that side is unbounded, and endInclusive indicates whether the end boundary is included.

```js
export function onEvent(ctx, event) {
  if (event.type !== "request.failover") return;
  const channel = event.subject.channel;
  if (!channel) return;
  ctx.log.info("request failover", {
    eventId: event.id,
    fromChannelId: channel.id,
    toChannelId: event.data.toChannelId,
    attempt: event.data.attempt,
  });
}
```

## Closed capabilities

These names are rejected or absent. They have no author API in this version:

- Response hooks (`onResponse`, `onStreamChunk`)
- Dashboard slots
- Custom channel providers
- Project, API-key, or model scope on request hooks
- Builtin plugins
- `ctx.models`
- Package signatures
- Browser connections to external URLs

## Package layout

A `.axplugin` file is a zip:

```text
manifest.json
plugin.js          optional; required when events or hooks are declared
ui/**              html, js, css, svg, png, woff2
```

A page-only plugin omits `plugin.js`. Page scripts run in the browser. They are not backend hooks.

`plugin.js` may import a relative path that stays inside the package, for example `import { failoverKey } from "./lib/key.js"`. The packer and the installer accept `manifest.json`, files under `ui/`, and the static import closure of `plugin.js`. `node:` specifiers and bare npm module names are rejected. Bundle npm dependencies into the package yourself. `eval` and dynamic code generation are disabled. A top-level `await` fails installation. Hook exports may be async.

## Packing

The packer is the standalone module `github.com/looplj/axonhub/cmd/pack-plugin`. It depends only on moejs. It copies the server's zip read and static-import compile, and it does not execute the plugin. Install still checks the manifest, the AxonHub version range, and named exports, so a zip that packs can still be rejected at install.

Install the packer from the `unstable` branch:

```bash
go install github.com/looplj/axonhub/cmd/pack-plugin@unstable
pack-plugin <plugin-directory> -o <outside>.axplugin
```

`@unstable` selects the current commit on that branch. Go records it as a pseudo-version `v0.0.0-<timestamp>-<commit>`. After a `cmd/pack-plugin/vX.Y.Z` tag is published, `@latest` selects the newest of those subdirectory tags. An AxonHub root tag `vX.Y.Z` does not version this module. Install the matching `cmd/pack-plugin/vX.Y.Z` when the checks should match a specific AxonHub release.

From this repository:

```bash
go run -C cmd/pack-plugin . ../../plugins/examples/<name>
```

The default output is `<directory-name>.axplugin` next to the plugin directory. The output must be outside that directory; a path inside it fails. `*.axplugin` is gitignored. The package contains only `manifest.json`, files under `ui/`, root `plugin.js`, and files that `plugin.js` reaches through static relative imports. Every other file, such as `README.md`, `.git`, `.github`, `.claude`, `node_modules`, tests, and `package.json`, is left out, and the command prints the skipped paths. A directory that holds no packed file is listed once, for example `.git/`. Files loaded only through dynamic `import()` are not collected, so check the skipped list before you upload. A symlink fails the pack only when it would be packed: `manifest.json`, `plugin.js`, anything under `ui/`, or an imported file.

Upload that zip on `/plugins` to try it. Publishing it on the official index is a separate step, below.

## manifest.json

Fields use camelCase. A field that is not open is rejected at install and is not stored. That includes `hooks.response`, `hooks.streamChunk`, `ui.panels`, `providers`, the permission name `fetch`, and any unknown field.

| Field | Required | Rule |
| --- | --- | --- |
| `schemaVersion` | yes | `1` |
| `id` | yes | `^[a-z0-9]+(\.[a-z0-9-]+)+$`, at most 64 characters. Immutable after install. `axonhub.webhook` is reserved |
| `name` | yes | Non-empty string |
| `version` | yes | Semantic version |
| `description` | no | String |
| `axonhubVersion` | yes | npm-style version range. Prefer `^1.0.0`. A prerelease suffix on the running AxonHub version is removed before the check, so `v1.0.0-beta9` satisfies `^1.0.0` |
| `pluginApiVersion` | yes | `1` |
| `permissions` | no | Names from the list below. Omitted means `[]` |
| `network` | no | At most 32 rules. Omitted means `[]` |
| `events` | no | Names from the eight events above. A non-empty list requires `export function onEvent` |
| `hooks.request` | no | Object: enabled is required; true requires non-empty requestTypes and an onRequest export; false keeps configuration without running it |
| `hooks.attempt` | no | Object: enabled is required; true requires non-empty apiFormats and an onAttempt export; false keeps configuration without running it |
| `configSchema` | no | JSON Schema object, described below |
| `ui.pages` | no | Sidebar pages, described below |
| `ui.actions` | no | Global toolbar and API key group actions that open plugin dialogs |
| `ui.groupReport` | no | Key group list columns, monthly summaries, leaderboard columns and Excel fields |

Plugins may request `read_channels`, `read_requests`, `read_dashboard`, `read_api_keys`, `read_projects`, `read_settings`, `write_channels`, `webhook` and the grants for [API key group extensions](#api-key-group-extensions). Outbound URLs go in `network`. `read_plugins` and `write_plugins` are user scopes. Ordinary KV has no separate grant.

A `network` entry is either an exact `https` URL or `{ "regex": "^https://api\\.example\\.com/v1/items/[0-9]+$" }`. An exact URL includes a path and no userinfo, query, or fragment, and it matches that path only. A regex is a full match, at most 256 characters, against the URL with query and fragment removed. The request may still carry a query. Redirects are not followed: statuses 301, 302, 303, 307, and 308 reject both `ctx.fetch` and `axonhub.fetch` Promises with `INVALID_STATE`.

`configSchema.type` is `object`. Each property is `string`, `integer`, `number`, `boolean`, or `array`, and may set `enum`, `minimum`, `maximum`, `default`, `title`, `description`, and `format: "secret"`. An `array` property must set `"items": {"type": "string"}` and holds a list of strings (for example `{"type": "array", "items": {"type": "string"}, "default": ["gpt-4o"]}`); it does not accept `enum` or `format`. The settings form shows it as a list with add and remove buttons. `configSchema.required` lists property names the plugin needs. A new install starts disabled; the owner can save partial config while it is disabled, but enabling it, saving config while it is enabled, or upgrading it while it is enabled fails until every required field has a value or a default (an empty string or an empty array counts as missing). Unknown fields are rejected. `ctx.config` is the saved object, including secret text. A field the owner has not saved is absent, so apply the schema default in the script. The settings form shows those defaults. GraphQL and the page receive `******` for a stored secret; sending that mask back leaves the stored value unchanged.

`ui.pages[]` requires `key`, `entry`, and `title`. `key` matches `^[a-z0-9][a-z0-9-]{0,31}$` and is unique in the plugin. `entry` is an existing `.html` file under `ui/`. `title` is a string, or a language map that includes a non-empty `en`. The sidebar prefers the current language, then `en`, then `key`.

## plugin.js

The host calls named exports only. `export default` is not scanned, and there is no register function. An enabled hook must be a function export. An exported function that the manifest does not declare is not called.

All entry points put ctx first: `onEvent(ctx, event)`, `onRequest(ctx, request)`, and `onAttempt(ctx, body)`.

onRequest matches RequestType and receives the unified request's public fields as a JS object with snake_case keys. The host preserves internal bookkeeping and non-public audio/image data outside replace/patch. onAttempt matches the actual outbound APIFormat of this attempt and receives the target protocol's JSON body object, not llm.Request, a string, or bytes. Multipart, binary, and non-object JSON bodies skip attempt hooks.

```json
{
  "hooks": {
    "request": { "enabled": true, "requestTypes": ["chat"] },
    "attempt": { "enabled": true, "apiFormats": ["openai/chat_completions"] }
  }
}
```

A declared hook requires enabled. When true, its matching list must be non-empty. When false, its scope may remain configured. Omitting the hook object means it is undeclared; an empty list never means “all,” and list contents do not determine enabled. Scope values must be exact members of the lists below; unknown values, duplicates, and wildcards are rejected. The installation's enabled remains the plugin-wide switch. The hooks match independently; retries rematch attempt hooks against the actual outbound format even if onRequest did not run.

`requestTypes`: `chat`, `embedding`, `rerank`, `image`, `video`, `compact`, `completion`, `speech`, `transcription`, `translation`, `moderation`, `alpha_search`, `systemone`, `decisions`.

`apiFormats`: `openai/chat_completions`, `openai/completions`, `openai/responses`, `openai/responses-ws`, `openai/responses_compact`, `openai/image_generation`, `openai/image_edit`, `openai/image_variation`, `openai/embeddings`, `openai/video`, `openai/audio_speech`, `openai/audio_transcriptions`, `openai/audio_translations`, `openai/moderations`, `openai/alpha_search`, `gemini/contents`, `anthropic/messages`, `aisdk/text`, `aisdk/datastream`, `gemini/embeddings`, `jina/rerank`, `jina/embeddings`, `typesafe/systemone`, `openai/decisions`, `ollama/chat`, `seedance/video`, `zenmux/video`, `modelscope/image_generation`.

`onRequest` receives the public JSON. The host removes `raw_request`, `request_type`, `api_format`, `transform_options`, `transformer_metadata`, and provider extensions. Read the request type and protocol from `ctx.request`. Bytes tagged `json:"-"` are absent, including image bytes, audio bytes, and the alpha search raw body. Text usually lives here:

| Type | Public fields |
| --- | --- |
| `chat` | `messages` |
| `embedding` | `embedding.input`. Strings are present; token arrays have no text |
| `rerank` | `rerank.query`, `rerank.documents` |
| `image` | `image.prompt` |
| `video` | `text` on `video.content` items whose `type` is `text` |
| `compact` | `compact.instructions`, `compact.input` |
| `completion` | `completion.prompt`, `completion.suffix` |
| `speech` | `speech.input`, `speech.instructions` |
| `transcription` | `transcription.prompt` |
| `translation` | `translation.prompt` |
| `moderation` | `moderation_request.input`: a string, an array of strings, or `text` on multimodal parts |
| `alpha_search` | The raw body is not in the public JSON |
| `systemone` | `systemone.state` |
| `decisions` | `decisions_request.input` |

The host resolves the outbound format once: the HTTP request’s APIFormat takes precedence, followed by the candidate format and the transformer default. Hook matching and ctx.attempt.apiFormat use that same result. A skipped format match produces a Debug log with the plugin, channel, format, and reason.

| Return or call | Result |
| --- | --- |
| JSON object | replace: replaces the whole public object; omitted fields are removed, not merged |
| Array | patch: an RFC 6902 JSON Patch operation list; an empty array succeeds without edits |
| undefined or no return | Keeps the pre-call object and ignores in-place edits |
| null, scalar, invalid return, throw, or timeout | Keeps the original, drops this call's state edits, and counts one failure |
| ctx.reject(400 / 403 / 429, message) | onRequest only; stops the request with a non-empty message; a business rejection, not a failure |

Patches support add/remove/replace/move/copy/test from [RFC 6902](https://www.rfc-editor.org/rfc/rfc6902). Paths use [RFC 6901 JSON Pointer](https://www.rfc-editor.org/rfc/rfc6901), such as `/messages/0/content` or `/messages/-` to append. Apply to the pre-call object: any failed operation or non-object final result rolls back the entire patch. Both replace and patch pass type and protected-field validation before the host commits the request and state. The next plugin sees the committed result.

onRequest may change model, followed by permission checks and mapping. For speech requests, onRequest must also preserve `speech.stream_format`, including whether it is omitted, because the host selects the response writer before hooks run. Neither hook may change streaming semantics; onAttempt must also preserve the selected model, including through deletion or root replacement. The host validates protocol-specific body and endpoint/WS controls. Protected-field violations discard the rewrite and state without counting a failure. Catching ctx.reject still rejects the request.

Protection rules are specific to the outbound APIFormat. For example, omitted stream means false for ordinary chat, but true for Ollama; type/generate are frame controls only for Responses WebSocket, and stream_format is protected for speech. A rejected rewrite increments protectedDrops once per call, shown on the plugin card and detail view. The host emits a Warn with plugin, hook, request ID, format, field names, and reason, without field values. Request edits and state are discarded; the consecutive-failure count is unchanged.

```js
export function onEvent(ctx, event) {
  ctx.log.info(event.type);
}

export function onRequest(ctx, request) {
  if (request.model === "blocked-model") ctx.reject(403, "model is disabled");
  return { ...request, temperature: 0.2 }; // replace
}

export function onAttempt(ctx, body) {
  return [{ op: "add", path: "/temperature", value: 0.2 }]; // patch
}
```

Plugins run in ascending priority; new installations default to 100. Each attempt regenerates its upstream request without retaining body edits from a previous attempt. Attempt hooks never write back to llm.Request or trigger whole-request deep copies. Private upload buffers remain host-owned and are retained when onRequest commits its public fields.

Pass-through can overwrite non-model edits from onRequest, recorded in overriddenByPassThrough and a warning. onAttempt runs after pass-through, so its replace/patch takes effect. Channel overrides run next and win on matching fields. Editing a pass-through body with attempt does not require disabling pass-through.

ctx.request uses camelCase: projectId, apiKeyId, model, requestType, and apiFormat, captured at middleware entry; Playground uses a null apiKeyId. ctx.attempt exists only on onAttempt and includes channel (id, name, type), the actual model, and outbound apiFormat, with no credentials. The body need not contain model; read ctx.attempt.model instead. This interface does not expose URL, method, HTTP header, or credential edits.

## ctx

Use the `ctx` argument of the current call. Saving `ctx` or its methods on a module binding does not make them work on a later call.

| Member | Where it works |
| --- | --- |
| `ctx.config` | Saved config for this plugin. Read-only |
| `ctx.log.info` / `warn` / `error` | Plugin log. The second argument is a JSON object. Leave secrets and full request bodies out |
| `ctx.kv.get` / `set` / `delete` / `list` | This installation's KV. Values are UTF-8 strings of at most 256 KiB. A namespace or key matches `^[A-Za-z0-9_.:-]{1,128}$`; namespace defaults to `default`. One call may write 10 times, and one plugin may write 60 times per minute. `get` returns `null` when the key is missing or expired. `ttlSeconds` of `0` or omitted does not expire. Upgrade keeps the rows; installing the same id again after delete starts empty |
| `ctx.fetch(url, init)` | Host-proxied HTTPS. Returns a promise of `{ status, headers, body }`. Ordinary non-2xx responses resolve; the script reads `status`. Redirect statuses 301/302/303/307/308 reject with `INVALID_STATE` and are not followed. There is no global `fetch` |
| `ctx.request` | Request metadata, above |
| `ctx.attempt` | `onAttempt` only |
| `ctx.state` | JSON object for this request and this plugin. The next hook in the same request sees the committed object, including on another VM |
| `ctx.reject(status, message)` | `onRequest` only |

`ctx.state` starts as `{}`. It is committed when the hook returns successfully, including `undefined`. A throw, a timeout, an illegal return, or `ctx.reject` drops this call's state edits. A KV write stays written.

These three are present only on `onEvent`:

- `ctx.counter.add(key, windowSeconds)` increments by one and returns the window count. `ctx.counter.get` reads it. The same plugin, key, and window are one counter. With a memory cache the count is per instance; with Redis the instances share it.
- `ctx.webhook.send(targetName, payload)` sends to an existing webhook target name. It does not take a URL. This requires the `webhook` grant. A string `payload.message` fills the template message.
- `ctx.axonhub.channels.disable(id, options)` disables that channel. This requires the `write_channels` grant. Disabling a channel that is already disabled succeeds.

Module-level variables survive VM reuse, and a VM can also be discarded after a timeout. Use them for constants and caches you can rebuild. Per-request data goes in `ctx.state`. Data that must survive a restart goes in `ctx.kv`.

```js
ctx.kv.set("cursor", "10", { ttlSeconds: 3600 });
const raw = ctx.kv.get("cursor");
```

### KV calls and pagination

These `ctx.kv` methods return synchronously and throw a `PluginHostError` with a `code` on failure:

| Call | Return value |
| --- | --- |
| `ctx.kv.get(key, { namespace }?)` | String value, or `null` when missing or expired |
| `ctx.kv.set(key, value, { namespace, ttlSeconds }?)` | `undefined`; value must be a string, so use `JSON.stringify` for JSON objects |
| `ctx.kv.delete(key, { namespace }?)` | boolean indicating whether a row was deleted |
| `ctx.kv.list({ namespace, prefix, first, after }?)` | The `KVPage` object below |

The options object and all its fields are optional. `namespace` defaults to `"default"`; `prefix` defaults to `""` and filters by key prefix; `first` is an integer from 1 through 100, defaulting to 100. `after` is the previous page's `nextCursor` string; omit it or use `""` for the first page. Do not pass the final page's `null` to `ctx.kv.list`.

```ts
type KVEntry = {
  namespace: string;
  key: string;
  value: string;
  updatedAt: string;
  expiresAt: string | null;
};
type KVPage = { entries: KVEntry[]; nextCursor: string | null };

// ctx.kv.list(options?) -> KVPage
// options: { namespace?: string; prefix?: string; first?: number; after?: string }
```

Results contain only unexpired entries, ordered by key ascending, excluding the key at the cursor. `nextCursor` identifies the next page and is `null` on the last page; an empty result has `entries: []`. `updatedAt` and non-null `expiresAt` are UTC RFC 3339 timestamps, possibly with fractional seconds. Keep namespace/prefix unchanged between pages. Each page reads current data; pagination does not provide a snapshot across pages.

```js
export function onEvent(ctx, event) {
  let after;
  do {
    const page = ctx.kv.list({ namespace: "default", prefix: "note.", first: 50, after });
    for (const entry of page.entries) {
      ctx.log.info("stored key", { key: entry.key, updatedAt: entry.updatedAt });
    }
    after = page.nextCursor;
  } while (after !== null);
}
```

Pages call `pluginKVList(namespace, prefix, first, after)` through `axonhub.graphql`. Its result also has `entries` and `nextCursor`, but fields must be explicitly selected in GraphQL. GraphQL accepts `after: null` for the first page. `pluginKV` returns a complete entry or `null`, `setPluginKV` returns an entry, and `deletePluginKV` returns a boolean; unlike `ctx.kv.get`, `pluginKV` does not return just the value string.

## Global toolbar actions

`ui.actions` registers actions in the top-right controls of the authenticated layout. The host renders buttons and only loads an iframe after a click. Desktop shows up to two buttons with the remainder in an overflow menu; mobile uses one menu.

```json
"ui": {
  "actions": [{
    "key": "notes",
    "slot": "app.header.actions",
    "title": { "en": "Quick notes", "zh-CN": "随手记" },
    "icon": "puzzle",
    "effect": { "type": "dialog", "entry": "ui/notes.html" }
  }]
}
```

Both `app.header.actions` and `key-group.actions` support `effect.type: "dialog"`. Group actions also support `"popover"`. Keys, titles and entry paths follow page rules. Action keys must be unique within actions. The optional icon defaults to puzzle and accepts puzzle/search/activity/settings. The host rejects unknown fields, slots and effects.

Dialogs reuse the page bridge, resources and permission checks. Actions-only plugins can use GraphQL, KV and granted fetch rules. Global actions receive `projectId: null` and an empty `context`. Ordinary GraphQL calls from dialogs omit the project header. Closing cancels pending requests. Reopening creates an independent session. Navigation closes the dialog.

Adding an action requires upgrade preview confirmation for enabled plugins. See the packable [toolbar-notes example](../../../plugins/examples/toolbar-notes/README.md).

## API key group extensions

Start with the standalone [group reference example](../../../plugins/examples/group-reference/manifest.json). The site owner grants each capability separately. The upgrade preview lists newly enabled batch actions, field destinations and exports.

| Plugin grant | Manifest declaration | Audience |
| --- | --- | --- |
| `write_group_settings` | Set `ui.actions[].slot` to `key-group.actions` | Users who can edit key groups in the current project. Set `supportsBatch: true` to offer the same action for multiple selected groups |
| `show_group_list` | Include `key-group.columns` in a field's `slots` | Signed-in users who can read the current project's key groups. This grant also works without editing access |
| `show_group_summary` | Include `key-group.usage.summary` in a field's `slots` | Users viewing a managed group's usage. Date and session filters leave the whole group's current month unchanged |
| `show_group_columns` | Include `leaderboard.key-group.columns` in a field's `slots` | Leaderboard readers viewing group costs for the current month or a full calendar month |

### Edit a value in the group list

Plugin columns appear after the fixed credit column. Set a group action's `effect.type` to `popover` and use the same `key` as a list field in that plugin. Editors can click a cell to open the popover. Readers see only the value.

- Check `context.presentation` for a cell popover (`popover`) or a regular dialog (`dialog`). Batch actions open a regular dialog. If the plugin only has the editing grant, the row menu still opens the dialog for one group.
- The host calls `groupReport` in page order. When `slot` is `key-group.columns`, compute values from the group settings and reporting month. The list skips usage queries and omits `cost` and `unpriced`.
- If one group cannot be evaluated, keep its position and return `{ groupID, unavailable: true }` without `values`. The list displays “Unavailable” and disables editing for that row. For valid rows, `null` means unset and `0` means explicitly set to zero. Usage summaries, rankings and exports still require all requested fields.
- For releases requesting `show_group_list`, the Syh1906 market puts the host version range in `requires.axonhubVersion` and sets `requires.capabilities` to `["show_group_list"]`. Omitting the top-level `axonhubVersion` from that index entry lets older hosts select a compatible version. Keep the top-level version range in the plugin manifest.

### Save settings for selected groups

Call `await window.axonhub.ready()` in the [dialog script](../../../plugins/examples/group-reference/ui/index.js). The snapshot includes `projectId` and a `context` with `groups`, `currency`, `currencyDisplayDecimals`, the reporting `timezone` and the `serverTime` when the host created the dialog session. When the precision is null, the example displays 2 to 8 decimal places. Each group includes `groupID`, `name`, `version`, `value` and `status`. Unconfigured groups have an empty version string and a null value. Only edit rows with `status: "ok"`.

Call `await window.axonhub.groups.save(changes, validUntil)`. Each change contains the original `groupID` and `version` plus the target `value` as a JSON object of up to 16 KiB. Convert increments to final values before saving. The optional `validUntil` is an ISO timestamp with a time zone. Refresh the preview after expiry. The host submits sequential batches of up to 100 groups and returns a result per group.

- `saved` and `unchanged` indicate success. `conflict`, `missing` and `invalid` indicate a stale version, unavailable group or invalid value. Other valid changes in the batch can still succeed.
- `failed` means the batch was rejected. After a lost response, the host tries to verify the saved values and marks unresolved groups `unknown`. Both cases stop further submissions and leave the remaining groups `pending`. Call `window.axonhub.groups.close()` and reopen the dialog to review the latest values.
- A `failed` row may include an `error` code. `GROUP_PREVIEW_EXPIRED` means the preview expired. `GROUP_ACTION_CHANGED` means the plugin was disabled or the action changed. `GROUP_ACCESS_UNAVAILABLE` means the host could not verify group editing access. `FORBIDDEN` indicates an expired login or insufficient permissions.

Settings belong to one installation, project and group. Ordinary KV cannot access them. Include both system settings and API keys in backups to preserve group mappings. Restore matches project and group names and logs any ambiguous or missing matches. Those records stay inactive. Review grants and enable the restored plugin manually.

### Compute summaries and export columns

Declare a `title` and 1 to 16 `fields` in `ui.groupReport`. Give each field a unique `key`, a `title`, a `type` (`money`, `number` or `text`) and its `slots`. The ranking worksheet includes each `export: true` field once per group. Export-only fields may use `slots: []` if the plugin also declares a visible leaderboard column.

Summary fields appear as separate metrics by default. Set `summaryDetailOf` to the `key` of a top-level metric in the same summary to show a detail below it. Details cannot refer to other details. Top-level numeric and money metrics can set `highlightPositive: true` to highlight values above zero. Both options affect only the summary layout. Exported fields keep their own columns.

Export a synchronous `groupReport({ slot, month, currency, timezone, asOf, groups, exportLocale })` function from the root [plugin.js](../../../plugins/examples/group-reference/plugin.js). The month uses `YYYY-MM`. Each group includes `projectID`, `groupID` and the plugin's `config`. Summaries and rankings also include the billed `cost` as a decimal string, the count of fully `priced` requests, and the count of `unpriced` requests. Return `[{ groupID, values }]` in input order. Map field keys to numbers, text up to 512 bytes or null for missing values. Flag incomplete costs when requests are unpriced.

The usage summary and monthly leaderboard include priced retries in `cost`. If several charges for the same request lack prices, `unpriced` increases by one. When `unpriced` is positive, `cost` represents only the known charges. When `unpriced` is positive, `priced` is zero, and `cost` is zero, cost is unknown rather than confirmed free.

Only workbook exports include `exportLocale`. Use its value (`zh` or `en`) to localize text. Keep monetary calculations and precision consistent across languages and display settings.

Each batch has up to 64 groups, a 250 ms execution limit and a 512 KiB output limit. Host APIs are unavailable during computation. The UI and export use the same function. On failure, the page keeps native statistics and flags unavailable results. Refresh the ranking before exporting if the plugin or settings changed.

## Pages

Each page is an iframe in the authenticated layout. The sidebar entry is under **Plugins**. The route is `/plugins/<plugin id>/pages/<key>`. The iframe cannot read the host cookie or `localStorage`.

Write asset URLs relative to the file that contains them. A path that starts with `/` drops the plugin resource token. The host serves `bridge.js`; do not put it in the package. From `ui/notes/index.html` the script URL is `../../_axonhub/bridge.js`. From `ui/index.html` it is `../_axonhub/bridge.js`. CSS `url(...)` is relative to the CSS file. Ship built files with relative URLs (`base: './'` in Vite).

The page talks to `window.axonhub`. Call `axonhub.ready()` once, then `axonhub.graphql(query, variables)` and `axonhub.fetch(url, init)`. The host proxies both. GraphQL uses the intersection of the plugin grant and the signed-in user's permissions. `axonhub.fetch` uses the same granted `network` rules as `ctx.fetch`. The page CSP keeps `connect-src 'none'`, so the browser does not connect to an external URL. `axonhub.navigate` accepts a single-slash site path. `axonhub.toast` shows a text notice.

Page KV uses the plugin GraphQL fields `pluginKV`, `pluginKVList`, `setPluginKV`, and `deletePluginKV`. They address the same rows as `ctx.kv`. Anyone who can open the page can read. Writing requires the signed-in user to have `write_plugins`. `init.config` follows the settings form: schema defaults are filled in, and a stored secret is `******`.

### Page bridge API

Use `window.axonhub` after loading the host-provided `bridge.js`. `ready()` returns the initialization snapshot; `onInit` receives the same shape, while `onTheme` receives only the theme portion:

```ts
type ThemeSnapshot = {
  theme: "light" | "dark";
  colorScheme: string;
  tokens: Record<string, string>;
};
type InitSnapshot = ThemeSnapshot & {
  locale: string;
  projectId: number | null;
  page: string | null;
  panel: null;
  action: string | null;
  slot: "app.header.actions" | "key-group.actions" | null;
  context: Record<string, unknown>;
  config: Record<string, unknown>;
  canWriteKV: boolean;
};
```

`locale` is the current UI language; `projectId` is the selected project's numeric ID, or null without a valid selection; `page` is the manifest page key. `config` includes defaults and masked secrets. `canWriteKV` indicates whether the current user can write plugin KV. Snapshots are deeply frozen and cannot be modified.

| Method | Parameters and return value |
| --- | --- |
| `ready()` | `Promise<InitSnapshot>`; starts the handshake; repeated calls return the same Promise |
| `onInit(handler)` | Handler receives `InitSnapshot`; returns an unsubscribe function `() => void` |
| `onTheme(handler)` | Handler receives `ThemeSnapshot`; returns an unsubscribe function `() => void` |
| `graphql(query, variables?, options?)` | A `Promise` of the complete GraphQL response `{ data?, errors?, extensions? }`, not just data |
| `navigate(path)` | `Promise<null>`; path is a single-slash site path with no `//`, backslashes, or control characters |
| `toast(message, options?)` | `Promise<null>`; message is non-empty plain text; options is `{ kind?: "info" / "success" / "warning" / "error" }`, default info |
| `fetch(url, init?)` | `Promise<{ status: number, headers: Record<string, string>, body: string }>`; not a browser Response object |

`onInit` runs once after a successful handshake. Subscribing after initialization delivers the initialization snapshot in the next microtask. `onTheme` delivers an initial theme and runs again on theme updates; subscribing after initialization also asynchronously delivers the current theme. Neither callback runs after it is unsubscribed. Registering a listener alone does not start the handshake; call `ready()` or another asynchronous method. Synchronous callback exceptions are reported as plugin page errors without stopping other listeners; asynchronous work started by a callback must handle its own rejections.

For `graphql`, query must be a non-empty string and variables a JSON object, defaulting to `{}`. Options is `{ operationName?: string }`; a query containing multiple operations requires a non-empty operationName. There is no direct `axonhub.kv` API; see the KV query example below.

For `fetch`, init is `{ method?, headers?, body? }`: method must be uppercase `GET`, `POST`, `PUT`, `PATCH`, or `DELETE`, defaulting to GET; headers is an object of string values, and body is a string. Response header names are lowercase and body is UTF-8 text; parse JSON yourself with `JSON.parse(result.body)`. Ordinary HTTP errors such as 404 and 500 still return a result; check result.status. **301, 302, 303, 307, and 308 are exceptions: the host neither follows the redirect nor returns that response, and rejects the Promise with `INVALID_STATE`.** The same redirect rule applies to `ctx.fetch`.

#### Return values and error handling

`graphql`, `navigate`, `toast`, and `fetch` automatically wait for ready before sending a call. The handshake times out after 10 seconds; a sent bridge call times out after 15 seconds. Successful `navigate` only means the host accepted navigation, not that the destination loaded. If navigation destroys the iframe, pending calls may end with `DISPOSED`.

A bridge failure rejects the Promise with an `Error` named `AxonhubBridgeError`, carrying `code`, `message`, and optionally a numeric `status`. Status is the host endpoint's HTTP status, not the fetch target's result.status. Display the message if needed, but branch on code.

| `code` | Meaning |
| --- | --- |
| `INVALID_ARGUMENT` | Bridge argument validation failed |
| `NOT_READY` | No usable handshake session |
| `UNAUTHENTICATED` / `FORBIDDEN` / `NOT_FOUND` / `RATE_LIMITED` | Host endpoint returned 401 / 403 / 404 / 429 respectively |
| `TIMEOUT` | Handshake, call, or proxied request timed out |
| `NETWORK_ERROR` | Network or proxy transport failure |
| `INVALID_STATE` | An outbound redirect listed above, an invalid UTF-8 response, or another state error |
| `DISPOSED` | Page or bridge session was destroyed |
| `INTERNAL` | Other host errors or invalid responses |

When a GraphQL HTTP request succeeds, the Promise resolves even if its response contains `errors`. Check `result.errors`, inspect `errors[].extensions.code` as needed, and decide whether to use partial data. These are separate from bridge failures caught by `catch`.

```js
const axonhub = window.axonhub;
const stopInit = axonhub.onInit((init) => {
  document.documentElement.lang = init.locale;
});
const stopTheme = axonhub.onTheme(({ theme }) => {
  document.documentElement.dataset.theme = theme;
});
window.addEventListener("pagehide", () => {
  stopInit();
  stopTheme();
}, { once: true });

async function readFirstPage() {
  try {
    const init = await axonhub.ready();
    const result = await axonhub.graphql(`query Notes($after: String) {
      pluginKVList(prefix: "note.", first: 20, after: $after) {
        entries { namespace key value updatedAt expiresAt }
        nextCursor
      }
    }`, { after: null });
    if (result.errors?.length) {
      console.error("GraphQL errors", result.errors);
      return;
    }
    console.log(init.canWriteKV, result.data.pluginKVList);
  } catch (error) {
    console.error("Bridge call failed", error.code, error.status, error.message);
  }
}
readFirstPage();
```

### Page themes

Plugin pages run in sandboxed iframes and ship their own stylesheets. The host supplies computed theme variables only; it does not provide components or the console's CSS files.

After the handshake and whenever the user changes the light/dark mode or color palette, `bridge.js` copies computed values from the parent page's `<html>` to the plugin page's `<html>`. It also sets `color-scheme` to match the current mode. Reference the same variable names in your CSS:

```css
body {
  background: var(--background, #f4f5f7);
  color: var(--foreground, #1c1f24);
  font-family: var(--font-sans, ui-sans-serif, system-ui, sans-serif);
}

code, .mono {
  font-family: var(--font-mono, ui-monospace, monospace);
}

.card {
  background: var(--card, #ffffff);
  color: var(--card-foreground, inherit);
  border: 1px solid var(--border, #e3e6eb);
  border-radius: var(--radius, 0.75rem);
  box-shadow: var(--shadow-sm);
}

button {
  background: var(--primary, #1c1f24);
  color: var(--primary-foreground, #ffffff);
  border-radius: var(--radius, 0.75rem);
}

button.secondary {
  background: var(--secondary, transparent);
  color: var(--secondary-foreground, inherit);
}

input, textarea {
  border: 1px solid var(--input, #e3e6eb);
  border-radius: var(--radius, 0.75rem);
}

input:focus-visible {
  outline: 2px solid var(--ring, transparent);
}

.popover {
  background: var(--popover, #ffffff);
  color: var(--popover-foreground, inherit);
  box-shadow: var(--shadow-md);
}
```

The second argument to `var()` applies before the handshake completes or when the current palette does not define that variable. Once the host supplies a value, the fallback is no longer used.

`--muted` is a surface color; use `--muted-foreground` for secondary text. `--accent` is also a surface color. Use `--primary` for primary buttons.

#### Transmitted variables

| Purpose | Variables |
| --- | --- |
| Page background and text | `--background`, `--foreground` |
| Cards | `--card`, `--card-foreground` |
| Popovers | `--popover`, `--popover-foreground` |
| Primary buttons | `--primary`, `--primary-foreground` |
| Secondary buttons | `--secondary`, `--secondary-foreground` |
| Muted surfaces and secondary text | `--muted`, `--muted-foreground` |
| Highlighted surfaces | `--accent`, `--accent-foreground` |
| Destructive actions | `--destructive`, `--destructive-foreground` |
| Borders, inputs, and focus rings | `--border`, `--input`, `--ring` |
| Corner radius | `--radius` |
| Font families | `--font-sans`, `--font-mono` |
| Shadows | `--shadow-2xs`, `--shadow-xs`, `--shadow-sm`, `--shadow`, `--shadow-md`, `--shadow-lg`, `--shadow-xl`, `--shadow-2xl` |

Only font family names are transmitted; font files are not loaded into the iframe. Keep generic fallback families in `font-family` for systems without the named fonts.

Sidebar, chart, table, letter-spacing, and spacing variables are not transmitted. They belong to the console's internal layout and are outside the plugin page contract.

Empty values and values containing control characters, `;`, `{}`, `<>`, or `\` are discarded. Allowlisted variables absent from a subsequent message are removed from the plugin page so values from the previous palette do not linger.

## Grants

The owner enables a plugin with a subset of `permissions` and a subset of `network`. Host APIs and page GraphQL check that granted set. Adding a permission, network rule, event, hook, or page to an enabled plugin asks the owner to confirm before the new package replaces the old one.

`write_*` grants are highlighted because the page can run the mutations in that scope. `write_channels` lets the page run channel mutations and read credential plaintext when the signed-in user also has that permission, including changing a channel URL. The page still cannot open its own connection. It can send data only through an already granted `axonhub.fetch` rule.

## Publishing

The plugin market combines two fixed sources, **Upstream** and **Syh1906**. Check the source at the bottom left of each card. If one source is unavailable, the other still supports installs and upgrades. Use the refresh button next to search to retry. Each successful index is cached for five minutes. Installed plugins and manual uploads keep working during an outage.

### Independent repository

Syh1906 reads the [axon-hub-plugins index](https://github.com/Syh1906/axon-hub-plugins/blob/main/registry.json). Use `syh1906.<directory-name>` for IDs and follow the [per-plugin release guide](https://github.com/Syh1906/axon-hub-plugins/blob/main/docs/manuals/release.md). For local testing, [check out the optional submodule](../../../plugins/README.md#联调独立仓库的插件). Updating the index does not require changing the submodule pointer.

This source only accepts release assets from its repository that match the plugin ID and version. Before upgrading, the host checks the installed version and file digest against the release history. A local package with different contents or a delisted version has no matching upgrade action. Verify its origin and configuration compatibility before uploading a replacement manually.

### Tidegate model circuit breaker

Starting with `v1.0.0-rc1-fork.57`, the market can list `syh1906.tidegate`. Each version in the index uses `requires.axonhubVersion` and `requires.capabilities: ["model_circuit_breaker_v2"]` and omits the top-level `axonhubVersion`. Hosts running fork.55 or fork.56 support the permission but lack the retry fix, so they skip this version.

Tidegate requests only `apply_model_circuit_breaker`. The package declares its settings and permission. The host handles routing and rejects packages containing scripts, pages, or outbound rules.

After installation, the site owner can add rules or import a legacy JSON file in the plugin details, save the settings, and grant permission to enable the plugin. Rules use only authorized candidates and respect the host's retry budget. Users with `read_plugins` can query `pluginModelCircuits(id: ID!)` for each primary model's status in the current process. API keys on the same request model share its counters. Restarting the process or disabling the plugin clears runtime state and preserves the saved rules. Import ignores `stateDir` and any cooldowns on disk.

For tiered retries, the host checks primary models after the retry delay. It skips models in cooldown or with a recovery probe in progress without using a channel switch. If no candidate remains, the host returns the previous attempt's error.

Legacy JSON files may set `stateDir` to `null`. When importing or reading saved rules, field names are case-insensitive and model names are case-sensitive. Avoid specifying the same field twice with different capitalization, such as `model` and `Model`.

### Upstream market

AxonHub fetches the [upstream index](https://raw.githubusercontent.com/looplj/axonhub/unstable/plugins/registry.json) online. Updating the index does not require an AxonHub release. The example plugins are not listed in the market.

Publish the zip on your own HTTPS URL, such as a GitHub Release. `sha256` is 64 lowercase hex characters of the raw zip bytes:

```bash
shasum -a 256 temperature-cap-1.0.0.axplugin
```

To list your plugin upstream, open a pull request against [looplj/axonhub](https://github.com/looplj/axonhub) that adds one plugin object to the `plugins` array in `plugins/registry.json`. Each `versions` item needs `version`, `url`, `sha256`, and `axonhubVersion`.

```json
{
  "id": "acme.temperature-cap",
  "name": "Temperature Cap",
  "description": "Caps temperature on chat requests.",
  "versions": [
    {
      "version": "1.0.0",
      "url": "https://github.com/acme/temperature-cap/releases/download/v1.0.0/temperature-cap-1.0.0.axplugin",
      "sha256": "64 lowercase hex characters of the zip",
      "axonhubVersion": "^1.0.0"
    }
  ]
}
```

The hub checks the downloaded bytes against `sha256`. There is no publisher signature.

## Examples

| Example | What it shows |
| --- | --- |
| [Notes](../../../plugins/examples/notes/README.md) | A page, `configSchema`, plugin GraphQL, and this plugin's KV |
| [Event Log](../../../plugins/examples/event-log/README.md) | `onEvent` appending a short record to KV and listing it on a page |
| [Failover Guard](../../../plugins/examples/failover-guard/README.md) | `onEvent` with `ctx.counter`, `ctx.axonhub.channels.disable`, and `ctx.webhook.send` |
| [Star history](../../../plugins/examples/star-history/README.md) | A page calling `axonhub.fetch` against granted `network` rules |
| [Temperature Cap](../../../plugins/examples/temperature-cap/README.md) | `onRequest` returning the request with `temperature` set from config |

## Limits

Authors run into these limits first:

- The zip is at most 5 MiB.
- `plugin.js` is at most 1 MiB.
- An `onEvent`, `onRequest`, or `onAttempt` call times out after 10 seconds, including an awaited `ctx.fetch`.
- A script error fails open. The previous request is kept and the HTTP status stays unchanged. The event delivery is dropped.
- When the plugin cannot borrow a VM, the request returns 429 `plugin_overloaded` and is not sent upstream. That overload does not skip the hook.
