# AGENTS.md

## Project overview

A Traefik plugin that rewrites `X-Real-IP` and `X-Forwarded-For` with the visitor IP when the TCP peer is a Cloudflare, Fastly, Gcore or Bunny edge. Vendor edge ranges are fetched periodically, cached optionally, and matched per request; the rewrite happens only for peers inside the matched vendor's ranges.

The plugin is a single Go module with **zero dependencies**: module `github.com/aldy505/traefik-plugin-cdn`, package `cdnrealip`. Traefik executes it through its Yaegi interpreter, not as a compiled binary. The module path must match `import` in `.traefik.yml` and the `moduleName` in user configs.

## Repository layout

- `plugin.go` — `Config`, `CreateConfig`, `New`, `Middleware.ServeHTTP`, header extraction/normalization, XFF modes, one-time misconfiguration warning.
- `ipset.go` — CIDR parsing, merged IPv4 ranges with binary search, IPv6 prefix matching, IPv4-mapped prefix conversion.
- `provider.go` — built-in vendor specs, HTTP fetch and format parsing, shared runtime registry, disk cache, refresh loop and backoff.
- `*_test.go` — table-driven unit tests plus `httptest` servers for fetch/refresh/cache paths.
- `.traefik.yml` — plugin manifest (`displayName`, `type`, `import`, `summary`, `testData`).
- `example/` — Docker Compose stack using Traefik `localPlugins` and `whoami`.
- `.github/workflows/test.yaml` — gofmt check, `go vet`, `go test -race`.

## Commands

```bash
gofmt -l .                      # must print nothing
go vet ./...
go test -race -count=1 ./...
go run github.com/traefik/yaegi/cmd/yaegi@v0.16.1 test .   # interpreter compatibility
cd example && docker compose up                            # manual demo
```

There is no Makefile. CI runs the first three; run the Yaegi test whenever touching interpreted code (all of it).

## Constraints

- **No external dependencies and no cgo.** Keep `go.mod` dependency-free; do not add a `go.sum` or `vendor/`. Traefik plugins are interpreted and fetched by Traefik itself.
- **Yaegi compatibility.** Avoid syntax newer than the interpreter supports. In particular, do not use `for i := range n` (Go 1.22 range-over-int); use a classic loop (there is one in `ipset.go` with a comment explaining why). Avoid `//go:embed`. `sync`, `time`, `net`, `net/http`, `encoding/json`, `os`, `sort`, `hash/fnv` and goroutines are all fine.
- **Package name stays `cdnrealip`.** Traefik locates `New` in the imported package; renaming to `main` breaks loading.
- **The `New` signature is part of the plugin contract:** `func New(_ context.Context, next http.Handler, config *Config, name string) (http.Handler, error)`. `CreateConfig` must stay in sync with defaults applied in `New`.

## Architecture

`New` validates the config, builds the vendor list in configured order, then calls `acquireStore` for each vendor definition.

`acquireStore` deduplicates by `name|urls|cidrs` in a package-level registry, so one process has one store and one refresher per definition. It loads a definition-keyed cache file (`<vendor>-<digest>.json`) when `cacheDir` is set. Vendors with only static `cidrs` build their matcher immediately; vendors with URLs start a process-lifetime goroutine.

`refresh` is all-or-nothing: if any URL fails, returns a non-200, exceeds 8 MiB, or yields zero parseable addresses, the previous matcher is kept. Only a fully successful fetch builds a new immutable `*ipSet` and swaps it under a mutex, then writes the cache via temp file plus rename. Failures retry with exponential backoff from 1 minute up to `refreshInterval`; success resets it.

`ServeHTTP` parses `req.RemoteAddr`, walks vendors in order, and stops at the first whose matcher contains the peer. It reads the vendor's client-IP headers (rightmost valid entry for comma-separated values), validates the result with `net.ParseIP`, then either skips the rewrite or sets `X-Real-IP` and applies the `X-Forwarded-For` mode. `stripUntrustedCDNHeaders` deletes vendor-specific headers only when no vendor matched.

## Invariants

- The only trusted input for the peer decision is `req.RemoteAddr`. Never trust `X-Forwarded-For` alone, and never mutate `RemoteAddr`.
- Every header value used must be parsed by `net.ParseIP` and re-serialized from the parsed IP; never forward raw header text.
- Published `*ipSet` values are immutable. Replace the pointer under `ipStore`'s mutex; never mutate a live matcher.
- A failed refresh must never shrink or clear the trusted set.
- Vendor match order equals config order; the first match wins.
- `replace` writes only the visitor entry because Traefik's proxy appends the peer to `X-Forwarded-For` after middlewares. Do not append the client IP in the middleware.
- The guard that skips rewriting when the resolved IP equals the peer is load-bearing: it prevents duplicated edge entries and flags missing `insecure`/`trustedIPs` configuration. Keep it and its one-time warning.
- `ServeHTTP` never rejects traffic. Missing or invalid headers mean pass-through, never an error status.
- `Fastly-Client-IP` is client-settable at Fastly's edge; only read it from a Fastly peer, and keep the VCL caveat in the README.

## Traefik interactions to remember

- Traefik wraps every HTTP entrypoint with `forwardedHeaders`, which runs before routers and middlewares. Without `insecure: true` (or `trustedIPs`), Traefik deletes `X-Forwarded-*` and `X-Real-Ip` and sets `X-Real-Ip` to the peer. The documented deployment uses `insecure: true` so the plugin can do the trust decision; do not "fix" the README back to requiring `trustedIPs`.
- With `insecure: true`, `X-Forwarded-Proto`, `X-Forwarded-Host`, `X-Forwarded-Tls-Client-Cert` and `X-Forwarded-For` are client-controllable. Keep the README's short security note.
- Traefik's fast proxy appends the peer address to `X-Forwarded-For` after the middleware chain. Downstream therefore sees `<visitor>, <edge>` with the default mode.
- `X-Real-Ip` is set by Traefik from the peer when absent; the middleware overwrites it only for matched CDN peers.

## Adding a vendor

1. Add a `vendorSpec` to `builtinVendorSpecs` in `provider.go` with the list URLs and client-IP header priority.
2. Add its name to `defaultVendorNames`.
3. Add a row to the README vendor table and, if the response shape is new, a parsing case to `TestCollectAddresses`.
4. No cache migration is needed: cache files are keyed by definition digest.

## Adding a config option

Add a field with a `json` tag to `Config`, apply its default in `New` (and `CreateConfig` when the default must be visible before decoding), validate it with an error prefixed `traefik-plugin-cdn:`, document it in the README configuration table, and add a case to `TestNewValidation` when it can be invalid.

## Testing guidance

- Prefer table-driven tests. Use `httptest` for fetch/refresh paths and `t.TempDir()` for caches; the default test run must not touch the network.
- Cover IPv4 and IPv6, `/32` and `/0` boundaries, mixed v4/v6 lists, and header values with ports, zones, garbage entries and multiple comma-separated entries.
- Do not assert order when walking JSON with `collectAddresses`: map traversal is unordered, so sort before comparing (see `TestCollectAddresses`).
- Tests must pass under both `go test` and `yaegi test`; flakiness under Yaegi usually means a hidden ordering assumption.
- When changing the rewrite path, add or update tests for: untrusted peer, trusted peer, header equal to the edge IP, invalid header, missing header, and every XFF mode.

## Documentation

- README order is fixed: usage first, then configuration as a table, then technical detail. Keep it that way.
- Prose is not hard-wrapped at 80 columns; write one paragraph per line. Tables stay tables. Do not repeat the same content in multiple sections.
- Keep `.traefik.yml`'s `testData` decodable into `Config`; it is used by plugin tooling.
- Document user-visible behavior changes (defaults, modes, sanitization interactions), not implementation details or change logs.

## Commit and CI

Use Conventional Commits. Before committing, run `gofmt -l .`, `go vet ./...`, and `go test -race -count=1 ./...`; add `yaegi test .` when the change touches interpreted code. CI enforces the first three.
