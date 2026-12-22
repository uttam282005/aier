#!/usr/bin/env bash
# Interactive self-hosting setup wizard for aier.
# Checks prerequisites, generates random secrets, writes .env (mode 0600),
# and prints the exact webhook URLs to configure in Linear and GitHub.
#
# Usage:
#   ./deploy/init.sh
set -euo pipefail

ENV_FILE="${ENV_FILE:-.env}"

check_cmd() {
  local name="$1" req="$2"
  if command -v "$name" >/dev/null 2>&1; then
    echo "  [ok] $name"
  elif [[ "$req" == "required" ]]; then
    echo "  [MISSING] $name (required)" >&2
    exit 1
  else
    echo "  [optional] $name (not found)"
  fi
}

echo "Checking prerequisites..."
check_cmd docker required
check_cmd openssl required
check_cmd go optional
if docker compose version >/dev/null 2>&1; then
  echo "  [ok] docker compose"
else
  echo "  [MISSING] docker compose plugin (required)" >&2
  exit 1
fi

if [[ -f "$ENV_FILE" ]]; then
  read -r -p "$ENV_FILE already exists. Overwrite? [y/N] " confirm
  if [[ ! "$confirm" =~ ^[Yy]$ ]]; then
    echo "Aborted without modifying $ENV_FILE."
    exit 0
  fi
fi

prompt() {
  local var="$1" label="$2" def="${3:-}"
  local val
  if [[ -n "$def" ]]; then
    read -r -p "$label [$def]: " val
    printf -v "$var" '%s' "${val:-$def}"
  else
    read -r -p "$label: " val
    printf -v "$var" '%s' "$val"
  fi
}

prompt_secret() {
  local var="$1" label="$2"
  local val
  read -r -s -p "$label: " val
  echo
  printf -v "$var" '%s' "$val"
}

echo
prompt AIER_DOMAIN "Public domain (e.g. aier.example.com, or localhost)" "localhost"
prompt AIER_GITHUB_REPOSITORY "Default GitHub repository (owner/name)"
prompt AIER_GITHUB_APP_ID "GitHub App ID (leave blank to run 'aier init-github' next)" ""
prompt AIER_GITHUB_INSTALLATION_ID "GitHub App Installation ID (leave blank if installing after manifest)" ""
prompt GITHUB_KEY_HOST_PATH "Path to GitHub App .pem file on host" "$(pwd)/github-app.pem"
prompt AIER_LINEAR_CLIENT_ID "Linear OAuth Client ID (leave blank if using static token)" ""
AIER_LINEAR_CLIENT_SECRET=""
AIER_LINEAR_TOKEN=""
if [[ -n "$AIER_LINEAR_CLIENT_ID" ]]; then
  prompt_secret AIER_LINEAR_CLIENT_SECRET "Linear OAuth Client Secret"
else
  prompt_secret AIER_LINEAR_TOKEN "Linear static OAuth token (actor=app)"
fi
prompt_secret OPENAI_API_KEY "Dedicated OPENAI_API_KEY (recommended, spend-capped)"

POSTGRES_PASSWORD="$(openssl rand -hex 24)"
AIER_LINEAR_WEBHOOK_SECRET="$(openssl rand -hex 32)"
AIER_GITHUB_WEBHOOK_SECRET="$(openssl rand -hex 32)"

umask 077
cat >"$ENV_FILE" <<EOF
POSTGRES_USER=aier
POSTGRES_PASSWORD=$POSTGRES_PASSWORD
POSTGRES_DB=aier
AIER_DATABASE_URL=postgresql://aier:$POSTGRES_PASSWORD@postgres:5432/aier?sslmode=disable

AIER_IMAGE=ghcr.io/uttam282005/aier:latest
AIER_RUNNER_IMAGE=ghcr.io/uttam282005/aier-runner:latest

AIER_DOMAIN=$AIER_DOMAIN
AIER_HTTP_PORT=8080
AIER_LISTEN_ADDR=:8080

AIER_LINEAR_CLIENT_ID=$AIER_LINEAR_CLIENT_ID
AIER_LINEAR_CLIENT_SECRET=$AIER_LINEAR_CLIENT_SECRET
AIER_LINEAR_TOKEN=$AIER_LINEAR_TOKEN
AIER_LINEAR_WEBHOOK_SECRET=$AIER_LINEAR_WEBHOOK_SECRET

AIER_GITHUB_APP_ID=$AIER_GITHUB_APP_ID
AIER_GITHUB_INSTALLATION_ID=$AIER_GITHUB_INSTALLATION_ID
AIER_GITHUB_REPOSITORY=$AIER_GITHUB_REPOSITORY
AIER_GITHUB_WEBHOOK_SECRET=$AIER_GITHUB_WEBHOOK_SECRET
AIER_GITHUB_PRIVATE_KEY_FILE=/run/secrets/github-app.pem
GITHUB_KEY_HOST_PATH=$GITHUB_KEY_HOST_PATH

OPENAI_API_KEY=$OPENAI_API_KEY
AIER_FAST_WORKERS=2
AIER_SLOW_WORKERS=2
AIER_RUNNER_NETWORK=aier-runner-egress
AIER_SCRATCH_DIR=/tmp
AIER_MAX_TICKET_TOKENS=0
EOF
chmod 0600 "$ENV_FILE"

if [[ "$AIER_DOMAIN" == "localhost" ]]; then
  BASE_URL="http://localhost:8080"
else
  BASE_URL="https://$AIER_DOMAIN"
fi

echo
echo "Wrote $ENV_FILE (mode 0600) with freshly generated Postgres & webhook secrets."
echo
echo "Webhook URLs to configure:"
echo "  Linear: $BASE_URL/webhooks/linear"
echo "  GitHub: $BASE_URL/webhooks/github"
echo
echo "Next steps:"
echo "  1. (Optional) Create your GitHub App in 1 click:"
echo "     aier init-github --url $BASE_URL --env-file $ENV_FILE"
echo "  2. Create isolated runner network:"
echo "     sudo ./deploy/runner/setup-egress.sh --apply"
echo "  3. Start the stack (add --profile tls for automatic HTTPS via Caddy):"
echo "     docker compose --env-file $ENV_FILE -f deploy/docker-compose.yml --profile tls up -d"
echo "  4. Register your Linear workspace, GitHub installation, repo mapping, and operator:"
echo "     docker compose --env-file $ENV_FILE -f deploy/docker-compose.yml run --rm migrate setup-linear <org-id> <project-id>"
echo "     docker compose --env-file $ENV_FILE -f deploy/docker-compose.yml run --rm migrate setup-github <gh-inst-id>"
echo "     docker compose --env-file $ENV_FILE -f deploy/docker-compose.yml run --rm migrate map-repo <project-id> $AIER_GITHUB_REPOSITORY"
echo "     docker compose --env-file $ENV_FILE -f deploy/docker-compose.yml run --rm migrate allow-actor <linear-actor-uuid>"
