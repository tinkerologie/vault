---
status: accepted
---

# Distinguish host-local trust from remote access

Vault permits keyless access from the Vault host. The Host header must identify that host, and the request must satisfy the same-origin check. For remote access, send an API key. Use local access for secret management routes.

A request that a proxy on the host passed on is not local, because its peer address says nothing about who sent it. Vault recognises such a request by its forwarding headers (`Forwarded`, `Via`, `X-Forwarded-*`, `X-Real-IP`) or by HTTP/1.0, which nginx before 1.29.7 uses by default. The Unraid page, the CLI and an SSH tunnel send neither. A proxy that uses HTTP/1.1 and adds no header is indistinguishable from a program on the host. Vault cannot refuse it without refusing the Unraid page too, so [the MCP guide](../mcp.md#custom-connector-public-https-endpoint) gives the settings that a proxy needs and a check.

The server key protects stored credentials and repository keys. If you recover the database on a different installation, the original key or the credentials can be necessary.

Sources: [internal/api/middleware.go](../../internal/api/middleware.go), [docs/guides/disaster-recovery.md](../../docs/guides/disaster-recovery.md).
