# Quickstart: Private Host with Named Cloudflare Tunnel (No Open Ports)

Best for home labs, office machines, or private VPCs where you don't want inbound ports `80`/`443` exposed.

## 1. Create a Named Tunnel
```sh
cloudflared tunnel login
cloudflared tunnel create aier
cloudflared tunnel route dns aier aier.example.com
```
Create `~/.cloudflared/config.yml`:
```yaml
tunnel: <tunnel-id>
credentials-file: /root/.cloudflared/<tunnel-id>.json
ingress:
  - hostname: aier.example.com
    service: http://127.0.0.1:8080
  - service: http_status:404
```

## 2. Configure & Start `aier` (without Caddy `--profile tls`)
```sh
./deploy/init.sh
sudo ./deploy/runner/setup-egress.sh --apply
docker compose --env-file .env -f deploy/docker-compose.yml up -d
cloudflared tunnel run aier
```

## 3. Configure Webhooks
- **Linear:** `https://aier.example.com/webhooks/linear`
- **GitHub:** `https://aier.example.com/webhooks/github`

Verify with `AIER_URL="https://aier.example.com" ./deploy/check-alerts.sh`.
