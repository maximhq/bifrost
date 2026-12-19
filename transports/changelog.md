## ✨ Features

- **Per-User Credentials on Relays** - Relays gain two auth types, `per_user_oauth` and `per_user_headers`. Each user or virtual key connects their own OAuth account or header values once, and Bifrost sends that credential on their calls. A call with none is answered 401 `relay_auth_required` with a link to connect. The relay form, the Sessions page and the sign-in pages support relays.
