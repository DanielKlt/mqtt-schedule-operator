#!/usr/bin/env bash
# Creates (or updates) the "ghcr-pull" image pull Secret the operator Deployment uses to
# pull its private image from ghcr.io.
#
# You need a *classic* personal access token with only the "read:packages" scope
# (ghcr.io does not accept fine-grained tokens for pulls):
#   https://github.com/settings/tokens/new?scopes=read:packages&description=ghcr-pull%20server-01
#
# Usage: hack/create-ghcr-pull-secret.sh
#   The token is asked for interactively (not echoed), or read from GHCR_TOKEN.
#   FLUX_KUBECONFIG  kubeconfig of the cluster (default: ~/.kube/microk8s-server-01)
#   GHCR_USER        GitHub user owning the token (default: DanielKlt)
#   NAMESPACE        namespace of the operator    (default: home-system)
#   SECRET_NAME      name of the pull Secret      (default: ghcr-pull)
#   IMAGE            image used to test the token (default: danielklt/mqtt-schedule-operator)
set -euo pipefail

export KUBECONFIG="${FLUX_KUBECONFIG:-$HOME/.kube/microk8s-server-01}"
GHCR_USER="${GHCR_USER:-DanielKlt}"
NAMESPACE="${NAMESPACE:-home-system}"
SECRET_NAME="${SECRET_NAME:-ghcr-pull}"
IMAGE="${IMAGE:-danielklt/mqtt-schedule-operator}"

for cmd in kubectl curl base64; do
  command -v "$cmd" >/dev/null || { echo "error: $cmd not found" >&2; exit 1; }
done
[[ -f "$KUBECONFIG" ]] || { echo "error: kubeconfig $KUBECONFIG not found (set FLUX_KUBECONFIG)" >&2; exit 1; }
kubectl get --request-timeout=10s namespace "$NAMESPACE" >/dev/null

token="${GHCR_TOKEN:-}"
if [[ -z "$token" ]]; then
  read -r -s -p "Classic GitHub token with read:packages for $GHCR_USER: " token
  echo
fi
[[ -n "$token" ]] || { echo "error: no token given" >&2; exit 1; }

# base64 without line wrapping on both macOS and Linux
b64() { printf '%s' "$1" | base64 | tr -d '\n'; }
auth="$(b64 "$GHCR_USER:$token")"

echo "Checking the token can pull $IMAGE from ghcr.io"
# The credentials go to curl via stdin config, so they never show up in the process list.
status="$(printf 'user = "%s:%s"\n' "$GHCR_USER" "$token" |
  curl -sS -o /dev/null -w '%{http_code}' -K - \
    "https://ghcr.io/token?scope=repository:${IMAGE}:pull&service=ghcr.io")"
if [[ "$status" != "200" ]]; then
  echo "error: ghcr.io rejected the token (HTTP $status). Is it a classic token with read:packages?" >&2
  exit 1
fi

echo "Applying Secret $NAMESPACE/$SECRET_NAME ($(kubectl config current-context))"
# dockerconfigjson is built here and piped to kubectl, again keeping the token off argv.
printf '{"auths":{"ghcr.io":{"username":"%s","auth":"%s"}}}' "$GHCR_USER" "$auth" |
  kubectl create secret generic "$SECRET_NAME" \
    --namespace "$NAMESPACE" \
    --type kubernetes.io/dockerconfigjson \
    --from-file=.dockerconfigjson=/dev/stdin \
    --dry-run=client -o yaml |
  kubectl apply -f -

unset token auth

echo "Restarting the operator so it pulls with the new Secret"
kubectl -n "$NAMESPACE" delete pod -l app.kubernetes.io/name=mqtt-schedule-operator --ignore-not-found
echo "Done. Watch it with:"
echo "  kubectl --kubeconfig $KUBECONFIG -n $NAMESPACE get pods -l app.kubernetes.io/name=mqtt-schedule-operator -w"
