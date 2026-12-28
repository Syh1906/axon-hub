# API Key self usage

The first column shows the request number and streaming mode, the client session ID, then the request status. Select a short session ID to filter or use its copy button to copy the full value. Pasting the full ID and pressing Enter performs a case-sensitive exact match within the selected dates and access scope. Matching requests are shown oldest first. The key usage summary, trend, and model totals also follow the session filter. The project request log preserves the filter on refresh. Totals include archived requests with the matching session ID. The log lists retained request details.

Clients can send `AH-Session-Id`. Native Codex, Claude Code, and OpenCode session identifiers are recognized when their tracing options are enabled. An unknown session is shown as a dash. The reasoning badge uses the adopted provider response's reported effort when available, followed by the final outbound effort. Hover over the badge for the source. Historical values without wire evidence are marked unverified.

Administrators can edit a group's name or note using the pencil in Project → Key groups, and enable or disable it with the inline switch. Click a quota to set, increase, or remove that period's limit while retaining usage and reset schedules. Click expiry to extend it, choose a date, or remove expiry, then save; renewal does not enable a disabled group. Batch management retains its preview workflow. Cycle settings and quota resets remain available under Advanced in the row menu.

If the submission result was received but the list failed to refresh, use Refresh in the editor without saving again. If the request outcome is unknown, defer recovery and resume the original operation from the page; already successful operations are not repeated.

Select **View usage with an API Key** on the admin sign-in page, or open `/self-usage` directly. Enter a **user** or **personal** API Key; no admin account is needed. Other key types cannot use this page.

The page shows the key name and the system time zone. You can switch languages and themes. The key is stored only in this browser tab's session storage: a refresh in the same tab keeps you signed in, while closing the tab or selecting **Log out** ends the page session. Logging out does not revoke the API Key; revoke it in the admin area if needed.

Usage overview and group cost comparison default to today. The trend shows daily usage from the first of the current month through today in the report time zone, regardless of the overview dates. Choose today, yesterday, the last 7 days, the last 30 days, this month, or a custom range of at most 90 days (both dates included). Dates and request times follow the displayed system time zone; each daily total uses the request creation date. The summary lists successful and failed requests, tokens, and cost, with a per-model breakdown. The request log supports model and status filters. Processing requests may appear in the log but do not count as successful or failed. Tokens and costs from failed or canceled requests count if usage records were saved. A request with multiple usage records counts only once toward request totals.

The request log loads more rows on scroll by default. You can also switch to numbered pages. Refresh updates the log, totals, daily trend, model breakdown and budget balances together. The adjacent menu lets you turn off automatic log and summary updates or choose an interval of 3, 5, 10, 30 or 60 seconds. The browser remembers your selection. Balances refresh separately, usually every 30 seconds. Automatic log updates pause while reading history, on pages after the first, and in background tabs.

Steady updates is the default and updates each request in place. With automatic refresh and Sequential selected, small batches of new requests appear one by one at the top of a full first page. Initial loads, changed filters, tab resumes and larger batches show the current result immediately.

Summary, model totals and token chart axes use K/M/B; hover or keyboard focus exposes exact counts. Model rows show cache reads divided by input tokens, or “—” when input is zero. Statistical costs follow the system's decimal-place preference. Request logs retain the admin request page's precision: six decimal places for request and breakdown amounts, and two to six for unit prices, regardless of the system preference.

The request log reuses the admin request page's presentation: ID, raw status and HTTP code, streaming mode, channel name (when the group permits it), model routing and executed-model tooltip, reasoning budget/effort, protocol and cache markers, tokens, combined read/write cache and hit rate, cost, duration, caller, and creation time. Cache tooltips include 5m/1h writes. Duration shows first-token latency, total duration, and the server-calculated output speed; unavailable metrics show “—”. Caller group and key names occupy separate lines. Hover over or focus a cost to see the saved input, output, cache read, cache write (including 5m/1h variants), and other cost items, their effective per-million-token unit prices, tiers, and the base total, multiplier, and total. The base total and multiplier are always shown; at "×1" the base total equals the total. Items from multiple usage records are combined; when the records' multipliers differ, the multiplier shows "Mixed" and the base total shows "-".

Costs use the system currency. In the summary, daily trend, and per-model table, no usage records means zero cost; entirely unpriced usage shows “—”. Partially unpriced usage shows the known cost with an unpriced-record count, while a genuine zero price displays zero. The request log matches the admin request list: a request without usage records shows “-” in the token, cache, and cost columns, and entirely unpriced usage shows a “-” cost without a breakdown.

By default this page shows **API-originated requests for this key in its project**. Grouped keys can switch to group usage for totals, trends, models and logs across current members in the same project. Caller labels include the key and group names. After reassignment, subsequent statistics queries update the group label as well. Changing only the log status, model or page also refreshes both totals and logs when a membership change is detected, preserving the log filters. Switching scopes does not reuse the old group cache. The server derives group membership from the authenticated key; callers cannot choose arbitrary group IDs. Ungrouped keys have no group toggle. Both scopes exclude Playground and test requests. The log omits request and response bodies, upstream key hints and remarks, and error details. Channel information follows the current group setting. If sign-in or queries happen too frequently, the page asks you to try again later; restricted keys may also be denied access.

The group list's Usage link opens `/self-usage` in a new tab with that group selected. This entry uses the signed-in administrator and explicit project permissions, never a member credential, so empty groups and disabled keys' history remain available. The former group usage route redirects to the shared standalone page.

The **Page width** menu offers Standard (up to 1280px), Wide (default, up to 1600px), and Full width for the whole usage content area. This browser preference survives reloads and key changes. Switching width does not query data again or reset dates, filters, or pagination. Narrow windows scroll horizontally inside the table; truncated channel names expose their full text on hover.

Model-name checks compare each execution's channel model, upstream-reported model, and execution status, together with the request status. Missing fields in the self-service projection no longer turn otherwise verifiable requests into unknown results. Processing, failed, and genuinely missing historical records retain their distinct messages. These checks do not depend on channel-name visibility.

## Managing key groups

The list shows 50 groups per page by default. Select **Default groups per page**, enter a whole number from 1 to 100 or choose 10, 20, 50, or 100, then select **Save and apply**. The list returns to the first page and keeps your filters and selected groups. To return to 50, select **Reset to default** and save.

The setting applies across projects and accounts on this site in the current browser. Use the dropdown at the bottom of the list for a temporary change. Reopening the list restores the saved value. Expanded groups still show 10 keys per page.

Project administrators manage recipients from **Key groups** in the project sidebar. The API keys page remains the complete key view. Groups are not login accounts and do not change member permission types or routing. Group names are unique within a project, and keys may remain ungrouped. Only project administrators may change membership because it grants group usage visibility. Deleting a group ungroups its members; destination name conflicts reject that row without deleting keys or requests.

The key list supports multiple group filters and default groups, including an explicit Ungrouped option. Defaults are stored in this browser per user and project, applied immediately on save and on subsequent visits. Deleted saved groups remain visible as unavailable choices and can be explicitly removed and saved; filtering is never silently widened. Temporary filters do not overwrite defaults; cancel discards edits; clearing defaults removes filtering. Group options use query caching and refresh after mutations. Membership changes also refresh related key, request and statistics queries.

Statistics use **current membership**: moving a key from A to B moves its retained historical usage to B; ungrouping excludes it from group statistics. This stores only one group reference per key and needs neither per-request snapshots nor history rewrites. Historical membership at request time cannot be reconstructed. Ungrouped keys are excluded from group summaries and rankings while retaining individual usage.

Key labels in requests, selectors and statistics use “key name · group name”, or “key name · user name” when ungrouped. Backup 1.6 includes group objects when keys are selected, preserving empty groups, notes, enabled state, and channel-name visibility. Restore resolves project/group names and follows the key skip/overwrite/error strategy. Older formats remain readable; formats without group state retain their original default-enabled behavior, and a missing channel-visibility field defaults to off. Older applications reject 1.6 rather than silently dropping suspension state.

### Key names and groups

Key names are unique within a project and group. Ungrouped keys form a separate naming scope. Different groups, including the ungrouped scope, may reuse a name. Moves and group deletions that would create a duplicate in the destination are rejected without changing membership; rename the key or choose another destination first. Disabled and archived keys retain their names. Management OpenAPI name selectors accept `groupRef` (0 for ungrouped). An ambiguous name requires an explicit group or a key ID.

### Group management and bulk distribution

Rows show notes, visible member counts, expiry, periodic budgets, the total limit and fixed credit. Search group names, notes or key names, filter status and change sort order. Expanded members have independent pagination. Ungrouped is an organizing view without a shared budget or group enable/delete actions. Current-project `read_api_keys` grants reads of personal keys in that project. Writes still require `write_api_keys` in the same project.

Suspending a group blocks member requests without changing each key's own enabled state. Re-enabling it leaves individually disabled keys disabled. Moving a key leaves previous charges in the original group's budget ledger. Usage reports continue to aggregate current membership.

- **Single creation:** create initial keys with a group, or add a key with its current group fixed. Templates, individual budgets, expiry and IP restrictions are optional. Personal is the default type; service accounts require explicit scopes. Results remain visible until you choose to continue, which retains group/configuration and clears the name.
- **Bulk groups:** paste names or Excel columns, or import CSV after mapping columns. Shared settings include budgets and an initial key set. Override, duplicate, remove or restore inheritance per row. Shared-default edits preserve custom rows.
- **Bulk keys:** generate the same names across selected groups, or specify a group, name and template per row. Regeneration only appends missing pairs. Submit up to 100 rows at a time, with at most 100 initial keys per new group.
- **Bulk management:** choose groups or keys; changing the mode clears selection. Select-all applies to the current page, cross-page selection uses IDs, and changing projects clears it. Groups support notes, status, shared budgets/expiry and deletion. Keys support templates, individual budgets/expiry, IP restrictions, moving, status and archiving. Only checked fields change; clearing notes, limits or expiry is explicit.

Preflight conflicts and settings before submitting selected valid rows. Invalid rows remain editable. Multi-column imports use one mapping for the whole table: a missing or blank group cell is rejected, and Ungrouped must be explicit. Single-column key lists inherit a target only when exactly one is selected, including an explicit Ungrouped selection. For multiple targets, generate combinations or provide a group column per row. Each new group, its initial keys, templates and budgets commit or roll back together. Results are tracked per row. Unknown outcomes recover the original batch instead of generating new credentials. You can dismiss recovery temporarily and reopen it from the page. Another batch cannot overwrite the unresolved request. With browser storage unavailable, the request remains in memory for the current page; with session storage available, it also survives refreshing the same tab. Recovery does not undo previously successful rows.

Keys remain masked until an operator explicitly copies or exports selected results. Copying API and self-usage URLs is also explicit. Concurrent edits require closing and refreshing before review. Budget edits preserve settled and reserved usage; resetting usage remains a separate budget action.

Individual group members support inline name, expiry, five-period budget and enable/disable edits. Settings uses a direct-save form. Single creation submits without manual preview; validation failures preserve the draft. Usage summaries include an overall cache-hit card beside cost, with per-model read/input tokens on hover or keyboard focus.

### Group fixed credit

In **Project → Key groups**, click the group's **Fixed credit** cell. Set the available balance directly or select **Adjust balance** and enter a positive or negative amount. Review the amount and save. If requests are in progress, the split between periodic and fixed reservations can change. Check the available balance after saving. The balance cannot go below zero. Zero means the credit is exhausted. You can remove the fixed credit limit once both the balance and pending amount reach zero.

Keys default to **Inherit group** and share one balance. The group uses its periodic budgets first. The smallest remaining periodic allowance determines how much they cover. Fixed credit covers the difference, or the full amount if there are no periodic limits. Scheduled and manual resets leave the fixed balance intact.

Requests accepted before you enable fixed credit keep their original billing rules. A manual reset preserves the split of existing reservations. Even if usage arrives later, settlement applies the remaining allowance from the original period. Limits for periods you did not reset still apply at settlement time.

For example, with 1 left today and 30 in fixed credit, a charge of 1.20 uses the last 1 of today's budget and 0.20 of fixed credit. Other members now see 29.80 in fixed credit. The full 1.20 counts toward the group's total limit. Both the total limit and any individual key limits still apply.

Expand the group and click the budget mode under a key's name. Choose **Unlimited** and save to exempt future requests from spending limits and group deductions. Usage and cost reporting, suspension and expiry still apply. Switching back to **Inherit group** also restores the key's saved individual limits.

The API key usage page shows the current balance independently of the reporting date. Expand the budget details to see pending amounts. Pending requests may temporarily use the entire balance. Text generation can cost more than the remaining balance, and the gateway posts the full charge. See [Balances and in-flight reservations](cost-tracking.md#balances-and-in-flight-reservations).

### Reset a group or key budget

In **Project → Key groups**, click a periodic budget or total limit on a group row or an expanded member row and select **Reset budget**. Review the owner, available balance and refresh time before confirming. To reset several periods independently, use **Advanced → Reset budget** in the row menu. Resetting a shared group budget leaves each key's own budget intact, and vice versa.

- **Clear usage only** keeps the limit, schedule, expiration and billing history. In-flight requests retain their reservations and settle against the original budget version. This is the default and the only option for total limits.
- **Clear usage and skip one refresh** applies to scheduled daily, calendar weekly and calendar monthly budgets. For a midnight reset, skipping once at 20:00 on the 17th keeps usage through the 18th and restores daily refreshes at midnight on the 19th.
- **Clear usage and restart the cycle** immediately starts a new fixed five-hour window. For rolling limits it starts recurring full refreshes every 5 hours, 24 hours, 7 days or 30 days. A seven-day cycle restarted at 20:00 on the 17th refreshes at 20:00 on the 24th and 31st. Existing rolling budgets keep releasing individual charges until you choose this option. Select **Restore rolling releases** in Advanced and save to resume individual releases next cycle.
- Temporary group increases keep their original expiration by default. Uncheck the option to remove the increase on reset. If a rule change is scheduled, check its updated start time in the preview.

### Channel names on the usage page

When creating a group, **Show channels on usage page** is directly available after the note and defaults to off. Bulk creation supports shared defaults and per-row overrides. For existing groups, select this field in edit or bulk management before setting the switch; an omitted field remains unchanged. Changes take effect on the next request-log query without signing in again.

When enabled, current-key usage, group usage, and the administrator's group usage entry show read-only channel information in the admin request page order: request ID, channel, model. Names prefer the saved execution snapshot and follow the same adopted-result, retry, and parallel-execution selection rules as the admin page. The cell includes the request multiplier, new/reused/returned session state, and channel tags. Hover or keyboard focus shows the full name, provider, session state, tags, and request multiplier. Session states use the full history within the project and session, independent of the visible date range or page; unfinished requests retain an unknown state. Multipliers follow billed usage when available and preserve mixed, zero, and missing-snapshot states. Upstream key hints, remarks, and routing diagnostics are not exposed. Hidden or ungrouped requests receive none of these channel fields from the server. Reassignment applies the current group's policy to retained history. The original admin request page keeps its own permissions.

## Channel rates and group cost comparison

Open the group or member key's row menu and select **Channel rates**. The first configured rate applies in this order: key channel override, key-wide rate, group channel override, group-wide rate, then the channel rate. Each value is an absolute multiplier. Leave a key-wide or group-wide rate blank to inherit. An explicit zero makes priced items free. When channel names are visible in self-service, the rate beside a channel reflects the rate used to bill the request. Signing in with an API key shows billed usage only.

Authorized administrators can open **Usage → Cost comparison** on a group row. Compare channel cost with billed usage over the same dates and expand by key and channel to inspect individual charges. The comparison uses historical billing membership. The usage overview uses current group members. Legacy bills without evidence of their historical group are excluded from the comparison.

The key's rate dialog lists the channels allowed by its profiles. Filter by profile or search by channel name, tag, or ID. The same ID appears beside the name in channel management. Edit the rows that need an override, then save them together.

The group rate dialog lists each channel available to any enabled key in the group, across all loaded profiles, including backup profiles. Both rate dialogs include matching enabled and disabled channels. You can price a disabled channel before enabling it for routing. To review or remove an override for a channel that no member currently matches, select **Overrides outside these profiles**.

If the member channels fail to load, you can still edit and save existing rates. Select **Retry** to reload the channel list and keep your edits.

After selecting **Restore inherited rate**, the channel stays in the dialog so you can check the inherited group or channel rate before saving. Expand the current channel rate to see enabled credentials, upstream readings and their sources, and the rate used for fixed fees and images.

In **Cost comparison**, expand a key, a channel and then **Item rates** to see the channel cost and billed amount for each item, with the rates used on each side. A key's cost quota uses its billed amount. Archived bills retain the pricing evidence originally recorded. Earlier archives may lack item details.
