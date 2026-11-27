#!/usr/bin/env bash
# Copies the GitHub App credentials Flux uses (flux-system/flux-system Secret) into this
# repository's Actions settings, so the release workflow can push to the GitOps repo:
#   - variable GITOPS_APP_ID
#   - secret   GITOPS_APP_PRIVATE_KEY (Actions and Dependabot; the latter for auto-merging
#              Dependabot PRs, since Dependabot-triggered workflows only see Dependabot secrets)
#
# The app needs "Contents: read & write" on the GitOps repo; Flux alone only needs read.
# For Dependabot auto-merge it must also be installed on this repo with
# "Contents", "Pull requests" and "Workflows: read & write".
#
# Usage: hack/set-gitops-credentials.sh [owner/repo]
#   FLUX_KUBECONFIG kubeconfig of the cluster running Flux (default: ~/.kube/microk8s-server-01)
#                   A KUBECONFIG already set in your shell is deliberately ignored.
#   FLUX_NAMESPACE  namespace of the Flux secret            (default: flux-system)
#   FLUX_SECRET     name of the Flux secret                 (default: flux-system)
set -euo pipefail

REPO="${1:-DanielKlt/mqtt-schedule-operator}"
export KUBECONFIG="${FLUX_KUBECONFIG:-$HOME/.kube/microk8s-server-01}"
[[ -f "$KUBECONFIG" ]] || { echo "error: kubeconfig $KUBECONFIG not found (set FLUX_KUBECONFIG)" >&2; exit 1; }
kubectl get --request-timeout=10s -n "${FLUX_NAMESPACE:-flux-system}" secret "${FLUX_SECRET:-flux-system}" >/dev/null || {
  echo "error: cannot read the Flux secret with $KUBECONFIG" >&2; exit 1; }
NS="${FLUX_NAMESPACE:-flux-system}"
SECRET="${FLUX_SECRET:-flux-system}"

for cmd in kubectl gh base64; do
  command -v "$cmd" >/dev/null || { echo "error: $cmd not found" >&2; exit 1; }
done
# --active: other (inactive) gh accounts with expired tokens must not fail the check
gh auth status --active >/dev/null 2>&1 || { echo "error: run 'gh auth login' first" >&2; exit 1; }
echo "Using GitHub account $(gh api user -q .login)"

# Read one key of the Flux secret, decoded. Values only travel through pipes, never argv or the terminal.
secret_value() {
  local v
  v="$(kubectl -n "$NS" get secret "$SECRET" -o "jsonpath={.data.$1}")"
  [[ -n "$v" ]] || { echo "error: key $1 not found in secret $NS/$SECRET" >&2; exit 1; }
  printf '%s' "$v" | base64 -d
}

echo "Reading GitHub App credentials from $NS/$SECRET ($(kubectl config current-context))"
app_id="$(secret_value githubAppID)"
[[ "$app_id" =~ ^[0-9]+$ ]] || { echo "error: githubAppID is not numeric" >&2; exit 1; }

echo "Setting variable GITOPS_APP_ID on $REPO"
gh variable set GITOPS_APP_ID --repo "$REPO" --body "$app_id"

echo "Setting secret GITOPS_APP_PRIVATE_KEY on $REPO"
secret_value githubAppPrivateKey | gh secret set GITOPS_APP_PRIVATE_KEY --repo "$REPO"
secret_value githubAppPrivateKey | gh secret set GITOPS_APP_PRIVATE_KEY --repo "$REPO" --app dependabot

echo "Done. Current settings:"
gh variable list --repo "$REPO"
gh secret list --repo "$REPO"
gh secret list --repo "$REPO" --app dependabot
echo
echo "Make sure the app (ID $app_id) has 'Contents: read & write' on the GitOps repo:"
echo "  https://github.com/settings/apps -> your app -> Permissions & events"
echo "For Dependabot auto-merge, also install it on $REPO with 'Contents', 'Pull requests' and 'Workflows: read & write'."
