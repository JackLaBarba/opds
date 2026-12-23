# Security Policy & Architecture

## Security Posture

This OPDS server is designed for hosting a private ebook collection shared with friends over HTTPS on Google Cloud Platform with minimal attack surface:

- **Read-Only Public Surface**: No upload, write, or admin HTTP endpoints exist on `opds-server`. All book and user management happens offline via the local `opds-admin` CLI using developer Application Default Credentials (`gcloud auth application-default login`) — no static service account JSON keys.
- **Least-Privilege Runtime IAM**: Cloud Run runs under a dedicated custom service account (`opds-server-sa`) granted strictly:
  - `roles/storage.objectViewer` on the single private library GCS bucket.
  - `roles/secretmanager.secretAccessor` on the single `opds-users` secret.
- **Private Storage**: The GCS library bucket enforces Uniform Bucket-Level Access (UBLA), Public Access Prevention, and 7-day soft-delete retention.
- **Authentication & Credential Hygiene**:
  - All catalog and OPDS endpoints (`/`, `/books/*`, `/opds/*`, `/static/*`) require HTTP Basic Auth over HTTPS (TLS terminated by Cloud Run). Only `/healthz`, `/robots.txt`, `/favicon.svg`, and `/favicon.ico` (static non-sensitive assets) are public.
  - Per-friend passwords require at least 12 characters (`opds-admin user add --diceware <user>` generates a 5-word EFF Short Wordlist passphrase via `crypto/rand`; `--generate` generates a 20-character alphanumeric password; omitting both prompts interactively for a custom password) and are hashed with **Argon2id** (`m=32 MiB, t=3, p=1`, 16-byte random salt, 32-byte key).
  - Plaintext passwords are never stored in Git, GCS, environment variables, logs, or server RAM. Burst thumbnail requests use a short-TTL (5-minute) verified cache keyed by an ephemeral-key HMAC-SHA256 digest of `(len(username), username, password)`.
  - Unknown usernames execute a constant-time dummy Argon2id check to prevent timing enumeration.
  - Bounded per-IP (IPv4 address / IPv6 `/64` prefix) failure rate limiting, per-IP in-flight concurrency caps, and context-aware Argon2id semaphore timeouts protect the `256Mi` Cloud Run container against DoS.
- **HTTP & Parser Hardening**:
  - Security headers on all responses: `Strict-Transport-Security`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and `Cache-Control: private, no-store` on feeds, HTML pages, downloads, and redirects. CSP is `default-src 'none'; frame-ancestors 'none'` on OPDS/API endpoints and `default-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'` (zero JavaScript, zero inline styles, auto-escaped `html/template`) on HTML catalog pages.
  - `16 KiB` `MaxHeaderBytes`, `ReadHeaderTimeout`, `IdleTimeout`, and Cloud Run `--concurrency=20` / `--max-instances=2`.
  - EPUB XML parsed with Go `encoding/xml` (immune to XXE/Billion Laughs), bounded zip entry reads, and `image.DecodeConfig` dimension/pixel-flood guards before decoding cover images.
  - Clean staging-only Cloud Run deployments (`deploy/deploy.sh` uploads only the compiled `server` binary and `Procfile`).

## Operational Security Recommendations

1. **Immediate Friend Revocation**: Removing a friend with `opds-admin user remove <username>` updates Secret Manager (`opds-users:latest`) and destroys prior versions. Warm Cloud Run instances reload `/secrets/users.json` by content hash every 30 seconds, though Cloud Run's secret-volume mount itself may briefly cache `:latest`. For immediate guaranteed revocation across warm instances, redeploy via `./deploy/deploy.sh`.
2. **Billing Guardrail**: Configure a GCP Billing Budget Alert (e.g., $2/month) alongside Cloud Run's `--max-instances=2` cap.
3. **Audit Logs**: Failed logins and successful EPUB downloads (`username`, `book_id`, `bytes`) are logged as structured JSON to Google Cloud Logging (never logging passwords).
4. **Non-Cloud-Run Hosting**: If ever run outside Cloud Run, terminate TLS and redirect HTTP→HTTPS in front of `opds-server`, and set `OPDS_TRUSTED_PROXY_HOPS` explicitly to match your reverse proxy count (`0` when directly exposed).

## Security Reviews

- [2026-12-23 Independent Defensive Security Review & Remediation Report](docs/security-review-2026-12-23.md)

## Reporting a Vulnerability

If you discover a security issue in this repository, please open a private security advisory on GitHub (`JackLaBarba/opds`) rather than posting exploit details in a public issue.
