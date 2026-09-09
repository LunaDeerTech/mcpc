# Reverse proxy requirements

MCPC Terra listens on plain HTTP (default `:8080`). The Compose deployment
does not contain a TLS terminator or a domain service. Point your own HTTPS
reverse proxy at Terra and set `MCPC_PUBLIC_URL` to the exact external URL
(without a trailing slash).

The proxy must:

- preserve the `Host` only for ordinary routing; OAuth issuer/audience always
  come from `MCPC_PUBLIC_URL`;
- forward `/mcp/*` request and response bodies without buffering so Streamable
  HTTP can stream;
- forward `Upgrade`, `Connection`, and WebSocket frames for `/agent/v1/connect`;
- allow request bodies and responses large enough for the 1 MiB file limit.

These snippets are examples only; none of the components below is installed or
managed by MCPC.

## Nginx

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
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
