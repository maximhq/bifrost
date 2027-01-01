## ✨ Features

- **Per-User Credentials on Relays** - Relays gain two auth types, `per_user_oauth` and `per_user_headers`. Each user or virtual key connects their own OAuth account or header values once, and Bifrost sends that credential on their calls. A call with none is answered 401 `relay_auth_required` with a link to connect. Relay credentials have their own API (`/api/relay-sessions`), a Relay credentials page and a relay sign-in page; the MCP session routes and pages are unchanged.
