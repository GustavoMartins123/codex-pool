#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

compose_args=()
services=(codex-pool)
case ${1:-} in
  '') [[ $# -eq 0 ]] || { printf 'Unexpected empty argument.\n' >&2; exit 1; } ;;
  --monitoring)
    [[ $# -eq 1 ]] || { printf 'Usage: scripts/deploy.sh [--monitoring]\n' >&2; exit 1; }
    compose_args=(-f docker-compose.yml -f compose.monitoring.yml)
    services+=(prometheus grafana)
    ;;
  *) printf 'Usage: scripts/deploy.sh [--monitoring]\n' >&2; exit 1 ;;
esac

docker compose "${compose_args[@]}" build codex-pool
docker compose "${compose_args[@]}" up -d --wait --wait-timeout 90 "${services[@]}"

pool_domain="${POOL_DOMAIN:-}"
if [[ -z "$pool_domain" && -f .env ]]; then
  pool_domain="$(awk -F= '/^[[:space:]]*POOL_DOMAIN=/{sub(/^[[:space:]]*POOL_DOMAIN=/, ""); gsub(/^[[:space:]"'\'']+|[[:space:]"'\'']+$/, ""); print; exit}' .env)"
fi

if [[ "$pool_domain" =~ ^[A-Za-z0-9.-]+$ ]] && command -v curl >/dev/null 2>&1; then
  # Wait until the local edge proxy (e.g. Traefik on :443) routes /healthz to
  # the recreated container before returning to callers.
  for _ in $(seq 1 20); do
    if curl -fsS --max-time 2 --resolve "${pool_domain}:443:127.0.0.1" "https://${pool_domain}/healthz" >/dev/null 2>&1; then
      exit 0
    fi
    sleep 0.5
  done
  printf 'Warning: codex-pool is healthy, but https://%s/healthz via 127.0.0.1:443 did not respond within 10s.\n' "$pool_domain" >&2
fi
