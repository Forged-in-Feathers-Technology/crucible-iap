# Reverse proxy configuration examples

Crucible IAP ships with a bundled Caddy container for zero-config TLS. If you
already run a reverse proxy (nginx, Traefik, HAProxy, your own Caddy instance,
etc.) you can bypass the bundled one.

## Content security policy

The UI image applies a per-request nonce policy to its pages. The nginx,
Traefik and standalone Caddy examples pass the UI's policy through unchanged.
Keep HSTS and frame headers at the proxy. Preserve the UI's
`Content-Security-Policy` header and omit proxy CSP rules. Browsers enforce
both policies when a proxy adds one, and a proxy policy can block scripts
that the UI authorised with its nonce.

## Quick start

```bash
# Use your own reverse proxy
docker compose --profile external-proxy up -d

# Use your own reverse proxy + bundled Authentik IdP
docker compose --profile external-proxy --profile authentik up -d
```

The API will be available at `127.0.0.1:8080` and the UI at `127.0.0.1:3000`
on the Docker host. Configure your proxy to forward to those addresses.

Set `CRUCIBLE_API_EXPOSE=0.0.0.0` in `.env` only if your proxy runs on a
different host and needs to reach the container over the network.

## Examples in this directory

| File | Proxy |
|------|-------|
| `nginx.conf` | nginx (place in `/etc/nginx/sites-available/`) |
| `traefik.yml` | Traefik v3 (file provider or Docker labels) |
| `caddy-standalone.Caddyfile` | Caddy running outside Docker Compose |

## Grafana access gate (required)

Grafana serves dashboards (stack names, run counts, metrics) and must not be readable
without signing in to Crucible. The bundled Caddy gates `/grafana/*` for you; **an external
proxy must do the same, or Grafana is exposed anonymously to anyone who can reach it.**
All three examples in this directory include the gate. If you copy only part of an example,
copy this part.

How it works: before every request under `/grafana/`, your proxy asks the Crucible API
whether the browser holds a valid Grafana session cookie. The API answers without touching
the database, so the check is cheap enough to run for every dashboard asset.

The contract every proxy must follow:

- **Check path:** a subrequest to `/auth/grafana-check` on the API (`127.0.0.1:8080` in the
  examples). A `2xx` answer lets the request through; anything else is returned to the browser.
- **Cookie:** `crucible_grafana`, scoped to `/grafana`, 15 minutes, issued when the user signs
  in and refreshed with the session. It is a Grafana-only token: it is not accepted by the API.
- **Strip the `Cookie` header before Grafana.** Grafana must never see the gate cookie.
- **Signed out, an asset, panel or API request:** `401`.
- **Signed out, a browser navigation:** a redirect to `/login?next=...`, so the user signs in
  and comes back. The API recognises a navigation by the `Sec-Fetch-Dest: document` header.
- **Pass the original URI** to the check (`X-Forwarded-Uri`; Caddy and Traefik do this on their
  own, the nginx example sets it) so the sign-in redirect can return to the same page.

Per proxy:

- **Caddy:** `forward_auth 127.0.0.1:8080 { uri /auth/grafana-check }` and
  `header_up -Cookie` on the Grafana `reverse_proxy`.
- **nginx:** `auth_request` to an internal location that proxies to the check with `GET` and
  no request body, and `proxy_set_header Cookie ""` on `/grafana/`. nginx's `auth_request`
  only understands 2xx, 401 and 403, so the example hides the `Sec-Fetch-*` headers from the
  check (the API then answers a plain `401`) and issues the sign-in redirect itself. nginx
  cannot URL-encode the original URI, so **a signed-in user returns to the Grafana home
  rather than the exact page they asked for.**
- **Traefik:** a `crucible-grafana` router (priority 100, so the catch-all UI router cannot take
  `/grafana`) with a `forwardAuth` middleware and a middleware that blanks the `Cookie` header.

Exposing Grafana's port: `CRUCIBLE_GRAFANA_EXPOSE` controls which address the Grafana
container port is published on. Leave it at the default (loopback) unless your proxy runs on a
different host. **If you set `CRUCIBLE_GRAFANA_EXPOSE=0.0.0.0`, Grafana is anonymously readable
by anyone on your network who can reach that port, because they bypass the proxy and its gate.**
Limit that port to the proxy host with a firewall.

## Important: Grafana iframe embedding

The `/monitoring` page embeds Grafana panels as iframes loaded from `/grafana/*`.
Apply `X-Frame-Options: DENY` outside the Grafana route so browsers can embed the panels. The UI's policy allows same-origin frames.

Apply those headers only to non-Grafana routes. In Caddy:

```caddy
@notgrafana not path /grafana/*
header @notgrafana X-Frame-Options "DENY"
```

In nginx, the example drives the header from a `map` on the request path: the value is empty
under `/grafana/` (nginx omits a header whose value is empty) and `DENY` everywhere else, so
the header is still set on every other response. In Traefik, the Grafana router uses a headers
middleware without `frameDeny`; every other router keeps `frameDeny`.

## Important: SSE log streaming

The live run log endpoint (`GET /api/v1/runs/:id/logs`) uses Server-Sent Events.
Your proxy **must** disable response buffering for this path, otherwise logs
will only appear after the run completes.

- **nginx:** `proxy_buffering off;` on the `/api` location
- **Traefik:** buffering is disabled by default for SSE
- **Caddy:** use `flush_interval -1` on the reverse_proxy directive
- **HAProxy:** `option http-server-close` + `timeout tunnel 3600s`
