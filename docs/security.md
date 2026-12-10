# Security

Bragibooks is for one operator on a private network. The web interface has no login screen. Anyone on the allowed network who can reach the app can use the keyless interface and protected API.

**Do not expose the Bragibooks port directly to the public internet.** For remote access, use a VPN or an authenticating reverse proxy. Follow the [reverse proxy guide](reverse-proxy.md) for the proxy setup and its security caveats.

## Access on your network

With the External API off, protected API routes and covers accept keyless requests from IPv4 loopback (`127.0.0.0/8`), IPv6 loopback (`::1`), and private IPv4 networks (`10/8`, `172.16/12`, and `192.168/16`). A private-network address does not mean the listener itself is restricted to that network. `SERVER_HOST` is empty by default, so the server binds all interfaces. Set it to `127.0.0.1` for loopback only when running the binary. With Docker, a mapping such as `--publish 127.0.0.1:8888:8000` limits the published port to the host.

The server sets a CSRF double-submit cookie. State-changing requests without a Bearer authorization header must return the `bragibooks_csrf` cookie value in an `X-CSRF-Token` header. Bearer-authenticated requests are exempt. The [reverse proxy guide](reverse-proxy.md#key-injection-caveat) explains why injecting Bearer headers at a proxy needs extra care.

`GET /api/health` does not require API credentials. Any client with an accepted `Host` can read the response, which contains only `{"status":"ok","version":…}` and no library data. The UI shell also loads without API authorization, although its protected requests still need access.

## Enable access for external tools

In Settings, enable External API and copy the server-generated `bk_` key when the app shows it. The key is shown once. Bragibooks stores only its SHA-256 digest.

A client can send `Authorization: Bearer <key>` or the `bragibooks_token` cookie. With the External API enabled, a valid key permits protected requests from any address. Keyless LAN access remains available. A key request does not require `BRAGIBOOKS_TRUSTED_PROXIES`.

The stock browser UI does not send an API key. Forwarding a public client's address through a proxy does not make that client a LAN client. With an accepted Host, the shell loads, but protected `/api` and `/covers` requests return `403` when the External API is off and `401` when it is on without a key. See the [reverse proxy guide](reverse-proxy.md) for a remote UI setup.

## Set allowed hosts

Bragibooks checks the HTTP `Host` on every route, including the UI and health endpoint, before API authorization. It accepts `localhost`, literal loopback/private/link-local IPv4 and IPv6 addresses, and a non-wildcard `SERVER_HOST` by default. This includes a container host's literal LAN address. A DNS name is not accepted merely because it resolves to a private address.

For a LAN hostname, public address, or proxy domain, set the exact names or literal addresses and restart:

```sh
SERVER_ALLOWED_HOSTS=books.lan,books.example
```

The YAML equivalent is the comma-separated string `server.allowed_hosts`. Entries cannot be URLs, suffixes, or wildcards. Invalid entries stop startup. ASCII DNS names are case-insensitive and one trailing dot is ignored. IPv6 authorities must be bracketed, for example `[fd12::1]:8888`. Zone identifiers are not supported. Optional numeric ports from `1` to `65535` are validated but ignored when matching the host. Unspecified addresses such as `0.0.0.0` and `[::]` are not trusted merely because the server binds them.

An accepted Host does not grant API access or bypass key or CSRF checks. Host acceptance also differs from keyless LAN access: native IPv6 ULA and link-local clients need an External API key or an IPv4 path. Only IPv6 loopback (`::1`) and the IPv4 ranges above qualify for keyless access.

## Use a proxy

Host validation and client-address checks are separate. If a proxy preserves the external hostname, include that hostname in `SERVER_ALLOWED_HOSTS`. The proxy may instead send an already-allowed backend Host. `X-Forwarded-Host` and `Forwarded` never override `Host`, even for a trusted proxy.

Set `BRAGIBOOKS_TRUSTED_PROXIES` only when Bragibooks should trust `X-Forwarded-For` to identify the client. The [reverse proxy guide](reverse-proxy.md) covers forwarding headers, remote UI access, and the settings each mode needs.

## Move a legacy admin token

On the first eligible startup after an upgrade, Bragibooks migrates `BRAGIBOOKS_ADMIN_TOKEN` into the External API key. This happens only when `SERVER_API_ENDPOINT_ENABLED` is unset or empty, the External API has no database state yet (disabled and without a key), and the migration has not run before. The app enables the External API and stores the token's SHA-256 digest, not the raw token.

The migration is recorded once. Disabling the API later does not run it again. After migration, change the key in Settings under External API.

If a YAML file sets `server.api_endpoint.enabled` to `false`, the next restart disables the External API even after migration. The migrated key then stops working. Set the YAML value to `true` or remove it before you restart.

If `SERVER_API_ENDPOINT_ENABLED` is set to a non-empty value, the token is not migrated. An explicitly empty value behaves like an unset variable. With the pin set, the first observation records a mark and logs one line. Later startups with the pin do not repeat that message. Removing the pin does not rerun migration. With the pin unset or empty, startup warns that the legacy token is ignored if the External API already has database state or the observation mark is already set. The warning repeats while `BRAGIBOOKS_ADMIN_TOKEN` remains set. A warning that says the token was already migrated can also mean it was previously observed and ignored.
