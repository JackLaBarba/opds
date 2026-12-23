# OPDS Ebook Server on Google Cloud — Specification & Plan

> **Note**: This document is the original architecture and implementation specification. See [README.md](README.md) and [SECURITY.md](SECURITY.md) for current usage and post-MVP additions (including the server-rendered HTML web catalog, Diceware passphrase generation, favicons, and Cloud Monitoring alerting).

## 1. Overview & Goals

This project provides a **secure, low-cost, password-protected OPDS ebook server** hosted on **Google Cloud Platform (GCP)** for sharing a personal EPUB collection (a few hundred megabytes) with friends.

### Requirements

| Requirement | Target |
| --- | --- |
| **Protocol** | OPDS 1.2 (Atom/XML) for universal e-reader compatibility (KOReader, Moon+ Reader, Cantook/Aldiko, Thorium, PocketBook, Panels, FBReader, Calibre, etc.) |
| **Access Control** | Password-protected over HTTPS; supports per-friend accounts (or a single shared login) |
| **Domain Name** | Clean HTTPS domain (free `*.cloud.run` subdomain or your own custom domain) |
| **Hosting Cost** | Target < $2/month (expected **$0.00 – $0.25/month** using scale-to-zero Cloud Run + GCS) |
| **Cold Starts** | Acceptable after idle periods (`min-instances=0`) |
| **Library Size** | A few hundred MB (~50–500 EPUB files) |
| **Adding Books** | Simple local admin CLI on your computer (e.g., `opds-admin add my-book.epub`); no public upload API |
| **Security** | Private storage, least-privilege IAM, hashed passwords in Secret Manager, zero public write surface |

### Non-Goals

- Public user registration, social features, reading-progress sync, or DRM management.
- Full Calibre library management GUI or in-browser ebook reader (focus is clean OPDS catalog browsing and EPUB delivery, with an optional lightweight HTML download page).
- Supporting non-EPUB formats initially (PDF/CBZ/MOBI can be added later if desired, since the catalog schema stores MIME types per acquisition link).

---

## 2. System Architecture

```mermaid
flowchart LR
    subgraph Readers["Friends' Devices"]
        ER["E-Reader App (OPDS 1.2)"]
        BR["Web Browser (Optional HTML View)"]
    end

    subgraph Admin["Your Local Computer"]
        CLI["opds-admin CLI"]
    end

    subgraph GCP["Google Cloud Platform (Single US Region)"]
        DM["HTTPS Domain (Custom Domain / *.cloud.run)"]
        CR["Cloud Run Service (opds-server, scale-to-zero)"]
        SM["Secret Manager (Hashed User Credentials)"]
        GCS["Private Cloud Storage Bucket (catalog.json, EPUBs, covers)"]
    end

    ER -->|"HTTPS + HTTP Basic Auth"| DM
    BR -->|"HTTPS + HTTP Basic Auth"| DM
    DM --> CR
    CR -->|"Mounted secret (read-only SA)"| SM
    CR -->|"Native GCS SDK (read-only SA)"| GCS
    CLI -->|"Developer ADC (gcloud auth)"| GCS
    CLI -->|"Manage users (Developer ADC)"| SM
```

### How It Works

1. **Read Path (Friends)**:
   - Friends add `https://<your-domain>/opds` to their e-reader app with their username and password.
   - Cloud Run wakes up on demand (~100–300 ms cold start for Go), loads `catalog.json` from the private Cloud Storage bucket into memory, authenticates the request via HTTP Basic Auth against hashed credentials mounted from Secret Manager, and serves OPDS 1.2 XML feeds, cover thumbnails, or streamed EPUB downloads.
   - Cloud Run checks `catalog.json`'s GCS object generation periodically (e.g., every 30 seconds on incoming requests) so newly added books appear automatically **without redeploying**.
2. **Write Path (You, Local Admin)**:
   - On your local machine, you run `opds-admin add path/to/book.epub`.
   - The CLI parses EPUB metadata and cover art locally, generates a resized thumbnail, uploads the `.epub` and cover images to the private GCS bucket, and atomically updates `catalog.json` using GCS optimistic concurrency (`If-Generation-Match`).
   - No admin or write endpoints exist on the public Cloud Run server.

---

## 3. Architecture & Technology Decisions

### 3.1 Custom Lightweight Server vs. Off-the-Shelf (Calibre-Web / Komga / Kavita)

**Recommendation: Build a small, purpose-built OPDS server.**

- Off-the-shelf servers (Calibre-Web, Komga, Kavita) assume a local mutable SQLite database and POSIX filesystem. Running SQLite over Cloud Storage FUSE is unsafe (no POSIX file locking), while adding Cloud SQL (~$10+/mo) or Filestore ($100+/mo) blows past the budget.
- A purpose-built server backed directly by Cloud Storage (`catalog.json` + EPUB objects) requires **no database server**, uses native GCS SDK reads (faster and more reliable than FUSE), keeps container size tiny, and eliminates unnecessary attack surface.

### 3.2 Language: Go (Recommended) vs. Python

| Criterion | Go (Recommended) | Python (Alternative) |
| --- | --- | --- |
| **Cloud Run Cold Start** | ~100–300 ms | ~1–2 s |
| **Memory Footprint** | ~32–64 MB (`256Mi` tier) | ~128–256 MB (`512Mi` tier) |
| **Local Admin CLI Distribution** | Single static binary (`opds-admin`), zero runtime/venv needed | Requires Python 3 + virtualenv on local machine |
| **EPUB & XML Handling** | Stdlib `archive/zip`, `encoding/xml`, `net/http`, `image/*` | `zipfile`, `xml.etree` / `ebooklib`, `Pillow`, FastAPI |
| **Binary / Container Size** | ~15 MB static binary | ~150–250 MB |

We recommend **Go** for minimal cold starts, minimal Cloud Run memory usage, and a zero-dependency local `opds-admin` binary. Python is a solid fallback if you strongly prefer reading/maintaining Python code.

### 3.3 Storage: Private GCS Bucket + `catalog.json` (No Database)

- For 50–500 books, `catalog.json` is roughly **50–300 KB** — trivially fetched in ~50 ms on cold start and held in memory for sub-millisecond feed generation and search.
- Books are streamed directly from GCS through Cloud Run (`io.Copy` / range reads) rather than issuing 302 redirects to GCS Signed URLs. Streaming through Cloud Run ensures 100% e-reader compatibility (many OPDS clients mishandle cross-origin redirects or accidentally forward `Authorization` headers to third-party hosts).

---

## 4. OPDS Protocol & HTTP Endpoints

### 4.1 Primary OPDS 1.2 Endpoints (Atom XML)

All `/opds/*` endpoints require HTTP Basic Auth and emit valid OPDS 1.2 (`application/atom+xml;profile=opds-catalog;...`).

| Endpoint | Feed Kind | Description |
| --- | --- | --- |
| `GET /opds` | Navigation | Root catalog linking to All Books, Recently Added, Authors, Series, and Tags |
| `GET /opds/all` | Acquisition | All books sorted alphabetically by sort-title (paginated, e.g. 50/page) |
| `GET /opds/recent` | Acquisition | Most recently added books first (paginated) |
| `GET /opds/authors` | Navigation | Alphabetical list of authors with book counts |
| `GET /opds/authors/{slug}` | Acquisition | Books by a specific author |
| `GET /opds/series` | Navigation | List of series (for books with series metadata) |
| `GET /opds/series/{slug}` | Acquisition | Books in a series ordered by series index |
| `GET /opds/tags` | Navigation | List of subjects/genres/tags |
| `GET /opds/tags/{slug}` | Acquisition | Books matching a tag |
| `GET /opds/opensearch.xml` | OpenSearch | OpenSearch description enabling native search bars in OPDS readers |
| `GET /opds/search?q={query}` | Acquisition | Case-insensitive search across title, author, series, tags, and description |
| `GET /opds/books/{id}/download` | Binary (`application/epub+zip`) | Streams the EPUB file with `Content-Disposition`, `ETag`, and `Range` support |
| `GET /opds/books/{id}/cover` | Image (`image/jpeg`) | Full extracted book cover |
| `GET /opds/books/{id}/thumbnail` | Image (`image/jpeg`) | Resized thumbnail (~300px wide) for fast catalog browsing |
| `GET /healthz` | Plain text (`ok`) | Unauthenticated liveness probe returning only `ok` (zero library data) |

### 4.2 Browser Web Catalog (`GET /`)

- Opening `https://<your-domain>/` in a browser renders a lightweight, zero-JavaScript, server-rendered HTML catalog (`internal/web`) behind the same HTTP Basic Auth:
  - Responsive book cover grid (`/` All Books, `/recent`, `/authors`, `/series`, `/tags`, `/search?q=...`, `/books/{id}` detail pages with direct EPUB download buttons) with automatic light/dark mode and an expandable OPDS connection guide.
  - Strict zero-script CSP (`default-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'`) and Go `html/template` auto-escaping.
- Content negotiation: if an OPDS client requests `GET /` with `Accept: application/atom+xml` or `application/xml` (without `text/html`), it redirects (`302 Found`) to `/opds`.

---

## 5. Data Model & GCS Bucket Layout

### 5.1 Bucket Structure

Single private GCS bucket (e.g., `<project-id>-opds-library`), Standard storage class, in `us-east1` (Tier 1 pricing, Always Free eligible for both Cloud Run and GCS Standard, same region as Cloud Run):

```text
gs://<bucket-name>/
├── catalog.json
├── books/
│   └── <book-id>/
│       └── <safe-slug>.epub
└── covers/
    └── <book-id>/
        ├── cover.jpg
        └── thumb.jpg
```

### 5.2 `catalog.json` Schema

```json
{
  "version": 1,
  "updated_at": "2026-12-23T15:00:00Z",
  "books": [
    {
      "id": "01JABCDEF1234567890XYZ",
      "sha256": "e3b0c442...",
      "title": "Dune",
      "sort_title": "Dune",
      "authors": [
        { "name": "Frank Herbert", "sort_name": "Herbert, Frank", "slug": "frank-herbert" }
      ],
      "series": "Dune Chronicles",
      "series_index": 1.0,
      "summary": "Set on the desert planet Arrakis...",
      "tags": ["Science Fiction", "Classic"],
      "language": "en",
      "publisher": "Chilton Books",
      "published": "1965-08-01",
      "isbn": "9780441172719",
      "added_at": "2026-12-23T15:00:00Z",
      "file": {
        "object": "books/01JABCDEF1234567890XYZ/dune.epub",
        "filename": "Dune - Frank Herbert.epub",
        "mime_type": "application/epub+zip",
        "size_bytes": 2458192
      },
      "cover": {
        "full_object": "covers/01JABCDEF1234567890XYZ/cover.jpg",
        "thumb_object": "covers/01JABCDEF1234567890XYZ/thumb.jpg",
        "mime_type": "image/jpeg"
      }
    }
  ]
}
```

### 5.3 Concurrency & Cache Freshness

- **Atomic writes**: `opds-admin` reads `catalog.json` along with its GCS object `generation`, and writes back with `If-Generation-Match=<generation>`. If another write occurred concurrently, it retries safely rather than losing updates.
- **Zero-redeploy reads**: `opds-server` caches the parsed catalog in memory and checks GCS object metadata (`Attrs()`) at most once every 30 seconds (configurable via `OPDS_REFRESH_TTL`). If the generation changed, it reloads `catalog.json` atomically via an `atomic.Pointer`.

---

## 6. Authentication & Security Design

### 6.1 Why HTTP Basic Auth over HTTPS?

- E-reader OPDS clients (KOReader, Moon+ Reader, Thorium, Cantook, PocketBook, FBReader, etc.) natively support **HTTP Basic Authentication** over TLS. Browser-based OAuth / Google Sign-In redirects and Google Cloud IAM OIDC tokens are **not** supported by OPDS readers.
- Cloud Run terminates TLS and redirects/rejects unencrypted HTTP, ensuring Basic Auth headers are always encrypted in transit.

### 6.2 Credential Storage & Verification

- **Per-friend accounts**: Store a JSON file of `username` → **salted `argon2id` hash** in **Google Cloud Secret Manager** (`opds-users`).
  - Each friend receives their own username and password so access can be revoked individually without affecting other friends.
  - Plaintext passwords are never committed to Git, never stored in GCS, and never passed as plaintext Cloud Run environment variables.
- **Mounting secrets**: Cloud Run mounts `opds-users:latest` as a read-only secret volume (`/secrets/users.json`) via `--set-secrets`.
- **Fast burst-safe authentication**: Because OPDS readers send Basic Auth on dozens of concurrent thumbnail requests per page load, the server maintains an in-memory, short-TTL (5-minute) verified-credential cache keyed by `HMAC-SHA256(ephemeral-process-key, uint32be(len(username)) || username || password)`. Raw passwords are never retained in memory, cold checks run full `argon2id` verification, and burst thumbnail fetches authenticate in microseconds.
- **Abuse protection**:
  - Per-IP rate limiting on failed authentication attempts (e.g., 10 failures per 5 minutes → `429 Too Many Requests` with `Retry-After`) + constant-time comparisons.
  - Structured Cloud Logging on auth failures (logging username + source IP, never passwords).

### 6.3 GCP Infrastructure & IAM Hardening

- **Private GCS Bucket**:
  - Uniform Bucket-Level Access (UBLA) enabled.
  - Public Access Prevention set to `enforced`.
  - Soft-delete retention enabled (7 days) to recover from accidental deletions.
- **Least-Privilege Runtime Identity**:
  - Dedicated custom Cloud Run Service Account (`opds-server-sa@<project-id>.iam.gserviceaccount.com`) — never the default Compute Engine service account.
  - Granted **only**:
    - `roles/storage.objectViewer` on the single ebooks bucket (strictly read-only).
    - `roles/secretmanager.secretAccessor` on the single `opds-users` secret.
- **Keyless Admin Auth**:
  - `opds-admin` uses your developer Google Account via Application Default Credentials (`gcloud auth application-default login`). No exported static service account JSON keys on your laptop.
- **HTTP Security Headers**:
  - `Cache-Control: private, no-store` on feeds and downloads (so shared proxies never cache private library data; thumbnails/ETags use `Cache-Control: private, max-age=3600`).
  - `Strict-Transport-Security: max-age=31536000; includeSubDomains`
  - `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`
  - `robots.txt` denying all crawlers (`User-agent: *\nDisallow: /`).

---

## 7. Domain Name & HTTPS

- **Selected Option: Free `<subdomain>.cloud.run` Custom URL**
  - Cost: **$0/month** (no registrar fee, zero DNS configuration, automatic Google-managed TLS 1.2+, propagates in ~8–10 seconds).
  - Subdomain is globally unique (6–63 lowercase alphanumeric/hyphen characters) and mapped via `gcloud alpha run domain-mappings create`.
  - A third-party custom domain (e.g., `books.yourdomain.com`) can always be added later if desired.

> **Note on GCP Project Tier**: Using Cloud Storage and Secret Manager requires a **standard billed GCP project** (not the free billing-less Starter Tier sandbox). Even on a standard billed project, GCP's Always Free tiers in `us-east1` keep this workload near $0/month.

---

## 8. Admin Workflow (`opds-admin` CLI)

Adding and managing books happens from your local machine using the `opds-admin` CLI built from this repository.

### Example Commands

```bash
# One-time auth on your laptop (no JSON keys needed)
gcloud auth application-default login

# Add a single EPUB (extracts metadata + cover automatically)
opds-admin add ~/Books/dune.epub

# Add multiple EPUBs at once
opds-admin add ~/Downloads/*.epub

# Add with manual metadata overrides (useful for poorly tagged EPUBs)
opds-admin add ~/Books/draft.epub \
  --title "Dune" \
  --author "Frank Herbert" \
  --series "Dune Chronicles" \
  --series-index 1 \
  --tags "Sci-Fi,Classic"

# List, inspect, edit metadata, or remove books
opds-admin list
opds-admin edit <book-id> --title "Corrected Title" --tags "Sci-Fi,Favorite"
opds-admin remove <book-id>

# Rebuild catalog.json from all EPUBs currently in GCS (disaster recovery)
opds-admin rebuild-index

# Manage friend credentials in Secret Manager (prompts for password securely)
opds-admin user add alice
opds-admin user list
opds-admin user remove alice
```

### EPUB Metadata Extraction Details

- Supports **EPUB 2** and **EPUB 3** (`META-INF/container.xml` → OPF package document):
  - Title, creator(s) and `file-as` sort names, description/blurb, language, publisher, publication date, ISBN/identifiers, subjects/tags.
  - Series name & index from both EPUB 3 (`belongs-to-collection` / `group-position`) and Calibre EPUB 2 conventions (`calibre:series` / `calibre:series_index`).
  - Cover image from EPUB 3 `properties="cover-image"` or EPUB 2 `<meta name="cover">`, decoded and normalized to JPEG (`cover.jpg` max 1200px tall + `thumb.jpg` max 300px wide).
- SHA-256 deduplication prevents accidentally adding the same EPUB twice.

---

## 9. Estimated Monthly GCP Cost & Guardrails

Assuming a new standard billed GCP project in `us-east1`, ~500 MB of EPUBs, and ~5–10 friends downloading ~20–50 books/month:

| Service | Expected Usage | Always Free Allowance | Est. Monthly Cost |
| --- | --- | --- | --- |
| **Cloud Run** (`min-instances=0`, `max-instances=2`, `256Mi`, `1 vCPU`) | ~500–2,000 req/mo, < 1,000 vCPU-sec | 2M req, 180k vCPU-sec, 360k GiB-sec | **$0.00** |
| **Cloud Storage** (Standard, `us-east1`) | ~0.5 GB storage, < 5,000 ops | 5 GB storage, 5k Class A, 50k Class B | **$0.00** (~$0.01 without free tier) |
| **Network Egress** (Cloud Run → Internet) | ~0.2 – 2 GB/mo | 1 GiB/mo (North America) | **$0.00 – $0.15** |
| **Secret Manager** (`opds-users`, 1 active version) | 1 active version, < 1,000 reads | 6 active versions, 10k ops | **$0.00** |
| **Artifact Registry** (or `$0` with `--no-build`) | ~20 MB binary | 500 MB storage | **$0.00** |
| **Free `.cloud.run` Domain Mapping** | 1 domain | Included | **$0.00** |
| **Total (GCP)** | | | **~$0.00 – $0.25 / month** |

### Cost & Abuse Guardrails

- `--min-instances=0` (scale to zero when idle) and `--max-instances=2` (caps worst-case compute spend).
- Request-based CPU billing (CPU only allocated while handling requests).
- Configure a **GCP Billing Budget Alert** (e.g., email notifications at 50% and 100% of a $2/month budget).
- Destroy superseded Secret Manager versions automatically when updating users so active version count stays at 1 (inside the free tier).

---

## 10. Repository Structure

```text
opds/
├── SPEC.md                     # This specification document
├── README.md                   # Setup, admin usage, and reader connection guide
├── go.mod / go.sum             # Go module definitions
├── cmd/
│   ├── opds-server/            # Cloud Run HTTP server entrypoint
│   └── opds-admin/             # Local admin CLI entrypoint
├── internal/
│   ├── auth/                   # HTTP Basic Auth, Argon2id hashing, rate limiter, verified cache
│   ├── catalog/                # Catalog data model, sorting, search, caching
│   ├── epub/                   # EPUB 2/3 metadata & cover extractor + thumbnail generator
│   ├── opds/                   # OPDS 1.2 Atom XML + OpenSearch feed builders
│   └── storage/                # Storage interface (GCS backend + local filesystem backend for dev/tests)
├── deploy/
│   ├── setup-gcp.sh            # One-time GCP resource setup (bucket, SA, IAM, Secret Manager)
│   └── deploy.sh               # Build & deploy Cloud Run service
└── .gcloudignore / .gitignore
```

---

## 11. Implementation Plan

### Phase 1: Core Data Model, EPUB Parser & Admin CLI
- Define `catalog.json` types and a pluggable `Storage` interface (supporting both **local filesystem** for offline testing and **GCS** for production).
- Implement EPUB 2/3 parser (OPF metadata, series, tags, cover extraction, JPEG thumbnail resizing, SHA-256 deduplication).
- Build `opds-admin` CLI (`add`, `list`, `edit`, `remove`, `rebuild-index`, `user add/remove/list`).
- Write unit tests with synthetic fixture EPUBs (both EPUB 2 and EPUB 3).

### Phase 2: OPDS 1.2 Server & Auth
- Implement OPDS 1.2 Atom XML feed generators (root, all, recent, authors, series, tags, OpenSearch, search) and pagination.
- Implement EPUB & cover streaming with `ETag`, `Range`, and proper `Content-Disposition`.
- Implement HTTP Basic Auth (`argon2id`), short-TTL HMAC verified cache, per-IP failed-auth rate limiter, and security headers.
- Add integration tests verifying XML structure, auth enforcement, rate limiting, and range downloads.

### Phase 3: GCP Provisioning & Cloud Run Deployment
- Create a new standard billed GCP project in `us-east1` (Tier 1 / Always Free eligible).
- Create idempotent setup & deploy scripts (`deploy/setup-gcp.sh` and `deploy/deploy.sh`) covering:
  - Private GCS bucket (UBLA, public access prevention, 7-day soft delete).
  - Least-privilege `opds-server-sa` Service Account + scoped IAM bindings.
  - Secret Manager `opds-users` secret.
  - Cloud Run deployment (`min-instances=0`, `max-instances=2`, `256Mi` RAM, secret mount).
- Deploy to Cloud Run and verify live endpoints.

### Phase 4: `.cloud.run` Domain Mapping, Verification & Documentation
- Map your chosen free `<subdomain>.cloud.run` domain.
- Smoke-test with `curl` and verify adding a sample EPUB via `opds-admin`.
- Write concise `README.md` covering initial setup, adding books, managing friend logins, and connecting popular e-reader apps.

---

## 12. Confirmed Decisions

- **Language**: Go
- **Domain**: Free `<subdomain>.cloud.run` domain
- **Friend Accounts**: Per-friend username/password accounts (`argon2id` hashes in Secret Manager)
- **Browser Web View**: Implemented as a zero-JS server-rendered HTML catalog at `/` (`internal/web`) behind the same HTTP Basic Auth and strict zero-script CSP
- **GCP Project & Region**: New standard billed GCP project in `us-east1` (cost- and availability-optimized Tier 1 region)
