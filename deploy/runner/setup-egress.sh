#!/usr/bin/env bash
# Create an isolated Docker bridge network for aier runner containers and
# block RFC1918 + cloud metadata egress via DOCKER-USER iptables rules.
#
# Usage:
#   deploy/runner/setup-egress.sh            # create network and print iptables rules
#   deploy/runner/setup-egress.sh --apply    # also apply iptables rules (requires sudo/root)
set -euo pipefail

NETWORK_NAME="${AIER_RUNNER_NETWORK:-aier-runner-egress}"
SUBNET="${AIER_RUNNER_SUBNET:-172.30.0.0/24}"
APPLY=false
if [[ "${1:-}" == "--apply" ]]; then
  APPLY=true
fi

if ! docker network inspect "$NETWORK_NAME" >/dev/null 2>&1; then
  docker network create \
    --driver bridge \
    --subnet "$SUBNET" \
    --opt com.docker.network.bridge.enable_icc=false \
    "$NETWORK_NAME"
  echo "created docker network: $NETWORK_NAME ($SUBNET, ICC disabled)"
else
  echo "docker network already exists: $NETWORK_NAME"
fi

rules=(
  "DOCKER-USER -s $SUBNET -d 169.254.169.254/32 -j DROP"
  "DOCKER-USER -s $SUBNET -d 10.0.0.0/8 -j DROP"
  "DOCKER-USER -s $SUBNET -d 172.16.0.0/12 -j DROP"
  "DOCKER-USER -s $SUBNET -d 192.168.0.0/16 -j DROP"
)

if [[ "$APPLY" == "true" ]]; then
  for rule in "${rules[@]}"; do
    # shellcheck disable=SC2086
    if ! iptables -C $rule 2>/dev/null; then
      # shellcheck disable=SC2086
      iptables -I $rule
      echo "applied: iptables -I $rule"
    else
      echo "already present: iptables -I $rule"
    fi
  done
else
  echo "Dry run — re-run with --apply (as root/sudo) to enforce:"
  for rule in "${rules[@]}"; do
    echo "  sudo iptables -I $rule"
  done
fi

echo "Set AIER_RUNNER_NETWORK=$NETWORK_NAME for aier worker."
