# traefik-plugin-cdn

Traefik middleware that restores the real visitor IP in `X-Real-IP` and `X-Forwarded-For` when a request arrives from Cloudflare, Fastly, Gcore or Bunny, and leaves requests from everything else untouched.

## Usage

Run Traefik with `forwardedHeaders.insecure: true` and let this plugin perform the trust decision. Traefik then keeps the CDN's `X-Real-IP`/`X-Forwarded-For` intact (and only fills `X-Real-IP` from the peer when it is absent), so Gcore and Bunny — which send only those two headers — can be restored. Without `insecure`, Traefik deletes them at the entrypoint before any middleware runs, and those two vendors cannot work. Cloudflare and Fastly are unaffected either way because they send dedicated headers (`CF-Connecting-IP`, `Fastly-Client-IP`).

Enable the plugin in the static configuration:

```yaml
entryPoints:
  web:
    address: ":80"
    forwardedHeaders:
      insecure: true

experimental:
  plugins:
    cdnRealIP:
      moduleName: github.com/aldy505/traefik-plugin-cdn
      version: v0.1.0
```

Declare the middleware and attach it to a router in the dynamic configuration:

```yaml
http:
  middlewares:
    cdn-real-ip:
      plugin:
        cdnRealIP:
          vendors: [cloudflare, fastly, gcore, bunny]
          refreshInterval: 12h
          cacheDir: /var/cache/traefik/cdn-realip

  routers:
    app:
      rule: Host(`app.example.com`)
      middlewares: [cdn-real-ip]
      service: app

  services:
    app:
      loadBalancer:
        servers:
          - url: http://app:8080
```

That is the whole setup. The middleware downloads each vendor's published edge ranges, refreshes them in the background, and rewrites the two headers only when the TCP peer belongs to the matched vendor's ranges. A runnable stack lives in `example/`.

Replace `v0.1.0` with the latest tag. Until the first release is tagged, use the local plugin setup described under [Development](#development).

## Configuration

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `vendors` | list | all four built-ins | Vendors to trust, in match order. |
| `clientIPHeaders` | map | per-vendor | Override a built-in vendor's header priority, e.g. `cloudflare: ["CF-Connecting-IP"]`. |
| `extraVendors` | list | none | Custom providers with `name`, `urls`, `cidrs`, `clientIPHeaders`. |
| `refreshInterval` | duration | `12h`, minimum `5m` | How often lists are fetched. |
| `httpTimeout` | duration | `10s`, minimum `1s` | Timeout for a single list fetch. |
| `cacheDir` | path | empty (memory only) | Persist the last good list so a restart trusts ranges before the first fetch. |
| `forwardedForMode` | string | `replace` | How `X-Forwarded-For` is rewritten. |
| `stripUntrustedCDNHeaders` | bool | `false` | Delete vendor-specific client-IP headers on requests that did not come from that vendor. |
| `debug` | bool | `false` | Log each rewrite decision. |

`extraVendors` adds a provider that is not built in:

```yaml
extraVendors:
  - name: my-cdn
    urls:
      - https://cdn.example.com/ips.txt
    cidrs:
      - 203.0.113.0/24
    clientIPHeaders:
      - X-My-CDN-Client-IP
      - X-Forwarded-For
```

`urls` may return plain text (one IP or CIDR per line) or JSON; every string that parses as an IP or CIDR is collected. A vendor with only `cidrs` never fetches anything.

### `X-Forwarded-For` modes

| Mode | Value set by the middleware for visitor `203.0.113.5` with `XFF: 198.51.100.1` |
| --- | --- |
| `replace` (default) | `203.0.113.5` |
| `append` | `198.51.100.1, 203.0.113.5` |
| `prepend` | `203.0.113.5, 198.51.100.1` |
| `preserve` | `198.51.100.1` (left unchanged) |

`X-Real-IP` is always set to the validated visitor IP when a vendor matches.

`replace` is the default because CDN-added chains are inconsistent: Bunny replaces the visitor's `X-Forwarded-For`, while Cloudflare appends the visitor IP to whatever the visitor sent. Only the client IP validated by this plugin is trustworthy, and Traefik's proxy appends the CDN edge to `X-Forwarded-For` after middlewares run, so `replace` already produces the conventional `<client>, <edge>` chain. `append` puts the visitor after a visitor-controlled prefix and duplicates the entry when the CDN already wrote it; `prepend` duplicates it in the same case; `preserve` forwards whatever the CDN sent without normalization.

## How it works

```mermaid
flowchart LR
  visitor -->|request| cdn[CDN edge]
  cdn -->|TCP from edge IP| traefik
  traefik --> mw{peer in vendor CIDRs?}
  mw -->|no| pass[headers unchanged]
  mw -->|yes| header[read vendor client-IP headers]
  header --> valid{valid IP, not the edge?}
  valid -->|no| pass
  valid -->|yes| rewrite[set X-Real-IP, rewrite X-Forwarded-For]
  pass --> app[downstream service]
  rewrite --> app
```

### Vendor ranges and client IP headers

| Vendor | Edge ranges (refreshed) | Client IP header priority |
| --- | --- | --- |
| Cloudflare | `https://api.cloudflare.com/client/v4/ips` | `CF-Connecting-IP`, `True-Client-IP`, `X-Forwarded-For` |
| Fastly | `https://api.fastly.com/public-ip-list` | `Fastly-Client-IP`, `X-Forwarded-For` |
| Gcore | `https://api.gcore.com/cdn/public-ip-list` | `X-Real-IP`, `X-Forwarded-For` |
| Bunny | `https://api.bunny.net/system/edgeserverlist` + `/ipv6` | `X-Real-IP`, `X-Forwarded-For` |

`X-Forwarded-For` fallbacks use the **rightmost** valid entry, which is the one the CDN appended; anything to its left is visitor-controlled. Values that are not valid IPs are ignored and the request passes through unchanged. Bunny and Gcore already put the visitor IP in `X-Real-IP`/`X-Forwarded-For`; for them the plugin verifies that the peer is really the CDN and normalizes the headers (for example, strips a port or compresses IPv6).

### Traefik's forwarding-header sanitization

Every HTTP entrypoint runs Traefik's `forwardedHeaders` handler before routers and middlewares. With `insecure: true` it neither deletes nor validates incoming `X-Forwarded-*`/`X-Real-Ip` values; it only fills the ones that are absent. This is why the setup above works for all four vendors, and why the plugin performs its own peer check instead of relying on Traefik's static `trustedIPs` list.

The tradeoff is that `insecure: true` trusts those headers from every peer, not just CDNs: `X-Forwarded-Proto` (a visitor claiming `https` defeats an HTTP→HTTPS redirect), `X-Forwarded-Host`, `X-Forwarded-Tls-Client-Cert`, `X-Forwarded-For` and `X-Real-Ip` all become client-controlled. The plugin only rewrites `X-Real-IP`/`X-Forwarded-For` for CDN peers; non-CDN requests keep them as sent. Restrict the entrypoint with a network ACL if downstream services rely on those headers.

If you prefer not to use `insecure`, list the vendor ranges in `forwardedHeaders.trustedIPs` instead. Cloudflare and Fastly need nothing because their dedicated headers are not sanitized; Gcore and Bunny need their ranges there, because they send only `X-Real-IP`/`X-Forwarded-For`.

If a vendor matches but the resolved IP equals the edge IP, Traefik filled `X-Real-IP` from the peer (or the CDN did not send a visitor header). The plugin skips the rewrite and logs one warning per vendor, because rewriting would only duplicate the edge address downstream. `req.RemoteAddr` is never modified by Traefik, so the peer gate is unaffected.

### Refresh, caching and matching

- Lists are fetched in the background, immediately on start and then every `refreshInterval`.
- Each vendor updates atomically: if any URL fails or the response contains no addresses, the previous list is kept. A failed refresh never shrinks the trusted set.
- Failed refreshes retry with backoff (1m, 2m, 4m, ... capped at `refreshInterval`); a success resets the backoff.
- Definitions are shared process-wide, so multiple routers and configuration reloads do not multiply fetches. The first instance to use a vendor definition fixes its `refreshInterval`, `httpTimeout` and `cacheDir`; the header list always comes from the instance handling the request.
- Refreshers live for the Traefik process lifetime; stopping them with a canceled plugin context could leave a rebuilt router with a store that never refreshes again.
- With `cacheDir`, the last good list is written after each successful refresh and loaded synchronously at startup, so a restart trusts known ranges before the first fetch finishes. Without it, requests pass through unchanged until that first fetch completes.
- IPv4 ranges are merged and matched with a binary search; IPv6 uses prefix comparisons. The matcher is immutable and swapped atomically, so lookups only take a read lock.

## Security notes

- Only the TCP peer is trusted. If Traefik sits behind another proxy or load balancer, `RemoteAddr` is that proxy, not the CDN, and the plugin will not rewrite anything.
- A vendor match with no valid client-IP header passes the request through unchanged; the plugin never returns an error status and never blocks traffic.
- `Fastly-Client-IP` is not protected at Fastly's edge: a client can set it. The plugin only reads it when the peer is a Fastly edge IP, but any Fastly customer can emit it from a Fastly edge. Pin it in VCL if that matters:
  ```vcl
  if (fastly.ff.visits_this_service == 0 && req.restarts == 0) {
    set req.http.Fastly-Client-IP = client.ip;
  }
  ```
- `True-Client-IP` is Enterprise-only in Cloudflare. `CF-Connecting-IP` is always present and takes priority.
- With `insecure: true`, spoofed `X-Forwarded-*` values reach Traefik and downstream services for non-CDN requests. `stripUntrustedCDNHeaders` only removes vendor-specific headers such as `CF-Connecting-IP`; it intentionally leaves `X-Real-IP`, `X-Forwarded-For` and `Forwarded` alone.
- Do not use these headers as the only authentication or authorization signal; combine with `stripUntrustedCDNHeaders` and network-level ACLs.

## Development

```bash
go vet ./...
go test -race ./...
```

The plugin runs under Traefik's Yaegi interpreter. To check interpreter compatibility as well:

```bash
go run github.com/traefik/yaegi/cmd/yaegi@v0.16.1 test .
```

To run the plugin locally before tagging a release, put this repository under Traefik's local plugin directory (`plugins-local/src/github.com/aldy505/traefik-plugin-cdn`) and declare it with `experimental.localPlugins`. `example/` does exactly that; run `cd example && docker compose up`.

## License

MIT
