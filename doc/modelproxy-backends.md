# Modelproxy backend adapters

The modelproxy backend boundary is defined in internal/modelproxy/backend.go. The Backend interface is transport-neutral: callers pass normalized Invocation values and receive encapsulated responses or typed stream events. HTTP request/response types do not cross this boundary.

## Adapter layers

- OpenAIBackend is the concrete HTTP implementation for OpenAI-compatible chat-completions and model-catalog endpoints.
- OpenCodeZenBackend is a protocol adapter over OpenAIBackend. It applies OpenCode Zen request identity headers and the minimum-tool body gate, then delegates transport and OpenAI encoding to the reference adapter.

The Zen adapter is intentionally not yet selected by the live Proxy execution path. Until a separate migration wires backend selection into the proxy, the existing HTTP path remains authoritative and runtime behavior is unchanged.

## OpenCode Zen translation

Invocation.Metadata is a transport-neutral string map. The Zen adapter currently recognizes these internal metadata keys:

| Key | Meaning |
|---|---|
| client.user_agent | Incoming client User-Agent |
| opencode.session_id | Canonical OpenCode session ID |
| opencode.client | OpenCode client identity |
| opencode.project | OpenCode project identity |
| opencode.request | Optional request correlation ID |

For chat calls, the adapter:

- forwards the incoming User-Agent only when it identifies OpenCode and the AI SDK; otherwise it uses the configured override or the package default;
- emits both x-opencode-session and x-opencode-session-id when a session ID is supplied, but never invents one;
- defaults the client and project headers to cli and global respectively;
- emits the request header only when a request ID is supplied;
- leaves model-catalog requests free of chat identity headers.

The body gate replaces the caller's tool list with the five required Zen tools and selects auto only when fewer than four tools were supplied. At four or more tools, the caller's tools and selection are preserved.

ToolSelection expresses auto, none, or required mode, or one named function. A mode and a function name cannot be combined. Unsupported modes are rejected by the OpenAI-compatible adapter.

## Policy ownership

Backend adapters do not own retry/reroute policy, downstream response commitment, or client-facing SSE framing. Those remain proxy/frontend concerns. In particular, retries must remain bounded by explicit replay-safety policy and must not occur after the downstream response has been committed.
