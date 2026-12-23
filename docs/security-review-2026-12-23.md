# Security Review Report — 2026-12-23

- **Scope**: Full repository (`cmd/`, `internal/`, `deploy/`, `Procfile`, `.gitignore`, `.gcloudignore`, `SPEC.md`, `README.md`)
- **Review Method**: Independent, read-only defensive source code and GCP configuration audit conducted in a fresh context prior to remediation
- **Summary**: **0 Critical**, **3 High**, **8 Medium**, **5 Low**, **2 Informational** findings identified. All **High**, **Medium**, **Low**, and actionable **Informational** findings have been remediated and covered by regression tests (`go test -race ./...`).

---

## Findings & Remediation Summary

| ID | Severity | Area | Summary | Status |
| --- | --- | --- | --- | --- |
| H-1 | High | `internal/auth/middleware.go` | Rate limiter memory exhaustion, O(N²) scan under mutex, IPv6 `/64` bypass, concurrent burst bypass, and blocking Argon2id semaphore starvation | **Fixed** |
| H-2 | High | `internal/epub/epub.go` | Image decompression bomb (pixel flood OOM before `image.Decode`) & single-axis cover resize bypass | **Fixed** |
| H-3 | High | `internal/auth/middleware.go` | Unreliable `ModTime` check on Cloud Run secret volume mounts, silent reload errors, and in-flight revocation resurrection race | **Fixed** |
| M-1 | Medium | `deploy/deploy.sh`, `.gcloudignore`, `.gitignore` | Overbroad `--source .` upload risking leakage of Go source or local secret files | **Fixed** |
| M-2 | Medium | `internal/storage/local.go`, `storage.go` | `LocalStore.safePath` silently collapsing `../` via `filepath.Clean("/"+key)` and lacking symlink confinement | **Fixed** |
| M-3 | Medium | `internal/admin/admin.go` | Unbounded `io.ReadAll` in-memory EPUB buffering during `RebuildIndex` | **Fixed** |
| M-4 | Medium | `internal/storage/gcs.go` | GCS `*storage.Writer` closed on write errors without cancelling context (risking truncated object commits) | **Fixed** |
| M-5 | Medium | `internal/auth/middleware.go`, `cmd/opds-server/main.go` | Single-header `X-Forwarded-For` parsing and unconditional trust outside Cloud Run | **Fixed** |
| M-6 | Medium | `internal/auth/password.go`, `cmd/opds-admin/main.go` | No minimum password length enforced for internet-exposed HTTP Basic Auth | **Fixed** |
| M-7 | Medium | `internal/catalog/cache.go` | Global mutex on every request, caller context cancellation poisoning shared refresh, and missing error backoff | **Fixed** |
| M-8 | Medium | `cmd/opds-server/main.go`, `internal/opds/handler.go`, `deploy/deploy.sh` | Default 1 MiB `MaxHeaderBytes`, unbounded search queries/log fields, and default Cloud Run concurrency (80) on `256Mi` | **Fixed** |
| L-1 | Low | `internal/auth/password.go` | Missing upper/lower bounds on decoded Argon2id hash length, salt length, and iterations | **Fixed** |
| L-2 | Low | `internal/auth/middleware.go`, `internal/admin/users.go` | `\x00` delimiter ambiguity in HMAC cache key & control chars allowed in usernames | **Fixed** |
| L-3 | Low | `internal/admin/users.go` | Silent Secret Manager version-cleanup errors & non-atomic `LocalUsersBackend` writes | **Fixed** |
| L-4 | Low | `deploy/setup-gcp.sh`, `deploy/deploy.sh` | Existing-bucket UBLA/PAP enforcement gap & comma-splitting risk in `--set-env-vars` | **Fixed** |
| L-5 | Low | `handler.go`, `catalog.go`, `epub.go`, `admin.go`, `gcs.go` | Missing CSP header, redirect `Cache-Control`, strict RFC 5987 encoding, UTF-8 byte slicing, `NaN`/`Inf` series indices, key prefix checks, and partial cover cleanup | **Fixed** |
| I-1 | Info | `internal/opds/handler.go`, `deploy/deploy.sh` | Download audit logging, single-op GCS streaming on plain GET, and GCP budget alert guidance | **Implemented / Documented** |
| I-2 | Info | `SECURITY.md` | Non-Cloud-Run TLS termination note and `RebuildIndex` operational caveats | **Documented** |

---

## Detailed Finding Notes & Fixes Implemented

### High Severity

1. **[H-1] Rate Limiter & Auth Semaphore Hardening** (`internal/auth/middleware.go`)
   - Normalized IPv6 clients to `/64` prefixes (`netip.PrefixFrom(addr, 64).Masked()`) and unmapped IPv4-mapped IPv6 addresses.
   - Enforced a hard cap of `4,096` tracked entries in `failures` with throttled expiration sweeps (max once per 30s) and oldest-entry eviction.
   - Added a per-IP in-flight concurrency cap (`maxInflightPerIP = 2`) before entering Argon2id verification.
   - Passed request context into `verify` and acquired `hashSem` using `select` against `ctx.Done()` and a `2s` timeout (returning `503 Service Unavailable` with `Retry-After: 2`).

2. **[H-2] EPUB Cover Decompression Bomb & Dual-Axis Resize Guard** (`internal/epub/epub.go`)
   - Added `image.DecodeConfig` pre-flight check rejecting covers with `Width/Height <= 0`, `> 10,000 px`, or total pixels `> 40,000,000` before calling `image.Decode`.
   - Bounded both axes in `resizeToFit` (full covers `1200 × 1600`, thumbnails `300 × 450`).

3. **[H-3] Cloud Run Secret Volume Reload & Revocation Race** (`internal/auth/middleware.go`)
   - Replaced `os.Stat().ModTime()` change detection with a periodic SHA-256 content digest check on `/secrets/users.json` (logging read/parse errors via `slog`).
   - Added a monotonic `usersGen` counter under `a.mu` so an in-flight `VerifyPassword` cannot re-insert a revoked user into the HMAC cache after a reload.

### Medium Severity

4. **[M-1] Staging-Only Cloud Run Deployment** (`deploy/deploy.sh`, `.gcloudignore`, `.gitignore`)
   - `deploy/deploy.sh` compiles `./server` into a clean `mktemp -d` staging directory containing only `server` and `Procfile` and deploys `--source "${STAGE_DIR}"`.
   - Switched `.gcloudignore` to a strict allowlist (`*`, `!server`, `!Procfile`) and expanded `.gitignore` to exclude `users.json`, `*credentials*.json`, `*.key`, `*.pem`, and `*.epub`.

5. **[M-2] Strict Storage Key Validation & `os.Root` Confinement** (`internal/storage/storage.go`, `local.go`, `gcs.go`)
   - Added `storage.ValidateKey` rejecting empty keys, leading/trailing `/`, `\`, control characters, and `.` / `..` segments across both `LocalStore` and `GCSStore`.
   - Migrated `LocalStore` to Go's `os.OpenRoot` for kernel-level symlink confinement and rejected directories on `ObjectMeta`/`OpenObject`.

6. **[M-3] Bounded Streaming in `RebuildIndex`** (`internal/admin/admin.go`)
   - Replaced `io.ReadAll` with bounded temp-file streaming (`io.LimitReader`, 500 MiB cap) parsed via `epub.ParseFile`.

7. **[M-4] Abort GCS Uploads on Write Error** (`internal/storage/gcs.go`)
   - Created a cancellable child context per GCS writer and called `cancel()` before `w.Close()` on any write/copy error so truncated objects are aborted cleanly.

8. **[M-5] Safe `X-Forwarded-For` Parsing & Configurable Proxy Hops** (`internal/auth/middleware.go`, `cmd/opds-server/main.go`)
   - Parsed all `r.Header.Values("X-Forwarded-For")` entries right-to-left using `TrustedProxyHops` (`OPDS_TRUSTED_PROXY_HOPS`, defaulting to `1` on Cloud Run via `K_SERVICE` and `0` locally).

9. **[M-6] Minimum Password Strength & Random Generator** (`internal/auth/password.go`, `cmd/opds-admin/main.go`)
   - Enforced `MinPasswordLength = 12` (and `MaxPasswordLength = 256`) in `ValidatePassword` / `HashPassword`.
   - Added `opds-admin user add --generate <username>` generating a 20-character random password via `crypto/rand`.

10. **[M-7] Lock-Free Catalog Cache Fast Path & Error Backoff** (`internal/catalog/cache.go`)
    - Switched `nextCheckNs` to `atomic.Int64` for lock-free hot reads, detached GCS refreshes with a bounded 10-second context, and added 5-second error backoff + structured logging.

11. **[M-8] Header, Search, Log, and Concurrency Bounds** (`cmd/opds-server/main.go`, `internal/opds/handler.go`, `internal/catalog/catalog.go`, `deploy/deploy.sh`)
    - Set `MaxHeaderBytes: 16 << 10`, capped credential/log fields to 128 chars, capped search queries to 256 bytes / 16 terms, and set `--concurrency=20` in `deploy/deploy.sh`.

### Low & Informational

12. **[L-1 .. L-5, I-1]**
    - Bounded Argon2id decoded salt (`>= 16B`), hash (`16–64B`), iterations (`<= 20`), and parallelism (`<= 4`).
    - Length-prefixed `username` in `credentialKey` and rejected ASCII control characters in usernames.
    - Surfaced warnings if Secret Manager version cleanup fails; made `LocalUsersBackend.WriteUsers` atomic (`0600` temp file + rename, `0700` dir).
    - Re-asserted UBLA/PAP on existing buckets in `deploy/setup-gcp.sh` and switched `deploy/deploy.sh` to `--set-env-vars="^|^..."`.
    - Added `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`, `Cache-Control: private, no-store` on `/`, strict RFC 5987 `Content-Disposition` encoding, rune-safe truncation (`TruncateRunes`), finite `float64` checks on series indices, `books/` & `covers/` prefix assertions, partial cover upload cleanup in `AddBook`, structured download audit logging, and single-op GCS streaming on plain GETs.

---

## Verification

Regression tests were added covering every High, Medium, and Low fix across `cmd/opds-admin`, `internal/auth`, `internal/epub`, `internal/storage`, `internal/catalog`, `internal/admin`, `internal/opds`, and `internal/web`, verified with `go vet ./...` and `go test -race ./...`.

---

## Pass 2 — Post-HTML UI Security & Functional Audit

A second independent, read-only pass reviewed the newly added `internal/web` HTML catalog UI and verified all Pass 1 remediations. No Critical vulnerabilities, XSS, open redirects, or auth/path-traversal regressions were found. All 14 identified security and functional issues were fixed and covered by regression tests:

- **High (Functional)**:
  - `cmd/opds-admin/main.go`: Added `parseInterspersedFlags` so flags placed after positional arguments (e.g., `opds-admin add book.epub --title ...`, `opds-admin edit <id> --title ...`) work as documented.
  - `deploy/deploy.sh`, `deploy/setup-gcp.sh`: Used Bash 3.2-safe empty array expansion (`${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"}`) for macOS default `/bin/bash` compatibility under `set -u`.
  - `internal/epub/epub.go`: Added normalized ZIP path lookup with `url.PathUnescape` fallback so EPUBs with percent-encoded (`%20`, non-ASCII) or Windows-separated OPF/cover paths parse reliably.
- **Medium (Security & Functional)**:
  - `internal/auth/middleware.go`: Serialized `reloadFromDisk` with `reloadMu` to eliminate concurrent reload races overwriting a newer revocation with stale data.
  - `internal/web/web.go`, `cmd/opds-server/main.go`: Added optional `OPDS_PUBLIC_URL` (`PublicBaseURL`), strict `Host` validation in `buildOPDSURL`, and gated `X-Forwarded-Proto` behind `TrustedProxyHops` / `K_SERVICE`.
  - `internal/opds/handler.go`, `internal/web/web.go`: Implemented RFC 9110 §13.1.2 weak ETag (`W/"..."`) comparison across all `If-None-Match` headers so Cloud Run GFE-weakened ETags return `304 Not Modified`.
  - `internal/opds/handler.go`: Deferred `Content-Disposition`, `Cache-Control`, `ETag`, and `Content-Range` until after validation/object open succeeds so 404/416/500 errors never leak download or long-cache headers.
  - `internal/admin/admin.go`: Made `RebuildIndex` recover cleanly from corrupted `catalog.json` and guarantee unique book IDs across duplicate directories.
  - `internal/catalog/catalog.go`, `internal/web/templates/book.html`: Filtered empty slugs in `SeriesList()`/group lookups and rendered plain text instead of broken `<a>` tags when slugs are empty.
- **Low**:
  - Validated ASCII digits in `formatPublished` before slicing, fell back to `RemoteAddr` on non-IP `X-Forwarded-For` tokens and returned `408 Request Timeout` on `context.DeadlineExceeded`, added `Content-Length` + `HEAD` body suppression in `render`/`writeXML`, guaranteed strictly monotonic mtime generations in `LocalStore.WriteCatalog`, and aligned `SPEC.md` (`OPDS_REFRESH_TTL`, length-prefixed HMAC formula, HTML UI status).

