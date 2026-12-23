# A notification is never answered

- **Problem**: Antigravity CLI logged "connection closed unexpectedly for mesh7: invalid request" and reconnected each time. It sends `notifications/roots/list_changed`; mesh7 knew only `notifications/initialized` and answered the others with -32601 and a null id. JSON-RPC forbids answering a notification, and this client closes the connection on such a line.
- **Decision**: the server returns nothing for any `notifications/*` without an id, and the stdio bridge drops whatever a daemon answers to one (an older daemon, or a refusal before the session exists).
- **How it was found**: a relay recorded the exchange. The first suspect, `server/discover` refused by the bridge for lack of 2026-07-28 headers, was not the cause: the client goes on with `initialize` on the same connection. Hiding the null-id lines made the message disappear.
- **Limit**: the bridge still refuses `server/discover`, so a stdio client that speaks only 2026-07-28 cannot use it. Relaying that era needs `subscriptions/listen` first, or those clients would stop hearing that the tool list changed.
- **Where**: `HandleRequestWith` in `mcp/server.go`, `isNotification` in `cmd/mesh7/proxy_stdio.go`.
