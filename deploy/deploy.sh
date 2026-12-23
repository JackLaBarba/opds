#!/usr/bin/env bash
set -euo pipefail

# Build static Linux x86_64 binary into a clean staging directory and deploy
# opds-server to Cloud Run (--no-build), ensuring only ./server and Procfile
# are uploaded.
# Usage:
#   PROJECT_ID="your-project-id" REGION="us-east1" ./deploy/deploy.sh

: "${PROJECT_ID:?Set PROJECT_ID to your GCP project ID}"
REGION="${REGION:-us-east1}"
SERVICE_NAME="${SERVICE_NAME:-opds-server}"
BUCKET_NAME="${BUCKET_NAME:-${PROJECT_ID}-opds-library}"
SA_NAME="${SA_NAME:-opds-server-sa}"
SA_EMAIL="${SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"
SECRET_NAME="${SECRET_NAME:-opds-users}"
OPDS_TITLE="${OPDS_TITLE:-OPDS Library}"

BILLING_PROJECT_ARGS=()
if [[ -n "${CLOUDSDK_AUTH_ACCESS_TOKEN:-}${CLOUDSDK_AUTH_ACCESS_TOKEN_FILE:-}" ]]; then
  BILLING_PROJECT_ARGS=(--billing-project="${PROJECT_ID}")
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

STAGE_DIR="$(mktemp -d)"
trap 'rm -rf "${STAGE_DIR}"' EXIT

echo "==> Compiling static Linux amd64 binary into clean staging dir..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "${STAGE_DIR}/server" ./cmd/opds-server
cp "${REPO_ROOT}/Procfile" "${STAGE_DIR}/Procfile"

echo "==> Deploying ${SERVICE_NAME} to Cloud Run (${PROJECT_ID} / ${REGION})..."
CLOUDSDK_CORE_INTERACTIVE_UX_STYLE=OFF gcloud alpha run deploy "${SERVICE_NAME}" \
  --project="${PROJECT_ID}" \
  ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
  --source "${STAGE_DIR}" \
  --no-build \
  --base-image=osonly24 \
  --run-upload \
  --region="${REGION}" \
  --allow-unauthenticated \
  --service-account="${SA_EMAIL}" \
  --memory=256Mi \
  --cpu=1 \
  --concurrency=20 \
  --min-instances=0 \
  --max-instances=2 \
  --set-env-vars="^|^OPDS_BUCKET=${BUCKET_NAME}|OPDS_USERS_FILE=/secrets/users.json|OPDS_TITLE=${OPDS_TITLE}" \
  --set-secrets="/secrets/users.json=${SECRET_NAME}:latest" \
  --labels=managed-by=antigravity \
  --quiet

SERVICE_URL=$(gcloud run services describe "${SERVICE_NAME}" \
  --project="${PROJECT_ID}" \
  ${BILLING_PROJECT_ARGS[@]+"${BILLING_PROJECT_ARGS[@]}"} \
  --region="${REGION}" \
  --format="value(status.url)" \
  --quiet)

echo ""
echo "Deployed successfully!"
echo "  Service URL: ${SERVICE_URL}"
echo "  OPDS Feed:   ${SERVICE_URL}/opds"
