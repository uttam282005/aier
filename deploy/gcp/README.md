# Split GCP Deployment: Cloud Run Control Plane + Locked-Down Runner VM

This setup separates `aier` into two distinct security zones:

- **Control plane (`aier serve` on Cloud Run + managed PostgreSQL):** Stable HTTPS URL, zero SSH, Secret Manager–mounted credentials, never runs untrusted code.
- **Execution plane (`aier worker` on a dedicated GCE VM):** Zero public inbound ports, no attached GCP service account/IAM role, isolated Docker bridge blocking RFC1918 + `169.254.169.254`, disk-backed scratch dir (`/var/lib/aier/scratch`), dedicated spend-capped `OPENAI_API_KEY`.

## Prerequisites

1. Select or create a **personal** GCP project with **billing enabled** (Cloud Run, Cloud SQL, and Compute Engine all require an active billing account).
2. Authenticate with your personal account explicitly so you never touch a work account:
   ```sh
   export ACCOUNT="uttam282005@gmail.com"
   export PROJECT_ID="<your-billed-project-id>"
   export REGION="asia-south1"
   export ZONE="asia-south1-a"
   ```
3. Enable required APIs:
   ```sh
   gcloud services enable \
     run.googleapis.com \
     artifactregistry.googleapis.com \
     secretmanager.googleapis.com \
     compute.googleapis.com \
     --project="$PROJECT_ID" --account="$ACCOUNT"
   ```

## 1. Managed PostgreSQL & Migrations

Use **Cloud SQL (PostgreSQL 16)** or **Neon** (serverless PostgreSQL with SSL) and store the connection string as `AIER_DATABASE_URL` (`sslmode=require`).

Run migrations once from your machine (never from a public endpoint):

```sh
AIER_DATABASE_URL="$DB_URL" go run ./cmd/aier migrate
AIER_DATABASE_URL="$DB_URL" go run ./cmd/aier setup-linear "<linear-org-id>" "<linear-project-id>"
AIER_DATABASE_URL="$DB_URL" go run ./cmd/aier setup-github "<github-installation-id>"
AIER_DATABASE_URL="$DB_URL" go run ./cmd/aier map-repo "<linear-project-id>" "<owner/name>"
AIER_DATABASE_URL="$DB_URL" go run ./cmd/aier allow-actor "<linear-actor-uuid>"
```

## 2. Build & Push the `aier` Control-Plane Image

```sh
gcloud artifacts repositories create aier \
  --repository-format=docker --location="$REGION" \
  --project="$PROJECT_ID" --account="$ACCOUNT"

IMAGE="$REGION-docker.pkg.dev/$PROJECT_ID/aier/aier:latest"
docker build -t "$IMAGE" .
gcloud auth configure-docker "$REGION-docker.pkg.dev" --account="$ACCOUNT"
docker push "$IMAGE"
```

## 3. Store Secrets in Secret Manager

Store each secret privately (never pass secrets as plain env flags):

- `aier-database-url`
- `aier-linear-client-id`
- `aier-linear-client-secret`
- `aier-linear-webhook-secret`
- `aier-github-webhook-secret`
- `aier-github-app-pem` (the `.pem` file contents)

Grant `roles/secretmanager.secretAccessor` only to the dedicated `aier-serve` runtime service account.

## 4. Deploy `aier serve` to Cloud Run

```sh
gcloud run deploy aier-serve \
  --image="$IMAGE" \
  --region="$REGION" \
  --project="$PROJECT_ID" \
  --account="$ACCOUNT" \
  --service-account="aier-serve@$PROJECT_ID.iam.gserviceaccount.com" \
  --allow-unauthenticated \
  --min-instances=0 \
  --max-instances=2 \
  --set-env-vars="AIER_GITHUB_APP_ID=<app-id>,AIER_GITHUB_INSTALLATION_ID=<inst-id>,AIER_GITHUB_REPOSITORY=<owner/name>,AIER_GITHUB_PRIVATE_KEY_FILE=/secrets/github-app.pem" \
  --set-secrets="AIER_DATABASE_URL=aier-database-url:latest,AIER_LINEAR_CLIENT_ID=aier-linear-client-id:latest,AIER_LINEAR_CLIENT_SECRET=aier-linear-client-secret:latest,AIER_LINEAR_WEBHOOK_SECRET=aier-linear-webhook-secret:latest,AIER_GITHUB_WEBHOOK_SECRET=aier-github-webhook-secret:latest,/secrets/github-app.pem=aier-github-app-pem:latest"
```

Cloud Run injects `PORT=8080`, which `aier serve` automatically binds when `AIER_LISTEN_ADDR` is unset.

## 5. Create the Locked-Down Runner VM (`aier worker`)

Create a dedicated VM with **no service account**, **no IAM scopes**, **no public HTTP/HTTPS firewall tags**, and **OS Login** enabled:

```sh
gcloud compute instances create aier-runner-1 \
  --project="$PROJECT_ID" \
  --account="$ACCOUNT" \
  --zone="$ZONE" \
  --machine-type="e2-standard-2" \
  --boot-disk-size="40GB" \
  --image-family="debian-12" \
  --image-project="debian-cloud" \
  --no-service-account \
  --no-scopes \
  --metadata="enable-oslogin=TRUE"
```

Copy the Linux `aier` binary, `deploy/` directory, `/etc/aier/github-app.pem`, and `/etc/aier/worker.env` (using a dedicated spend-capped `OPENAI_API_KEY`, **not** `~/.codex/auth.json`) onto the VM, then run:

```sh
sudo REPO_DIR=/opt/aier bash /opt/aier/deploy/gcp/bootstrap-runner-vm.sh
sudo systemctl enable --now aier-worker
```

> **Hardening upgrade:** On the runner VM, install **gVisor (`runsc`)** to eliminate shared-kernel container escapes, and place an outbound allowlist proxy in front of `api.openai.com:443`.

## 6. Point Webhooks at Cloud Run

Take the permanent HTTPS URL printed by `gcloud run deploy`:

- **Linear OAuth App webhook:** `https://<cloud-run-url>/webhooks/linear`
- **GitHub App webhook:** `https://<cloud-run-url>/webhooks/github`

Verify end-to-end health:

```sh
AIER_URL="https://<cloud-run-url>" deploy/check-alerts.sh
```
