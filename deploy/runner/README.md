# Runner Isolation Guide (`aier-runner:dev`)

Coding and review attempts run inside disposable Docker containers built from `deploy/runner/Dockerfile`. The worker passes only:

- the git checkout mounted at `/work`
- a per-attempt temp directory mounted at `/agent` (containing `.codex/auth.json` with mode `0600`)
- environment variables `HOME=/agent` and `CODEX_HOME=/agent/.codex`

No PostgreSQL URL, Linear token, webhook secret, or GitHub App private key is ever passed to the runner container.

## Build

```sh
docker build -t aier-runner:dev deploy/runner
```

## Model Credentials: Use `OPENAI_API_KEY`, Not `~/.codex/auth.json`

Do **not** copy a personal ChatGPT OAuth `~/.codex/auth.json` into the pilot worker or runner containers.

**Why:** ChatGPT OAuth sessions use rotating refresh tokens. Copying the same `auth.json` into ephemeral or concurrent containers creates a refresh-token rotation race: once one container refreshes the token, the previous refresh token is invalidated for both the host and any overlapping attempt, causing sudden authentication failures mid-run and tying pilot traffic to a personal account.

**Instead:** Provision a dedicated, scoped `OPENAI_API_KEY` for the pilot environment:

- Write a minimal API-key auth file pointed to by `AIER_CODEX_AUTH_FILE` (for the current `internal/runner/codex.go` contract, which copies `AIER_CODEX_AUTH_FILE` to `/agent/.codex/auth.json`):
  ```json
  {"OPENAI_API_KEY": "sk-..."}
  ```
- Keep it owned by the worker user with mode `0600`, mount it read-only into the worker, and rotate it on a schedule or immediately if exposed.

## Restrict Network Egress

Runner containers run `codex exec --dangerously-bypass-approvals-and-sandbox` because the container itself is the sandbox. Restrict outbound traffic from attempt containers at the host firewall or egress proxy:

1. **Never attach runner containers to the compose `backend` network** so they cannot reach `postgres`, `serve`, or internal services.
2. **Allow only required outbound egress:**
   - DNS (UDP/TCP 53) to the configured resolver
   - HTTPS (TCP 443) to the OpenAI model API (`api.openai.com`) — preferably via an explicit egress proxy with domain allowlisting
3. **Block everything else:**
   - RFC1918 / loopback / link-local ranges (especially cloud metadata `169.254.169.254/32`)
   - Direct access to GitHub (`api.github.com`, `github.com`) and Linear (`api.linear.app`) — all repo and ticket writes stay in the control plane

Example `iptables` pattern for Docker's `DOCKER-USER` chain (adapt `<runner-subnet>` and proxy IP for your host):

```sh
# Block RFC1918 and cloud metadata from runner containers
sudo iptables -I DOCKER-USER -s <runner-subnet> -d 169.254.169.254/32 -j DROP
sudo iptables -I DOCKER-USER -s <runner-subnet> -d 10.0.0.0/8 -j DROP
sudo iptables -I DOCKER-USER -s <runner-subnet> -d 172.16.0.0/12 -j DROP
sudo iptables -I DOCKER-USER -s <runner-subnet> -d 192.168.0.0/16 -j DROP
```

## Verify Zero Integration Secrets Enter the Container

Check the image environment defaults:

```sh
docker run --rm --entrypoint env aier-runner:dev | sort
```

Confirm none of `AIER_DATABASE_URL`, `AIER_LINEAR_*`, `AIER_GITHUB_*`, or `POSTGRES_*` appear.

While an attempt is running (named `aier-attempt-*`), verify its live mounts and environment:

```sh
cid=$(docker ps -q --filter name=aier-attempt- | head -n1)
docker inspect --format '{{json .Config.Env}}' "$cid" | jq .
docker inspect --format '{{json .Mounts}}' "$cid" | jq .
```

Expected result:
- `Config.Env` contains only `HOME=/agent`, `CODEX_HOME=/agent/.codex`, and image defaults (`PATH`, etc.) — no `AIER_*` or token variables.
- `Mounts` contains only `/work` (repo checkout) and `/agent` (per-attempt scratch dir) — no `.pem` keys, no Docker socket, no host home directory.
