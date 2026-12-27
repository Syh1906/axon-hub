# Fine-grained Permission

## Overview
AxonHub provides role-based access control (RBAC) so that organizations can tailor API access, feature visibility, and resource quotas to specific teams or workloads. Fine-grained rules allow administrators to enforce least-privilege policies, protect sensitive data, and monitor usage across projects.

## Key Concepts
- **Roles** – Collections of permissions that define a user or API key's capabilities.
- **Scopes** – Granular privileges such as managing channels, issuing API keys, or viewing traces.
- **Projects** – Logical containers that tie together datasets, model profiles, and API activity.
- **API Keys** – Tokens issued per project or user that inherit role scopes and can be rotated at any time.

## Common Policies
1. **Separation of Duties** – Assign operational teams read-only access to traces while keeping configuration changes limited to administrators.
2. **Quota Guardrails** – Combine rate limits and per-model cost ceilings to prevent runaway spend.
3. **Environment Isolation** – Create dedicated projects for staging and production, mapping distinct model profiles and upstream credentials.

## Best Practices
- Rotate API keys regularly and revoke unused credentials from the admin console.
- Use service accounts with minimal scopes for automation pipelines and CI/CD flows.
- Enable auditing to capture every administrative change for compliance investigations.

## Changing Ownership

- Only system owners can grant or revoke system ownership. Project owners can grant or revoke project ownership within their own projects. System owners can manage ownership in any project.
- User management permissions alone do not grant ownership privileges. Signed-in users editing profiles can omit `isOwner` or submit its unchanged value. Delegated plugins must omit the field.
- When you add or edit a project member, a rejected role change also cancels any changes to membership, ownership, and permissions in the same submission.

## Reading Requests and Executions

Viewing an execution list or opening an execution by ID requires access to the parent request. This also applies to request bodies, response bodies, and streamed chunks. Users with project-level `read_requests` can review requests and executions from other members of the same project.

## Service Account Key Scopes

- Grant `read_requests` to query a project's request list, individual requests, and execution attempts through `/admin/graphql`. Add `read_channels` to include channel names. Model invocation requires `write_requests`, which also retains read access to the key's project requests. The admin GraphQL endpoint accepts only queries from service accounts.
- A service account key can only carry scopes its creator can grant: project-level scopes held in the key's project, and system-only scopes held at system level. System owners can grant any scope.
- Keys stay inside their project: requests, threads, and traces are filtered to the key's project, and data storage settings require the system-level `read_data_storages` scope.
- Rotating a key requires the same grant ability, so a project member cannot rotate a key that carries system scopes.

## Related Resources
- [OpenAI API](../api-reference/openai-api.md)
- [Anthropic API](../api-reference/anthropic-api.md)
- [Gemini API](../api-reference/gemini-api.md)
- [Claude Code & Codex Integration](claude-code-integration.md)
