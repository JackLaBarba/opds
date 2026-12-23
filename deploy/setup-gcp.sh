#!/usr/bin/env bash
set -euo pipefail

# One-time idempotent GCP setup for the OPDS ebook server.
# Usage:
#   PROJECT_ID="your-project-id" REGION="us-east1" ./deploy/setup-gcp.sh

: "${PROJECT_ID:?Set PROJECT_ID to your billed GCP project ID}"
REGION="${REGION:-us-east1}"
BUCKET_NAME="${BUCKET_NAME:-${PROJECT_ID}-opds-library}"
SA_NAME="${SA_NAME:-opds-server-sa}"
SA_EMAIL="${SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"
SECRET_NAME="${SECRET_NAME:-opds-users}"

BILLING_PROJECT_ARGS=()
if [[ -n "${CLOUDSDK_AUTH_ACCESS_TOKEN:-}${CLOUDSDK_AUTH_ACCESS_TOKEN_FILE:-}" ]]; then
  BILLING_PROJECT_ARGS=(--billing-project="${PROJECT_ID}")
fi

echo "==> Enabling required APIs on ${PROJECT_ID}..."
CLOUDSDK_CORE_INTERACTIVE_UX_STYLE=OFF gcloud services enable \
  run.googleapis.com \
  storage.googleapis.com \
  secretmanager.googleapis.com \
  iam.googleapis.com \
  --project="${PROJECT_ID}" \
  --quiet

echo "==> Creating private GCS bucket gs://${BUCKET_NAME} in ${REGION}..."
if ! gcloud storage buckets describe "gs://${BUCKET_NAME}" --project="${PROJECT_ID}" ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} --quiet >/dev/null 2>&1; then
  CLOUDSDK_CORE_INTERACTIVE_UX_STYLE=OFF gcloud storage buckets create "gs://${BUCKET_NAME}" \
    --project="${PROJECT_ID}" \
    ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
    --location="${REGION}" \
    --default-storage-class=STANDARD \
    --uniform-bucket-level-access \
    --public-access-prevention \
    --soft-delete-duration=7d \
    --quiet
else
  echo "    Bucket gs://${BUCKET_NAME} already exists; verifying security settings..."
  gcloud storage buckets update "gs://${BUCKET_NAME}" \
    --project="${PROJECT_ID}" \
    ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
    --uniform-bucket-level-access \
    --public-access-prevention \
    --quiet
fi

echo "==> Creating least-privilege runtime service account ${SA_EMAIL}..."
if ! gcloud iam service-accounts describe "${SA_EMAIL}" --project="${PROJECT_ID}" ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} --quiet >/dev/null 2>&1; then
  CLOUDSDK_CORE_INTERACTIVE_UX_STYLE=OFF gcloud iam service-accounts create "${SA_NAME}" \
    --project="${PROJECT_ID}" \
    ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
    --display-name="OPDS Server Runtime Service Account" \
    --description="Read-only runtime identity for the OPDS Cloud Run service" \
    --quiet
else
  echo "    Service account ${SA_EMAIL} already exists."
fi

echo "==> Granting read-only GCS bucket access (roles/storage.objectViewer)..."
gcloud storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}" \
  --project="${PROJECT_ID}" \
  ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
  --member="serviceAccount:${SA_EMAIL}" \
  --role="roles/storage.objectViewer" \
  --quiet >/dev/null

echo "==> Creating Secret Manager secret ${SECRET_NAME}..."
if ! gcloud secrets describe "${SECRET_NAME}" --project="${PROJECT_ID}" ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} --quiet >/dev/null 2>&1; then
  printf '{"version":1,"users":{}}\n' | gcloud secrets create "${SECRET_NAME}" \
    --project="${PROJECT_ID}" \
    ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
    --replication-policy=automatic \
    --data-file=- \
    --quiet
else
  echo "    Secret ${SECRET_NAME} already exists."
fi

echo "==> Granting Secret Manager read access (roles/secretmanager.secretAccessor)..."
gcloud secrets add-iam-policy-binding "${SECRET_NAME}" \
  --project="${PROJECT_ID}" \
  ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
  --member="serviceAccount:${SA_EMAIL}" \
  --role="roles/secretmanager.secretAccessor" \
  --quiet >/dev/null

echo ""
echo "Setup complete!"
echo "  Project:         ${PROJECT_ID}"
echo "  Region:          ${REGION}"
echo "  GCS Bucket:      gs://${BUCKET_NAME}"
echo "  Runtime SA:      ${SA_EMAIL}"
echo "  Users Secret:    ${SECRET_NAME}"
echo ""
echo "Next steps:"
echo "  1. Add a friend login:  go run ./cmd/opds-admin --project ${PROJECT_ID} user add <username>"
echo "  2. Deploy Cloud Run:    PROJECT_ID=${PROJECT_ID} REGION=${REGION} ./deploy/deploy.sh"
