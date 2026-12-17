# Storage cleanup, deployment migration, and ongoing maintenance

Use **System Settings → Storage** for application retention and background cleanup. Host maintenance separately owns migration files, WAL, logs, and image capacity. Deleting rows usually makes database pages reusable; it does not immediately shrink database files or replace backups.

This guide describes the new maintenance implementation. Upgrade older deployments through the [release workflow](../development/release.md), validate in isolation, then enable production policies. All paths and accounts below are examples. Keep real deployment inventories, addresses, measurements, backup destinations, and credentials in ignored `.local/` material or protected machine configuration, never in the public repository.

## Short-lived payload storage

New request/response debug bodies use local gzip caches instead of database JSON or long-lived object storage. Database rows keep only a status/reference. Tokens, costs, and outcomes are independent of payload retention. This follows CCH’s short-lived debugging approach without requiring Redis.

Request lists load summaries only. Full details and drawers request payloads for the active request/response tab, and execution records load when their tab opens. Audio downloads start on the response tab; leaving cancels pending downloads and releases page resources. Video budget recovery selects and reads back only required fields, so status updates do not reload large legacy bodies.

| Data | Maximum age | Uncompressed entry | Compressed total | Entry count |
| --- | --- | --- | --- | --- |
| Request/response/stream debug copies | 5 minutes | 5 MiB | 256 MiB | 4096 |
| Required Responses continuation input/output | 2 hours | 32 MiB | 512 MiB | 2048 |

`store_request_body`, `store_response_body`, and `store_chunks` independently control request bodies, response bodies, and raw stream chunks. Capturing raw chunks requires `store_chunks`, including chunks received before a request fails or is canceled. All three debug categories share the 256 MiB and 4096-entry limits above. Keeping a switch enabled still allows content to expire on the short-cache schedule. The day-based body cleanup settings below apply to legacy payloads and database reference markers.

Conversational streams read the chunk capture setting when the request begins. With capture off, incremental adapters assemble the final body and usage as events arrive. These include native Chat Completions, legacy Completions, Responses, Anthropic Messages, Gemini, Ollama and AI SDK. Live previews and debug dumps retain events under their own settings. Enable chunk capture before starting a request that needs frame-by-frame replay.

The per-instance total is 768 MiB of compressed content, excluding filesystem metadata. Capacity/count pressure evicts oldest entries earlier. A minute task expires files; reads also enforce expiry. Oversized debug copies are skipped without truncating forwarded requests. Identical content is deduplicated without extending its original expiry. Detail views distinguish disabled, expired, evicted, and oversized payloads.

`request_payload.directory` defaults to `data/request-payloads` and must be private to each application instance. These disposable files are excluded from database backups. Existing request/response storage switches remain authoritative. Disabling either switch also disables new disk continuation copies; the existing bounded memory cache remains independent and cannot guarantee `previous_response_id` restoration after expiry or restart. Disk continuation, when enabled, stores required input/output scoped by project and API key and can expire or be evicted.

Upgrades do not remove old database/object payloads or shrink database files. Legacy payloads remain readable and follow the cleanup policies below. Binary audio resources and video files retain their separate storage and are outside these JSON cache limits. Forwarding still reads full live requests, so transient memory for very large requests is not eliminated.

### Numeric image request summaries

To trial cache-only PNG handling, add instance-local channel IDs to `request_payload.cached_images_only_channels`. These channels reuse completed lossless results from the same project and send the original image on a miss. An empty compressed-image cache also skips the optimization scan. Other channels can populate the cache. Look for `image_optimization.cached_only` in the transport log.

Responses, Chat, Messages and Gemini JSON requests can negotiate zstd per hop. On a successful POST, Axon advertises its decoder with `Accept-Encoding: zstd`. The sender starts with ordinary JSON and retains positive evidence for ten minutes per transport, channel configuration version, URL and authentication scope. Channels with request header overrides use only explicitly enabled URLs. For JSON of at least 1 MiB it tries encoding on a natural request, then compares the uncompressed upload time in that size class with byte savings and encoding time. Periodic uncompressed requests refresh the baseline. A busy encoder or a larger result sends ordinary JSON. Compare whole-turn waits along with `transport.wire_body_bytes`, `zstd_encoded` and `request_encode_ms`.

Use `request_payload.responses_zstd_endpoints` for explicit, verified POST URLs. `disabled_zstd_endpoints` forces ordinary JSON for a URL and takes precedence over both learned and explicit encoding. The lists default to empty. Configuration previews display URLs, so use addresses without embedded credentials. Set `disable_zstd_advertisement: true` if the ingress proxy rejects compressed requests. Set `disable_zstd_learning: true` to use only explicitly enabled URLs for outbound compression. A 307 redirect uses ordinary JSON. A compressed dispatch that receives 415 returns the error and puts future dispatches into a ten-minute cooldown. The existing model and channel retry policy still applies.

Image positions and content summaries are reused for an immutable body. PNG and whole-body zstd share two encoding slots per instance. After three costly PNG passes that save no bytes, or when measured upload savings cannot repay PNG processing, similar requests use cached lossless results for a minute. The gateway prefers the individual operation with greater expected savings. Automatic zstd skips requests already reduced by cold PNG encoding. Explicit zstd URLs retain the configured behavior. Cold starts, WebSocket and paths without HTTP upload measurements retain the existing bounded PNG handling.

Chat summaries also cover Responses `function_call_output` / `custom_tool_call_output` images, Anthropic `tool_result` images, and Gemini inline images, including Antigravity's existing request envelope. Gemini `systemInstruction` / `system_instruction` text counts as ordinary text. `images.tool_count` counts tool-image occurrences. Responses generated-image results and Gemini image history with `thoughtSignature` / `thought_signature` are counted but their identity-bearing encoding is not rewritten. The additional `content` summary partitions original JSON bytes into images, ordinary text, tool text, files, encrypted content, and other structure. JSON-looking strings in tool arguments or text are never interpreted as protocol parts; encrypted state is never decoded. Missing fields in historical summaries are unknown, not zero.

Chat images undergo lossless optimization after pass-through, history restoration, and channel overrides. Currently only static PNGs with at least 64 KiB of encoded data and at most 16 MiB of original image bytes are eligible. Original filtered scanlines are recompressed directly, preserving dimensions, pixels, alpha, color profiles, and other chunks; only strictly smaller results are used. JPEG/WebP, animated or digitally signed PNGs, remote/file-ID images, encrypted history, and standalone image-generation/edit/mask inputs remain unchanged. Images that fail chunk framing, CRC, or compressed-data checks, exceed the processing budget, yield no savings, or hit the concurrency limit retain their original bytes; execution optimization logs count preserved/busy images. The optimizer does not replace full image validation or fail otherwise valid requests.

Each instance processes at most two PNGs concurrently and reads at most 64 MiB of decompressed scanlines per image. Additional compression work has a one-second per-request budget, excluding completion of JSON scanning and result assembly; remaining images are preserved when exhausted. Results live only in memory, keyed by project and complete image content, bounded by 64 MiB/512 entries with a five-minute hit lifetime. Expired entries cannot be reused and are removed on access or eviction. Reuse produces identical output and never crosses project boundaries, removes repeated history images, or compounds lossy compression. These limits bound additional optimization work, not request capacity or existing JSON parsing allocations. Already compressed PNGs may offer little benefit; no fixed compression ratio is promised.

With `store_request_body` enabled, request payload markers retain a fixed set of integers: `images.count` (image occurrences), `inline_count`, `inline_encoded_bytes` (total inline encoded data bytes), and `largest_inline_encoded_bytes`. URL and file-ID images count as occurrences only; repeated images count separately. No image contents, URLs, or file IDs are retained in the summary; summarization neither fetches nor decodes images. Encoded bytes are not decoded image size or provider relay capacity.

Request rows summarize the inbound body actually retained in the request log; execution rows summarize the channel request's logged body. Each marker's `size` records that full body's length. Restored HTTP Responses continuation includes historical images, while WebSocket retains its existing display body. These figures therefore do not always describe the client's current upload, nor do they measure bytes on the wire. When a body exceeds 5 MiB, expires, or is evicted, the existing body-reading API returns an `_axon_payload` marker that retains the numeric summary. Available cached bodies are returned unchanged. No new frontend summary display is added.

The summary does not expire with the five-minute file: it remains in the database payload marker until body cleanup (seven days by default on new installations) or request deletion. It remains retained if the relevant cleanup is disabled. Disabling request body storage prevents new summaries. Legacy markers without `images` remain readable without migration. Cache capacity is unchanged, but scanning large requests adds transient CPU and memory work proportional to body size.

### Upstream connection settings

Admins can change instance defaults under **Request processing → Forwarding → Upstream connections**. Automatic protocol selection and automatic compression are enabled by default. Each option saves independently and applies to new requests. An explicit HTTP/1.1 endpoint and an explicit zstd allow or deny entry override their respective defaults. Backups that include system configuration preserve both defaults.

The other protocol choices are **Prefer HTTP/2 with fallback** and **HTTP/1.1**. The HTTP/2 preference uses normal negotiation without speed trials. Under either automatic selection or the HTTP/2 preference, an observed HTTP/2 protocol error selects HTTP/1.1 for subsequent dispatches to the same channel, account and resource for ten minutes. The original request retains its existing retry policy. Switching automatic compression off still honors explicit endpoint settings.

Channels using Axon's shared HTTP client compare protocols automatically. Streaming HTTPS POST requests with a first-output clock are grouped by channel configuration, account, URL, outbound model, reasoning effort, service tier, ingress and egress formats, wire encoding and body size class. After two successful HTTP/2 controls, the next comparable request tries HTTP/1.1. Timing starts at protocol selection and ends at the first model or tool output, including connection acquisition, upload and upstream wait. Headers, heartbeats and empty text containers do not end the comparison. Explicit reasoning and tool starts qualify. The request log keeps its original progress event.

The first HTTP/1.1 trial must beat the fastest control by at least 25%. The gateway then takes a fresh HTTP/2 control and a second trial before preferring HTTP/1.1. Failure or loss of benefit restores normal negotiation. Each HTTP client admits at most two automatically selected HTTP/1.1 requests per origin at once. The comparison uses ordinary traffic and expires after ten minutes in memory. Custom header overrides additionally partition the evidence by the actual request headers. Only successfully delivered, single-attempt streams contribute first-output timings.

HTTPS POST requests without a streaming output clock compare upload cost per byte after two comparable uploads of at least 1 MiB taking at least two seconds each. Dedicated transports, hard per-host connection limits, redirects and native WebSocket retain their transport policies. Explicit HTTP/1.1 endpoint overrides continue to take precedence.

When a measured Responses HTTPS endpoint uploads faster over HTTP/1.1, add its exact POST URL to `request_payload.responses_http1_endpoints` and restart the application. The gateway keeps HTTP/1.1 connections alive for that endpoint. Other eligible paths learn independently. Redirects negotiate normally. This setting works with zstd. Check `protocol`, `connection_reused`, `wire_body_bytes`, and `upload_ms` in the execution logs. Remove the URL and restart to restore automatic selection. A Go client with an explicit per-host connection cap keeps its shared pool and protocol policy to preserve that cap.

### Repeated Codex history compactions

`request_payload.compaction_cooldown_mode` defaults to `observe`. If an explicitly identified Codex compaction sent through a Responses HTTP channel times out before the first event, the instance remembers the failure. Observe mode logs matches and continues dispatching. Set `enforce` for a pilot to return 503 with `compaction_cooldown` for matching submissions within 30 seconds of the original failure. HTTP clients also receive `Retry-After`. Observe-mode matches preserve the original window. In enforce mode, one matching request can probe the upstream after expiry. If a local queue or budget rejects that probe, the next request can take its place. Set `off` to disable. Configuration changes take effect on restart.

The match covers caller and task identity, channel revision, destination, model-affecting headers and final body bytes. A WebSocket client must confirm the task identity on the current frame. Unverified requests proceed normally. Logs identify the current and original request. A suppressed request creates no provider execution or usage. Each instance maintains its own cache. Transport logs include `stream_start` with the HTTP status, media type, last body read before the first decoded event, and decoded SSE event count. Check the request clock’s `first_responses_event` and parsing errors to determine whether a valid Responses event arrived.

## Large requests and gateway-to-gateway uploads

`request_payload.max_inflight_body_mib` defaults to 256. Set it to 0 to disable the instance-wide body budget. Known HTTP bodies of at least 1 MiB can wait up to five seconds for capacity before reading starts. Chunked uploads, decompression and WebSocket frames are charged as bytes arrive. Growing partial uploads return 503 when further capacity is unavailable. Small requests can proceed. A queued WebSocket turn keeps the original frame and routing identifiers. Merging a warmup reserves capacity for the combined body and preserves the warmup for retry when capacity is exhausted. Retained WS warmups release their reservation on consumption, replacement or disconnect. A single permitted oversized request can occupy the whole budget. Individual request, socket and storage limits still apply. Parsing, caches and runtime overhead also consume memory beyond this body budget. Gemini explicit cache creates and updates share the same budget.

For two managed AxonHub instances, set `request_payload.accept_peer_dictionary: true` on the receiver and list its exact HTTPS POST URLs in `request_payload.peer_dictionary_endpoints` on the sender, e.g. `https://gateway.example/v1/responses`. Both directions default to off. The ingress must allow the private `Content-Encoding: axon-zstd-dict-v1` coding and `X-Axonhub-Dict-` headers. URLs in `disabled_zstd_endpoints` stay plain. Restart the configured instance to apply changes.

JSON bodies of at least 16 KiB initially use the existing encoding. The sender uses a dictionary only after the receiver acknowledges the retained sample. Each direction keeps up to 32 in-memory samples, at most the first 1 MiB per sample, for ten minutes. Dictionaries are scoped by authenticated identity, client session when present, and endpoint. Anonymous traffic uses the ordinary transport. The receiver verifies the decoded body digest. A marked 409 for a missing dictionary is generated before inference and permits one full-body resend. A connection failure or ordinary business 409 does not trigger this resend.

## Retention and cleanup

| Resource | New installation default | Effect |
| --- | --- | --- |
| Legacy bodies and payload markers | 7 days | Removes the corresponding content; request cleanup also removes request headers |
| Legacy streaming chunks and markers | 3 days | Removes frame replay; persistence is disabled by default |
| Requests and executions | 60 days | Removes detailed views after preserving compact statistics |
| Usage details | 60 days | Removes detailed prices after preserving compact statistics |
| Cache effectiveness windows | 60 days | Shortens available window history |
| Compact statistics | 365 days | Removes expired historical statistics |
| Channel probes | 3 days | Removes expired probe records |

Existing explicit settings, including disabled policies and previous retention periods, are preserved. New installations enable these cleanup categories. Review and save the policy after upgrading. Retention uses record timestamps.

Archives contain compact per-request/per-usage numerical records, not fixed-size monthly totals. They preserve attribution, models, status, timestamps, tokens, and costs, without bodies, headers, or full price JSON. Leaderboards, dashboard costs, and self-usage combine live data with archives. Detail pages only show retained details. Active requests, unsettled budget charges, and retained traces/threads are protected. Request statistics markers still referenced by retained details may exceed 365 days to prevent double counting.

Budget balances, lifetime accounting, unsettled charges, and duplicate-charge protection are not removed by log retention. Generated videos, uploaded files, and backups require separate lifecycle policies.

Open **Manual cleanup**, select categories, set retention, and inspect the impact. Preview reads at most 10,000 IDs; `≥` means a lower bound. Payload preview counts candidates, while execution skips already empty payloads. Categories overlap and cannot be summed as distinct requests. Table sizes include entire tables and indexes, not bytes this operation will release. External object sizes are unknown; SQLite falls back to total database size rather than scanning payloads for estimates.

The visible page refreshes every 1.5 seconds while queued or running, every 5 seconds during retry waits and every 15 seconds when paused or finished. Closing it leaves the task running. Pause takes effect after the current batch. After investigating a timeout or failure, select **Resume** to retry from the last committed position. Scheduled runs leave paused and failed tasks in place.

Manual cleanup checks all selected records older than the cutoff. Scheduled runs also check the full range for categories with no completed scan. For other categories, scheduled runs use the range saved by the last manual or scheduled cleanup to reduce repeated checks.

- Bodies, chunks, requests, usage logs and compact statistics are checked from the previous cutoff (inclusive) to the new cutoff (exclusive). Each category saves its range on completion.
- After seven days without a full check, a category qualifies for a history recheck. After processing newly expired records, each run revisits at most one category, starting with the least recently checked. Active requests, retained records and unsettled charges stay protected. For an earlier recheck, run manual cleanup for that category after the current task finishes.
- Cleanup deletes expired cache windows and channel probes outright. Each run processes the remaining expired rows without a separate recheck.

Scanned counts include protected and already empty records. Processed counts include only cleared or deleted rows. For bodies and chunks, a page with no writes lets the next batch inspect more candidates, up to 500. The batch limit still caps the number of rows cleared.

Before deleting request or usage details, cleanup saves execution statistics in batches. When one request has more attempts than the batch limit, cleanup commits statistics first and keeps the source rows and scan position. The last successful batch time can advance while deletion counts stay unchanged.

Both rates average over the task lifetime through its last update, including waits. The time gap compares the last committed candidate with the stage cutoff. It can grow when the task switches tables and does not predict completion time.

Automatic and manual submissions share one database task slot. Active tasks, including paused tasks, are reused; retrying the last submission key returns its existing result. Processes must share the primary database for mutual exclusion. Batch changes and checkpoints commit together, and an expired 30-second owner lease allows restart recovery. Only the latest task is retained, not a full task history. External deletion cannot be atomic with the database; a retry may delete an already absent object again.

## First token and stream rate in request logs

First token measures the selected upstream attempt until its first answer, reasoning or tool event, including the announcement of an output item. Queuing, keepalives and usage-only frames leave the timer running. Hover over the value to see the event, elapsed time from reading the request to writing usable content and answer text, and time from usable content to completion. Older records retain their original first-token definition.

Stream rate uses the vLLM per-request formula. Divide the successful attempt’s output token count minus one by the seconds from its first meaningful output to completion. Input and cached tokens are excluded. Reasoning tokens included in the reported output count contribute once. Requests with fewer than two tokens, missing usage or timing, non-streaming or media output, and failed or canceled requests have no rate. The first event displayed in the log can precede the first output token if the provider announces a reasoning or tool item.

A Single batch badge below the estimate identifies output delivered in one upstream event. Text, reasoning and tool arguments count as content. Empty events and repeated completion summaries add no batches. Hover over the rate for the batch count and the time between the first and last content events. Historical rows with missing evidence show unknown batch information. Speed aggregates exclude confirmed single batches. Usage includes their reported tokens. If usage is missing, the log still shows the observed batches and leaves the rate empty.

The stream-rate tooltip shows the matched output tokens, reported reasoning tokens and attempt duration. A single answer-text batch is labeled as such. When each batch of the same answer has verifiable token counts and the first and last writes are at least one millisecond apart, the text delivery rate uses the tokens after the first batch divided by the interval between writes. Repeated completion events count once. Missing measurements are labeled as unavailable.

## Protecting request traffic

Defaults are 100 records per batch, 250 ms between batches and 3 seconds per batch. Cleanup yields for about 30 seconds after 300 seconds of continuous work, at 60% primary connection use or after a 250 ms PostgreSQL lock wait. These waits do not count as batch timeouts.

Cleanup pauses after 60 consecutive attempts without a commit due to database contention, lock waits or batch timeouts. Check connection usage and lock waits, then select **Resume** when load returns to normal. Routine breaks between execution slices and service restarts do not count toward this limit.

A batch timeout preserves the checkpoint, halves the batch limit down to one row and triggers a retry after about 30 seconds. Six consecutive timeouts pause cleanup. Check database load and external storage. If needed, adjust limits in **Manual configuration**, apply them and save page settings. **Resume** reloads batch settings while keeping the task range and reduced batch size. Every eight successful commits double the limit up to the configured maximum. Check server logs for other failures before resuming.

These are contention controls, not a guarantee of zero latency impact or a hard CPU/memory quota. Large individual payloads, storage, and database I/O still matter. For a historical backlog, start with 20–50 records and 500–1000 ms intervals. Watch success rate, P95/P99 latency, connection waits, disk latency, and WAL growth; pause cleanup if request performance degrades.

`gc.cron` defaults to `0 2 * * *`, explicitly **02:00 UTC**, independently of UI timezone. The runner checks available tasks every 2 seconds. The new online path does not invoke full database compaction, even if legacy `gc.vacuum_enabled` / `gc.vacuum_full` settings remain.

## Capacity and routine operations

The page caches measurements for 30 seconds and refreshes about every 60 seconds while mounted. PostgreSQL/MySQL expose database/table metadata; SQLite uses page count × page size. Automatic disk detection describes the application directory; configure a mounted path when needed. A container filesystem does not establish host or remote database capacity.

Defaults are 70% warning, 85% critical, and a reserve of the greater of 15% of the disk or 2 GiB. Free space below the reserve also warns; below half the reserve is critical. Thresholds and reserve are configurable. Host status also reports inode use.

| Frequency | Inspect | Response |
| --- | --- | --- |
| Every 5 minutes | Database, payload and export volumes; inodes; WAL errors | Connect existing alerting, notify on meaningful failures and recovery |
| Daily | Cleanup/export completion, expiration exit status, net growth | Investigate failures the same day, not just whether a schedule fired |
| Weekly | Tables/indexes, dead tuples, autovacuum, migration leftovers, capacity trend | Tune retention and batch limits; estimate days to reserve threshold |
| Monthly and before upgrades | Isolated restore, configuration, permissions, statistics | Record actual recovery point and elapsed recovery time |

Compare measurements taken at consistent times over 7–14 days. Divide remaining headroom by positive daily net growth to estimate time to the reserve. Zero net growth does not eliminate peaks. New images, migrations, dumps, and rollback need additional room; 15% is not a universal upgrade budget.

Keep PostgreSQL autovacuum/analyze enabled. PostgreSQL `VACUUM FULL`, MySQL `OPTIMIZE TABLE`, and SQLite `VACUUM` may lock tables or require substantial extra space; evaluate them in a maintenance window. Do not repeatedly delete because files did not shrink. Remove only explicitly identified unused images, retaining current and rollback images. Do not schedule `docker system prune --volumes`.

## Exporting and importing a deployment

This phase supports migration, without requiring an offsite repository, continuous WAL archiving, or a full disaster-recovery system. Existing application backup controls remain available; cleanup and migration are independent.

| Method | Purpose | Scope |
| --- | --- | --- |
| Application JSON | Move selected small business configuration | Only supported, selected content; not all users, archives, database objects, or external files |
| Full UI transfer / PostgreSQL CLI export | Move the deployment's complete business database to another PostgreSQL deployment | Users, permissions, settings, channels, keys, budgets, retained details, and compact statistics |
| External storage transfer | Preserve required bodies, videos, and attachments | Copy actual filesystem/object-store objects separately; database exports contain their references |

For a whole deployment, prefer database export. Application JSON alone may restore channels while omitting users or archived statistics. Dumps contain sensitive configuration: transfer privately, never through Git, public download links, or chat. Cluster roles, other databases, environment settings, and external objects are outside a single-database export.

### Full transfer in the UI (recommended)

Open **System settings → Backup → Full deployment transfer**. Only the system owner can use it;
requests do not inherit the selected project. It requires a PostgreSQL URL connection and matching
server/client major versions for `pg_dump` and `pg_restore`. The image includes PostgreSQL 17 clients;
custom images can select a matching `POSTGRES_CLIENT_PACKAGE`. Source application and PostgreSQL
versions cannot exceed the destination. Normal schema/data migrations still run after switching;
cross-dialect or arbitrary historical-version compatibility is not promised.

1. On the source, create a full transfer file. The server exports a consistent snapshot in the background. Download the completed `.axon.tar` using the browser’s native download flow; the whole database is never buffered in memory.
2. On a new destination without business data, select the file and upload it for validation. Keep the page open during upload. The server checks the fixed package layout, byte count, SHA-256 and versions, then shows source version, size and export time.
3. Review the import, enter a **nonexistent** database name and confirm. A temporary restricted login restores into a separate new database without overwriting the initialization database. Only one transfer runs at a time; repeating the same submission does not restore twice.
4. When the new database is ready, change the destination database name in its connection settings and restart. Sign in using a source account, verify users, channels, keys, ledger, archives and external storage, then switch traffic. Imported cleanup/transfer jobs are removed, login signatures reset and imported automatic backups disabled; business API keys remain. The application connection is not switched automatically.

Import only files from your own trusted source. Checksums verify integrity, not provenance; native
archives can contain database code. External payloads, videos, object storage, environment variables
and machine configuration are not in the package. For final cutover, stop source writes and export a
final snapshot. Later requests are not merged. The tool does not stop request services or change routing.

Export shows actual written bytes; upload shows transferred percentage; restore shows the phase and
last update while data, indexes and the transaction complete. Reading all bytes is not reported as
successful restore. Export/restore continue after leaving the page; leaving during upload interrupts it.
Interrupted/timed-out imports are **never replayed automatically**. The new database remains for inspection;
removing temporary files does not delete it. Background maintenance retries temporary-role cleanup.
Read the existing task after an unknown response instead of submitting another import.

Generic configuration (adapt paths privately; never commit machine details):

```yaml
database_transfer:
  work_dir: data/migration
  max_file_gib: 20
  timeout_seconds: 3600
  retention_hours: 24
  database_disk_path: /mnt/database-volume
  restore_reserve_gib: 2
```

Environment variables use `AXONHUB_DATABASE_TRANSFER_`, e.g. `AXONHUB_DATABASE_TRANSFER_WORK_DIR`.
The work directory must be writable and support atomic replacement and hard links. Multiple instances
need a shared directory or sticky routing for admin requests. A dedicated primary-database session owns
the lock; files are not replicated automatically. Default timeout is one hour and file retention one day;
locked recovery/expiry checks run each minute. A new task removes the previous terminal task’s temporary
files, so save needed downloads first.

Export preflights the work volume against source database size. Restore reserves the greater of twice
source database size and `restore_reserve_gib`, plus the maintenance emergency reserve. The database disk
path defaults to empty and must point to an accessible location on the **actual database volume**;
imports are disabled if that capacity cannot be verified. App-container free space is not a substitute
for a remote database volume. Both volumes are checked during execution; crossing the reserve stops the
task. Cancelled/timed-out uploads interrupt network reads.

Native tools use no parallel restore, lower CPU priority and bounded session working memory. These
limits reduce competition but do not guarantee zero production I/O impact; use a low-traffic window
for large databases and observe server load. Configure reverse-proxy upload sizes, timeouts and request
streaming to avoid proxy-level whole-file buffering. Checks do not reserve disk quota or replace database
host monitoring.

### Optional command-line transfer

The CLI below uses separate `.dump` / `.json` files, not the UI’s `.axon.tar` package. Its lock is independent
of the UI lock: **do not run both migration entry points concurrently**.

### Four migration steps

Use [`scripts/maintenance/maintenance.py`](../../../scripts/maintenance/maintenance.py), Python 3.10+, and compatible native `psql`, `pg_dump`, and `pg_restore`. This tool implements **PostgreSQL to PostgreSQL** migration, not SQLite/MySQL or cross-dialect conversion. Test against the target version in isolation first.

**1. Configure the source and export.** Copy `config.example.json` to protected machine configuration and set actual volumes, export/state directories, and database name. Directories must exist. Use protected libpq services/environment configuration; do not put passwords in public JSON or command arguments.

```bash
python3 scripts/maintenance/maintenance.py --config /etc/axonhub-maintenance/config.json status
python3 scripts/maintenance/maintenance.py --config /etc/axonhub-maintenance/config.json export
```

Export streams a consistent snapshot to a unique temporary file, then produces `.dump` / `.json` pairs with SHA-256, bytes, source database size, and time. It does not modify the source database or load the whole dump into memory. Requests can continue, but writes after the snapshot are not included.

**2. Copy both files to the target.** Also transfer deployment configuration and required external bodies/videos, preserving object keys/path relationships. Set target-private configuration to the actual destination volumes. Do not point the target application at the import database yet.

**3. Verify and import a new database.** Replace `EXAMPLE` with the returned receipt name:

```bash
python3 scripts/maintenance/maintenance.py --config /etc/axonhub-maintenance/config.json verify --receipt /var/backups/axonhub/exports/axonhub-export-EXAMPLE.json
python3 scripts/maintenance/maintenance.py --config /etc/axonhub-maintenance/config.json restore --receipt /var/backups/axonhub/exports/axonhub-export-EXAMPLE.json --database axonhub_import_test
```

Verification proves integrity/header format, not successful import. Restore creates only a valid nonexistent database, rejecting the configured online database and any existing destination. It never automatically drops or overwrites a database. The execution account needs creation/import privileges; prefer the target application database owner, or review ownership/access before switching if an administrator imports. Single-transaction failure leaves the isolated target for investigation.

Set `postgres.restore_monitor_path` to the actual target database volume. Preflight requires twice the uncompressed source size plus reserve; raise `restore_required_gib` for larger index/temp requirements. Old receipts without source size require an explicit budget. Compressed bytes cannot predict restored size, and preflight does not reserve a filesystem quota: monitor concurrent writes during import.

**4. Validate and switch.** With a compatible application version, check login, channel/model/key counts, budget balances, recent/historical statistics, and external objects. Review restored schedules to prevent unintended old tasks. Only then switch application database configuration and traffic. Keep the source available for rollback.

An online dump is not lossless zero-downtime cutover. Agree on a final snapshot/traffic-switch window; continued source writes after export are not automatically merged. If continuous writes and zero tail loss are required, use a separately designed replication/incremental migration. Re-importing over an online database is not a solution. This tool does not stop request traffic or modify routing.

### Concurrency, limits, and export expiration

Mutation operations share an OS lock in `state_directory`; duplicate work fails while the original continues. Default timeout is one hour, killing the local POSIX process group on timeout. Mutation operations reject Docker/SSH `exec_prefix`: a killed client cannot reliably cancel remote work or impose its resource limits. Run the script in the actual constrained environment, using native clients to connect. A remote target requires measurement of its real database volume, not the client's disk.

`status` stays lock-free and reports visible filesystems, inodes, database/table occupancy, and configured WAL archiving failures. Exit 0 is healthy, 2 indicates capacity/WAL alert conditions, and 1 is command failure. Existing monitoring or a reviewed systemd `OnFailure` integration is needed for notifications. No new notification channel is required for this phase, and the tool sends no messages or changes to request serving.

Managed exports default to 7 days and at least the newest 2 pairs, configurable through `export_retention_days` / `export_min_keep`. Move migration files still in use to a separate archive directory or adjust retention. Preview before applying:

```bash
python3 scripts/maintenance/maintenance.py --config /etc/axonhub-maintenance/config.json expire-exports
python3 scripts/maintenance/maintenance.py --config /etc/axonhub-maintenance/config.json expire-exports --apply
```

Only matching ordinary dump/receipt pairs inside the configured directory are eligible; no recursion or links. Crash `.partial` files and unpaired outputs remain for inspection. Check weekly and reclaim only when no writer owns them.

Capacity and expiration systemd examples are supplied, without installation. Review account privileges/paths; timers use host timezone. The generic service uses low I/O priority, 20% CPU quota, 256 MiB soft and 512 MiB hard memory limits. These constrain its process group, not another database service. Windows validation does not establish Linux systemd success. Trial export/import before adjusting production limits. Bound journal and Docker logs independently.

Existing application JSON defaults remain daily/30-day retention, preserving stored settings. Database payload storage is rejected as an automatic backup target because it writes no backup file. JSON expiration runs after successful backups and only logs failures; asynchronous trigger success is not file completion, and repeated triggers do not share the new cleanup task lock. Use that UI for small configuration transfers and verify results; use the streaming database tool for large migrations.

## Capacity emergencies and migration acceptance

- At 70% or below reserve: inspect growth, failed/paused cleanup, old exports and WAL; reclaim verified expired payloads/logs/artifacts or expand storage.
- At 85% or below half reserve: pause additional imports/exports/upgrades, expand or move export files, and prioritize request traffic. Do not force-delete retained or unsettled records.
- Near exhaustion: never remove volumes, database files, or `pg_wal`. Operators decide expansion/failover and persistence tradeoffs; the tool does not change routing or stop serving.
- Before upgrades: prove an isolated import, trace source/image versions, and allow migration/rollback headroom. Roll out deployments sequentially. Initial index creation on large tables may require a maintenance window.
- Older application versions do not understand new archives after detail deletion; replacing the image cannot restore complete historical queries. Use schema-compatible versions for migration.
- Record export/verify/import results, data reconciliation, actual elapsed time, omitted external resources, cutover point, and rollback. Tool delivery is not production migration acceptance.
