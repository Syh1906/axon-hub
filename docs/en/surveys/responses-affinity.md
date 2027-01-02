# Long-Context Responses Cache Study

> Parent: [Documentation Index](../index.md)
> Audience: developer — Project maintainers
> Genre: survey — Evidence and interpretation at the time
> Persistence: one-off — This investigation only
> Describes: snapshot — Not revised to follow later behavior
> Visibility: public — Aggregated evidence only
> Maintain: frozen 2027-01-02 — Final text and date

A few large requests accounted for most uncached input. Reconnecting a WebSocket (WS) was neither necessary nor sufficient for a prompt cache miss.

## Evidence

- From 02:44 to 05:10 UTC+8 on January 2, 2027, 2,415 usage records for the main model on one Responses channel were joined to requests by execution ID. Cache reads divided by total input reached 91.13%. The 58 requests with at least 300,000 input tokens and under 10% hits accounted for 53.39% of uncached input.
- The execution records had one key reference and one upstream URL. A separate sample of 130 short-lived request pairs across ten sessions showed stable explicit keys within each session and identical inbound and outbound keys. Limited retention prevents extrapolation to the entire window.
- The [fork.70 handshake](https://github.com/Syh1906/axon-hub/blob/7ffc0485/llm/transformer/openai/responses/websocket_executor.go#L2030) uses the lane ID for native WS session headers. Reconnecting can change these headers even if the body key stays constant.
- In sampled transport logs, 47 full requests on new sockets after previous-output mismatches achieved a weighted 99.76% hit rate. Three consecutive HTTP-only turns hit about 99.8%, 0%, and 99.9%. [Prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching) differs from [connection-local continuation](https://developers.openai.com/api/docs/guides/websocket-mode).

## Open Questions

Without provider account assignments, a confirmed affinity header, or the mismatched items, neither account rotation nor equivalent history can be inferred. A separate optional header preserves isolation but requires provider support. Replacing lane IDs changes concurrency semantics. Disabling WS increases uploads, and the time periods were not comparable enough to establish a benefit.
