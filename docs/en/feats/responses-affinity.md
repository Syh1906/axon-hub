# Responses Cache Diagnostics and Upstream Account Affinity

> Parent: [Documentation Index](../index.md)
> Audience: developer — Project maintainers
> Genre: feat — Purpose and user experience
> Persistence: durable — Maintained across releases
> Describes: target — Intended behavior
> Visibility: public — Independent of local environments
> Maintain: living — Updated with requirements

Operators need to tell cache key changes, WebSocket (WS) handshake changes, and history differences apart when investigating [long-context cache misses](../surveys/responses-affinity.md).

- Execution IDs connect usage to redacted inbound, outbound, and handshake evidence. Missing evidence does not imply an account change. Diagnostics exclude raw keys and conversation content.
- For providers supporting a separate affinity header, administrators can opt in per channel through request header overrides. The hint uses the explicit client cache key before the client session, scoped by caller and channel. No hint is sent by default or inferred without a reliable source.
- Streams sharing an account hint retain separate continuation, cancellation, and release. The hint does not replace session headers or change request bodies, routing, billing, fallback, or replay rules.
- History mismatches identify the kind of difference. Only proven equivalent prefixes qualify for reuse. Changes to tool content, ordering, or identifiers and ambiguous items still prevent matching.
