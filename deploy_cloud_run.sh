#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

MCP_ENV_FILE="${MCP_ENV_FILE:-$ROOT_DIR/.env}"
ADK_ENV_FILE="${ADK_ENV_FILE:-$ROOT_DIR/adk_agent/.env}"
ADK_ENV_YAML_FILE="${ADK_ENV_YAML_FILE:-$ROOT_DIR/adk_agent/env.yaml}"

CLOUD_RUN_REGION="${CLOUD_RUN_REGION:-us-central1}"
MCP_SERVICE_NAME="${MCP_SERVICE_NAME:-pathfinder-mcp}"
ADK_SERVICE_NAME="${ADK_SERVICE_NAME:-pathfinder-adk}"

MCP_SA_NAME="${MCP_SA_NAME:-pathfinder-mcp-sa}"
ADK_SA_NAME="${ADK_SA_NAME:-pathfinder-adk-sa}"

require_file() {
  if [[ ! -f "$1" ]]; then
    echo "Missing file: $1" >&2
    exit 1
  fi
}

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Missing command: $1" >&2
    exit 1
  fi
}

require_cmd gcloud
require_cmd python3

require_file "$MCP_ENV_FILE"
require_file "$ADK_ENV_YAML_FILE"

PROJECT_ID="$(python3 - <<'PY' "$MCP_ENV_FILE"
import os, sys, re
path = sys.argv[1]
pat = re.compile(r'^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)\s*$')
env = {}
for line in open(path, 'r', encoding='utf-8'):
  line = line.strip()
  if not line or line.startswith('#'):
    continue
  m = pat.match(line)
  if not m:
    continue
  k, v = m.group(1), m.group(2)
  if len(v) >= 2 and ((v[0] == v[-1] == '"') or (v[0] == v[-1] == "'")):
    v = v[1:-1]
  env[k] = v
print(env.get("PROJECT_ID",""))
PY
)"

if [[ -z "$PROJECT_ID" ]]; then
  echo "PROJECT_ID is missing in $MCP_ENV_FILE" >&2
  exit 1
fi

gcloud config set project "$PROJECT_ID" >/dev/null

tmp_dir="$(mktemp -d)"
cleanup() { rm -rf "$tmp_dir"; }
trap cleanup EXIT

env_to_yaml() {
  python3 - <<'PY' "$1" "$2"
import sys, re
src, dst = sys.argv[1], sys.argv[2]
pat = re.compile(r'^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)\s*$')
reserved = {
  "PORT",
  "K_SERVICE",
  "K_REVISION",
  "K_CONFIGURATION",
  "GOOGLE_CLOUD_PROJECT",
}
def yq(s: str) -> str:
  s = s.replace("'", "''")
  return "'" + s + "'"
env = {}
for line in open(src, 'r', encoding='utf-8'):
  line = line.strip()
  if not line or line.startswith('#'):
    continue
  m = pat.match(line)
  if not m:
    continue
  k, v = m.group(1), m.group(2)
  if k in reserved:
    continue
  if len(v) >= 2 and ((v[0] == v[-1] == '"') or (v[0] == v[-1] == "'")):
    v = v[1:-1]
  env[k] = v
with open(dst, 'w', encoding='utf-8') as f:
  for k in sorted(env.keys()):
    f.write(f"{k}: {yq(env[k])}\n")
PY
}

mcp_env_yaml="$tmp_dir/mcp.env.yaml"
adk_env_yaml="$tmp_dir/adk.env.yaml"

env_to_yaml "$MCP_ENV_FILE" "$mcp_env_yaml"
cp "$ADK_ENV_YAML_FILE" "$adk_env_yaml"

echo "Enabling required APIs..."
gcloud services enable \
  run.googleapis.com \
  artifactregistry.googleapis.com \
  iam.googleapis.com \
  discoveryengine.googleapis.com \
  speech.googleapis.com \
  storage.googleapis.com >/dev/null

echo "Creating service accounts (if needed)..."
gcloud iam service-accounts create "$MCP_SA_NAME" \
  --project "$PROJECT_ID" \
  --display-name "Pathfinder MCP Server" >/dev/null 2>&1 || true
gcloud iam service-accounts create "$ADK_SA_NAME" \
  --project "$PROJECT_ID" \
  --display-name "Pathfinder ADK Web" >/dev/null 2>&1 || true

MCP_SA_EMAIL="${MCP_SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"
ADK_SA_EMAIL="${ADK_SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"

echo "Granting IAM roles to MCP service account..."
gcloud projects add-iam-policy-binding "$PROJECT_ID" \
  --member "serviceAccount:${MCP_SA_EMAIL}" \
  --role "roles/discoveryengine.user" >/dev/null
gcloud projects add-iam-policy-binding "$PROJECT_ID" \
  --member "serviceAccount:${MCP_SA_EMAIL}" \
  --role "roles/speech.client" >/dev/null

for bucket in clients-pathfinder-ai products-pathfinder-ai pathfinder-docs; do
  gcloud storage buckets add-iam-policy-binding "gs://${bucket}" \
    --member "serviceAccount:${MCP_SA_EMAIL}" \
    --role "roles/storage.objectAdmin" >/dev/null 2>&1 || true
done

echo "Deploying MCP server to Cloud Run..."
gcloud run deploy "$MCP_SERVICE_NAME" \
  --source "$ROOT_DIR" \
  --region "$CLOUD_RUN_REGION" \
  --allow-unauthenticated \
  --service-account "$MCP_SA_EMAIL" \
  --env-vars-file "$mcp_env_yaml" >/dev/null

MCP_BASE_URL="$(gcloud run services describe "$MCP_SERVICE_NAME" --region "$CLOUD_RUN_REGION" --format='value(status.url)')"
MCP_URL="${MCP_BASE_URL%/}/mcp"

echo "Preparing ADK env vars (injecting MCP_URL into $ADK_ENV_YAML_FILE)..."
python3 - <<'PY' "$ADK_ENV_YAML_FILE" "$MCP_URL"
import sys
path, mcp_url = sys.argv[1], sys.argv[2]
lines = open(path, 'r', encoding='utf-8').read().splitlines()
lines = [l for l in lines if not l.startswith("MCP_URL:")]
lines.append("MCP_URL: '" + mcp_url.replace("'", "''") + "'")
open(path, 'w', encoding='utf-8').write("\n".join(lines) + "\n")
PY

cp "$ADK_ENV_YAML_FILE" "$adk_env_yaml"

if ! grep -q '^GOOGLE_API_KEY:' "$adk_env_yaml"; then
  echo "GOOGLE_API_KEY is missing in $ADK_ENV_YAML_FILE" >&2
  exit 1
fi

echo "Deploying ADK Web UI to Cloud Run..."
gcloud run deploy "$ADK_SERVICE_NAME" \
  --source "$ROOT_DIR/adk_agent" \
  --region "$CLOUD_RUN_REGION" \
  --allow-unauthenticated \
  --service-account "$ADK_SA_EMAIL" \
  --env-vars-file "$adk_env_yaml" >/dev/null

ADK_URL="$(gcloud run services describe "$ADK_SERVICE_NAME" --region "$CLOUD_RUN_REGION" --format='value(status.url)')"

echo ""
echo "Deployed:"
echo "- MCP URL: ${MCP_URL}"
echo "- Recorder: ${MCP_BASE_URL%/}/recorder"
echo "- ADK Web:  ${ADK_URL}"
