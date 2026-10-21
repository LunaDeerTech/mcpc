# Reverse proxy requirements

MCPC Terra listens on plain HTTP (default `:8080`). The Compose deployment
does not contain a TLS terminator or a domain service. Point your own HTTPS
reverse proxy at Terra and set `MCPC_PUBLIC_URL` to the exact external URL
(without a trailing slash).

The proxy must:

- preserve the `Host` only for ordinary routing; OAuth issuer/audience always
  come from `MCPC_PUBLIC_URL`;
- preserve the incoming `Authorization` header for `/mcp/*`; this is required
  for project Bearer tokens, and the proxy must not replace it with its own
  credential;
- forward `OPTIONS` and preserve `Access-Control-*` response headers for the
  public `/mcp/*`, `/oauth/*`, and `/.well-known/*` endpoints; Terra restricts
  browser CORS using the shared OAuth/MCP host allowlist on the Settings page;
- forward `/mcp/*` request and response bodies without buffering so Streamable
  HTTP can stream;
- forward `Upgrade`, `Connection`, and WebSocket frames for `/agent/v1/connect` and `/agent/v1/tunnel-stream`;
- do not impose a small request/response body limit on `/tunnel/*`; tunnel traffic is streamed and may exceed Terra's ordinary API body limits.

These snippets are examples only; none of the components below is installed or
managed by MCPC.

## Nginx

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header Authorization $http_authorization;
    proxy_set_header X-Forwarded-Proto https;
    proxy_buffering off;
}
location /agent/v1/connect {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_read_timeout 1h;
}
```

## Caddy

```caddyfile
mcpc.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}
```

Caddy's normal reverse proxy preserves WebSocket upgrades. Certificate
issuance and DNS remain the operator's responsibility.

## Traefik

```yaml
http:
  routers:
    mcpc:
      rule: Host(`mcpc.example.com`)
      service: mcpc
      entryPoints: [websecure]
      tls: {}
  services:
    mcpc:
      loadBalancer:
        servers:
          - url: http://127.0.0.1:8080
```

Ensure the selected entry point and any middleware do not buffer or reject the
WebSocket upgrade.

## Public tunnel proxying

An active tunnel is exposed as `MCPC_PUBLIC_URL/tunnel/<secret>/...`. The secret is a
bearer capability and must not be logged, indexed, or rewritten by an external
proxy. Keep the entire path, query string, HTTP method, request body, response body,
and WebSocket upgrade intact. Terra handles the internal prefix removal and opens a
separate authenticated Luna data stream for each upstream connection.

The external proxy should not inject application credentials into `/tunnel/*`. Terra
removes its own `mcpc_session` cookie and `X-CSRF-Token`, discards inbound
`Forwarded`/`X-Forwarded-*` values, and writes trusted `X-Forwarded-Host`,
`X-Forwarded-Proto`, and `X-Forwarded-Prefix` values for the proxied application.
`X-Forwarded-Proto` is derived from `MCPC_PUBLIC_URL`, so configure that URL to the
actual external HTTPS origin in production. Application `Authorization`, `Origin`,
and non-Terra cookies are preserved.

Because tunnels are mounted under a random path prefix, Terra rewrites root-relative
`Location` headers and root cookie paths to `/tunnel/<secret>/`. It strips cookie
`Domain` attributes. `__Host-` cookies cannot be made valid under a path prefix and
are therefore dropped. Applications that emit absolute root URLs in HTML, JavaScript,
CSS, manifests, WebSocket URLs, or client-side routing still need explicit base-path
support; Terra does not rewrite arbitrary response bodies.

For Nginx, the general `location /` shown above already carries normal tunnel HTTP
traffic. Ensure WebSocket upgrade headers are also enabled for tunnel paths, for
example:

```nginx
location /tunnel/ {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_buffering off;
    proxy_read_timeout 1h;
}
```

Use your existing Nginx `map` for `$connection_upgrade` if present. Caddy and Traefik
normally preserve WebSocket upgrades automatically, but buffering, body-size, WAF, or
path-normalization middleware must still be checked for `/tunnel/*`.
