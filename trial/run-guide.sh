#!/usr/bin/env bash
# Runs every "sh" block of docs/trial.md as written, in one shell, and checks
# the result before the clean-up. ubitofu, tofu, docker and git are on PATH.
#   PROVIDER_BIN  an unreleased provider binary to use as the pinned version
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
# Names and ports of this run alone, so that two runs do not meet and the
# clean-up removes only what this one made.
export COMPOSE_PROJECT_NAME=unifi-trial-$$-$RANDOM UNIFI_PORT=$((20000 + RANDOM % 5000))
# Inside a job container sharing the host Docker daemon, published ports live on
# the host gateway rather than this container's loopback.
if [ -f /.dockerenv ]; then
  UNIFI_HOST=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{if .Gateway}}{{println .Gateway}}{{end}}{{end}}' "$(hostname)" 2>/dev/null | head -n 1)
  [ -n "$UNIFI_HOST" ] || UNIFI_HOST=$(ip route show default 2>/dev/null | awk '{print $3; exit}')
fi
export UNIFI_HOST=${UNIFI_HOST:-127.0.0.1}
trap 'docker compose -f trial/compose.yaml down -v >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

if [ -n "${PROVIDER_BIN:-}" ]; then
  version=$(awk '$1 == "oddparts.dev/terraform-provider-unifi" { sub(/^v/, "", $2); print $2; exit }' go.mod)
  dir=$work/mirror/registry.terraform.io/oddparts/unifi/$version/$(go env GOOS)_$(go env GOARCH)
  mkdir -p "$dir"
  cp "$PROVIDER_BIN" "$dir/terraform-provider-unifi_v$version"
  cat > "$work/tofu.rc" <<EOF
provider_installation {
  filesystem_mirror { path = "$work/mirror" }
}
EOF
  export TF_CLI_CONFIG_FILE=$work/tofu.rc
fi

blocks() { awk -v part="$1" '/^## 4/ {last=1} /^```/ {on = ($0 == "```sh"); next} on && (part == "clean") == last+0' docs/trial.md; }

{
  echo 'set -eux'
  blocks steps
  cat <<'EOF'
grep -q '= "Hallway"' reconciled_new.tf
tofu plan -detailed-exitcode
EOF
  blocks clean
} | sed -e "s/localhost:8443/$UNIFI_HOST:$UNIFI_PORT/g" -e '/^tofu plan -out=import.tfplan$/a tofu show -no-color import.tfplan | grep -qx "Plan: 7 to import, 0 to add, 3 to change, 0 to destroy."' > "$work/guide.sh"
grep -q '^tofu show ' "$work/guide.sh" # the guide still has the plan that is checked
# The reader answers "yes"; nobody is here to.
export TF_CLI_ARGS_apply=-auto-approve
export GIT_AUTHOR_NAME=person GIT_AUTHOR_EMAIL=person@example.test GIT_COMMITTER_NAME=person GIT_COMMITTER_EMAIL=person@example.test
bash "$work/guide.sh"
echo "The trial works as documented."
