# OPDS Ebook Server on Google Cloud

A lightweight, password-protected **OPDS 1.2** ebook server written in Go and hosted on **Google Cloud Run** + **Google Cloud Storage**, designed for sharing a personal EPUB collection with friends for ~$0.00–$0.25/month.

See [SPEC.md](SPEC.md) for the full architecture, security model, and cost breakdown.

## Features

- **Browser Web Catalog (`/`)**: Lightweight, zero-JavaScript, server-rendered HTML library interface (responsive cover grid, book detail pages, search, author/series/tag browsing, automatic dark mode, SVG/ICO favicons, and direct EPUB downloads for laptops/phones).
- **OPDS 1.2 Atom XML** feeds (`/opds`) compatible with CrossPoint, KOReader, Moon+ Reader, Cantook (Aldiko), Thorium, PocketBook, Panels, FBReader, Calibre, and more:
  - Root navigation (`/opds`), All Books (`/opds/all`), Recently Added (`/opds/recent`), Authors (`/opds/authors`), Series (`/opds/series`), Tags (`/opds/tags`), and OpenSearch (`/opds/opensearch.xml` + `/opds/search?q=...`).
  - Streaming EPUB downloads with `ETag` and HTTP `Range` support.
  - Pre-extracted JPEG covers and 300px thumbnails.
- **Per-friend HTTP Basic Auth over HTTPS**:
  - Passwords hashed with **Argon2id** and stored in **Google Cloud Secret Manager** (`opds-users`), with built-in interactive, typeable **EFF Diceware** (`--diceware`), and random (`--generate`) password options.
  - Per-IP (IPv4 / IPv6 `/64`) failed-login rate limiting (`429 Too Many Requests`), structured audit logging, and a short-TTL HMAC-keyed verified cache for fast thumbnail browsing.
- **Zero-redeploy updates**: Adding or removing books via `opds-admin` updates `catalog.json` in GCS; Cloud Run picks up changes automatically within ~30 seconds.
- **Read-only public surface**: No public upload or admin HTTP endpoints. Cloud Run runs under a dedicated service account with strictly read-only bucket access (`roles/storage.objectViewer`).

## Prerequisites

- **Go** (`go.mod` targets Go 1.26+; required for building `opds-admin` and running tests)
- **Google Cloud CLI (`gcloud`)** and a GCP project with billing enabled (only needed for cloud deployment; local dev works offline with zero GCP dependencies)

---

## Local Development & Testing

Run the full test suite:

```bash
go test -race ./...
```

Run locally using a local directory and users file (no GCP required):

```bash
# Build both binaries
go build -o bin/opds-admin ./cmd/opds-admin
go build -o bin/opds-server ./cmd/opds-server

# Create a local friend login and add an EPUB
./bin/opds-admin --users-file ./local-data/users.json user add alice
./bin/opds-admin --local-dir ./local-data/library add ~/Books/my-book.epub

# Start the server locally on :8080
OPDS_LOCAL_DIR=./local-data/library \
OPDS_USERS_FILE=./local-data/users.json \
OPDS_TITLE="My Library" \
./bin/opds-server

# Test with curl
curl -u alice http://localhost:8080/opds
```

---

## Adding Books & Managing Friends (Production)

Install `opds-admin` onto your `PATH` (or build into `bin/opds-admin`) and authenticate once with Application Default Credentials (no static JSON service account keys needed):

```bash
gcloud auth application-default login
go install ./cmd/opds-admin
# or: go build -o bin/opds-admin ./cmd/opds-admin
```

Set your project and bucket in your shell profile (or pass `--project` / `--bucket` on each command):

```bash
export OPDS_PROJECT="your-gcp-project-id"
export OPDS_BUCKET="your-gcp-project-id-opds-library"
```

### Managing Books

```bash
# Add one or more EPUB files (extracts metadata and cover art automatically).
# Re-running is idempotent: unchanged files are skipped, and edited/Calibre-polished
# EPUBs matching an existing ISBN or Title + Author are updated in place (no duplicates).
./bin/opds-admin add ~/Books/dune.epub
./bin/opds-admin add ~/Downloads/*.epub

# Override messy EPUB metadata on add
./bin/opds-admin add ~/Books/book.epub \
  --title "Dune" \
  --author "Frank Herbert" \
  --series "Dune Chronicles" \
  --series-index 1 \
  --tags "Sci-Fi,Classic"

# List, edit, or remove books
./bin/opds-admin list
./bin/opds-admin edit <book-id> --title "Updated Title" --tags "Sci-Fi"
./bin/opds-admin remove <book-id>

# Disaster recovery: rebuild catalog.json from all EPUBs in GCS
./bin/opds-admin rebuild-index
```

### Managing Friend Logins

Friend credentials require at least 12 characters and are stored as Argon2id hashes in Google Cloud Secret Manager (`opds-users`). Older enabled secret versions are automatically destroyed on update so active version count stays at 1 (inside the free tier).

```bash
# Add a friend with a typeable 5-word Diceware passphrase (great for e-reader keyboards)
./bin/opds-admin user add --diceware alice
# (optional: customize word count with --words 4..12, default 5)

# Or type a custom password interactively without echoing (min 12 chars)
./bin/opds-admin user add alice

# Or generate a random 20-character alphanumeric password
./bin/opds-admin user add --generate alice

# List configured usernames
./bin/opds-admin user list

# Revoke a friend's access
./bin/opds-admin user remove alice
```

> **Note**: Cloud Run mounts `opds-users:latest` and `opds-server` checks the file digest every 30 seconds. To guarantee immediate revocation across any warm Cloud Run instance, run `./deploy/deploy.sh`. See [SECURITY.md](SECURITY.md) for the full security policy and [security review report](docs/security-review-2026-12-23.md).

---

## Deploying to Google Cloud

1. **One-time GCP resource setup** (private GCS bucket, least-privilege service account, Secret Manager secret, and scoped IAM bindings):

   ```bash
   PROJECT_ID="your-gcp-project-id" REGION="us-east1" ./deploy/setup-gcp.sh
   ```

2. **Add at least one friend login**:

   ```bash
   ./bin/opds-admin --project "your-gcp-project-id" user add alice
   ```

3. **Build and deploy Cloud Run**:

   ```bash
   PROJECT_ID="your-gcp-project-id" REGION="us-east1" ./deploy/deploy.sh
   ```

4. **Map a free `.cloud.run` domain** (optional, $0/month):

   ```bash
   gcloud alpha run domain-mappings create \
     --service=opds-server \
     --domain=<your-subdomain>.cloud.run \
     --project="your-gcp-project-id" \
     --region="us-east1" \
     --quiet
   ```

---

## Connecting E-Reader Apps

Give each friend:
- **Catalog URL**: `https://<your-subdomain>.cloud.run/opds`
- **Username & Password**: Their personal account created with `opds-admin user add <name>`

Tested OPDS 1.2 reader setup:
- **KOReader**: Search → OPDS catalog → `+` → Enter catalog URL, username, and password.
- **Moon+ Reader**: Net Library → Add New Catalog → Enter catalog URL and login.
- **Cantook (Aldiko) / Thorium / PocketBook / Panels / FBReader**: Add OPDS catalog using the `/opds` URL and Basic Auth credentials.

---

## Monitoring & Email Alerts (Optional, $0/month)

Google Cloud Monitoring includes **1,000,000 free uptime check executions/month** and free alerting policies. Recommended free guardrails:

1. **Uptime Prober Checks** (15-minute HTTPS checks with `--validate-ssl=true` across 3 North America regions — `usa-virginia`, `usa-iowa`, `usa-oregon` — using a dedicated `prober` account):
   - Unauthenticated `GET /opds` → `401` (verifies auth enforcement)
   - Authenticated `GET /opds` → `200` containing `/opds/opensearch.xml`
   - Authenticated `GET /opds/opensearch.xml` → `200` containing `/opds/search?q={searchTerms}`
   - Authenticated `GET /opds/search?q=a` → `200` containing `http://opds-spec.org/acquisition`
   - Authenticated `GET /opds/books/<book-id>/download` with `Range: bytes=0-3` → `206` containing `PK` (verifies GCS streaming & EPUB header in 4 bytes)
   - Authenticated `GET /opds/books/<book-id>/thumbnail` with `Range: bytes=0-15` → `206` (verifies cover delivery in 16 bytes)
   - Authenticated `GET /` → `200` containing `<!DOCTYPE html>` (verifies HTML web catalog)
   - Alert on `monitoring.googleapis.com/uptime_check/check_passed` (`REDUCE_COUNT_FALSE > 1`) so emails fire when 2+ regions fail simultaneously.
2. **Cloud Run `5xx` Error Alert**: Alert when `run.googleapis.com/request_count` (`response_code_class="5xx"`) on `opds-server` is `> 0` over 5 minutes.
3. **Auth-Failure / Lockout Spike Alert**: Create a log-based counter metric on `opds-server` matching `jsonPayload.msg="authentication failed"`, `jsonPayload.msg="authentication rejected: malformed credentials"`, or `httpRequest.status=429`, and alert when count `> 15` in 10 minutes.
4. **GCP Billing Budget Alert**: Set a small monthly budget alert (e.g., $2/month) alongside Cloud Run's `--max-instances=2` cap.

---

## License & Attributions

- Released under the [MIT License](LICENSE).
- The embedded Diceware wordlist ([`internal/auth/eff_short_wordlist.txt`](internal/auth/eff_short_wordlist.txt)) is the **EFF Short Wordlist #1** by the Electronic Frontier Foundation, licensed under [CC-BY-3.0](https://creativecommons.org/licenses/by/3.0/).
