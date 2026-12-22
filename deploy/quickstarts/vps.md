# Quickstart: Single Hardened VPS (Docker Compose + Caddy TLS)

Best for a solo developer or small team who wants the simplest production setup on one Linux VM (e.g., Hetzner, DigitalOcean, EC2) with automatic HTTPS.

## 1. Point DNS & Install Docker
Create an `A` record pointing `aier.example.com` to your VPS public IP, and install Docker + Compose plugin. Open only TCP `22`, `80`, and `443`.

## 2. Clone & Run the Wizard
```sh
git clone https://github.com/uttam282005/aier.git
cd aier
./deploy/init.sh
```

## 3. Create Your GitHub App (optional 1-click)
```sh
aier init-github --url https://aier.example.com --env-file .env
```
Install the App on your target repo(s) and set `AIER_GITHUB_INSTALLATION_ID` in `.env`.

## 4. Isolate Runner Egress & Start
```sh
sudo ./deploy/runner/setup-egress.sh --apply
docker compose --env-file .env -f deploy/docker-compose.yml --profile tls up -d
```

## 5. Onboard & Verify
```sh
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate setup-linear <org-id> <project-id>
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate setup-github <gh-inst-id>
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate map-repo <project-id> <owner/name>
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate allow-actor <linear-actor-uuid>
AIER_URL="https://aier.example.com" ./deploy/check-alerts.sh
```
