#!/usr/bin/env bash
# Bootstrap a dedicated, locked-down Debian/Ubuntu VM for `aier worker`.
# Run on the VM as root (or via sudo) after placing:
#   - /usr/local/bin/aier                  (built linux/amd64 binary)
#   - /etc/aier/worker.env                 (mode 0600, owned by root:aier)
#   - /etc/aier/github-app.pem             (mode 0440, owned by root:aier)
#   - repo checkout (or deploy/runner/)    at $REPO_DIR
#
# Usage:
#   sudo REPO_DIR=/opt/aier bash deploy/gcp/bootstrap-runner-vm.sh
set -euo pipefail

REPO_DIR="${REPO_DIR:-/opt/aier}"
SCRATCH_DIR="${AIER_SCRATCH_DIR:-/var/lib/aier/scratch}"
RUNNER_IMAGE="${AIER_RUNNER_IMAGE:-aier-runner:dev}"

if [[ "$(id -u)" -ne 0 ]]; then
  echo "error: run as root (sudo)" >&2
  exit 1
fi

apt-get update
apt-get install -y --no-install-recommends ca-certificates curl git iptables docker.io

# Use public DNS so runner containers resolve external hosts without reaching
# GCP's link-local DNS/metadata IP (169.254.169.254), which setup-egress drops.
mkdir -p /etc/docker
if [[ ! -f /etc/docker/daemon.json ]]; then
  cat >/etc/docker/daemon.json <<'JSON'
{"dns": ["8.8.8.8", "1.1.1.1"]}
JSON
fi

systemctl enable --now docker
systemctl restart docker

if ! id -u aier >/dev/null 2>&1; then
  useradd --system --home-dir /var/lib/aier --create-home --shell /usr/sbin/nologin aier
fi
usermod -aG docker aier

mkdir -p "$SCRATCH_DIR" /etc/aier
chown -R aier:aier "$SCRATCH_DIR"
chmod 0700 "$SCRATCH_DIR"

# Block RFC1918 and cloud metadata (169.254.169.254) from runner containers.
bash "$REPO_DIR/deploy/runner/setup-egress.sh" --apply

# Build the isolated coding runner image.
docker build -t "$RUNNER_IMAGE" "$REPO_DIR/deploy/runner"

cat >/etc/systemd/system/aier-worker.service <<EOF
[Unit]
Description=aier background worker and isolated runner launcher
After=network-online.target docker.service
Requires=docker.service
Wants=network-online.target

[Service]
Type=simple
User=aier
Group=aier
EnvironmentFile=/etc/aier/worker.env
Environment=AIER_SCRATCH_DIR=$SCRATCH_DIR
Environment=TMPDIR=$SCRATCH_DIR
Environment=AIER_RUNNER_IMAGE=$RUNNER_IMAGE
Environment=AIER_RUNNER_NETWORK=aier-runner-egress
ExecStart=/usr/local/bin/aier worker
Restart=always
RestartSec=5
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=$SCRATCH_DIR /var/lib/aier
ReadOnlyPaths=/etc/aier

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
echo "bootstrap_ok: verify /etc/aier/worker.env and /etc/aier/github-app.pem, then run:"
echo "  sudo systemctl enable --now aier-worker"
echo "  sudo journalctl -u aier-worker -f"
