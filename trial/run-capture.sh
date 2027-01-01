#!/usr/bin/env bash
# Runs ubitofu-capture against the trial's controller and a throwaway Forgejo:
# UI edits become pull requests, merge or wait for a person, and are applied.
# ubitofu, ubitofu-capture, tofu, docker, git, curl and jq are on PATH.
#   PROVIDER_BIN  an unreleased provider binary to use as the pinned version
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
W=$(mktemp -d)
# Names and ports of this run alone, so that two runs do not meet and the
# clean-up removes only what this one made.
run=$$-$RANDOM
export COMPOSE_PROJECT_NAME=unifi-trial-$run UNIFI_PORT=$((20000 + RANDOM % 5000))
if [ -f /.dockerenv ]; then
  UNIFI_HOST=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{if .Gateway}}{{println .Gateway}}{{end}}{{end}}' "$(hostname)" 2>/dev/null | head -n 1)
  [ -n "$UNIFI_HOST" ] || UNIFI_HOST=$(ip route show default 2>/dev/null | awk '{print $3; exit}')
fi
export UNIFI_HOST=${UNIFI_HOST:-127.0.0.1}
forge_port=$((UNIFI_PORT + 5000)) forge=
trap '[ -z "$forge" ] || docker rm -fv "$forge" >/dev/null 2>&1 || true; docker compose -f "$root/trial/compose.yaml" down -v >/dev/null 2>&1 || true; rm -rf "$W"' EXIT
trap 'echo "failed at line $LINENO"' ERR
say() { echo; echo "### $*"; }

if [ -n "${PROVIDER_BIN:-}" ]; then
  version=$(jq -r .provider internal/compat/compat.json)
  dir=$W/mirror/registry.terraform.io/oddparts/unifi/$version/$(go env GOOS)_$(go env GOARCH)
  mkdir -p "$dir"
  cp "$PROVIDER_BIN" "$dir/terraform-provider-unifi_v$version"
  printf 'provider_installation {\n  filesystem_mirror { path = "%s" }\n}\n' "$W/mirror" > "$W/tofu.rc"
  export TF_CLI_CONFIG_FILE=$W/tofu.rc
fi
export UNIFI_USERNAME=admin UNIFI_PASSWORD=unifi-containers-seeded
export GIT_AUTHOR_NAME=person GIT_AUTHOR_EMAIL=person@example.test GIT_COMMITTER_NAME=person GIT_COMMITTER_EMAIL=person@example.test

say "Forgejo"
forge=$(docker create --name ubitofu-forge-$run -p "$UNIFI_HOST:$forge_port:3000" -e FORGEJO__security__INSTALL_LOCK=true \
  -e FORGEJO__database__DB_TYPE=sqlite3 -e "FORGEJO__server__ROOT_URL=http://$UNIFI_HOST:$forge_port/" \
  codeberg.org/forgejo/forgejo:17.0.3-rootless)
docker start "$forge" >/dev/null
F=http://$UNIFI_HOST:$forge_port/api/v1
for _ in $(seq 60); do curl -fsS $F/version 2>/dev/null && break; sleep 2; done
for u in owner bot; do docker exec "$forge" forgejo admin user create --username $u --password "$(openssl rand -hex 12)" --email $u@example.test --must-change-password=false >/dev/null; done
tok() { docker exec "$forge" forgejo admin user generate-access-token --username $1 --token-name t --raw --scopes write:repository,write:user | tail -1; }
OWNER=$(tok owner); BOT=$(tok bot)
fj() { local t=$1 me=$2 p=$3; shift 3; curl -fsS -H "Authorization: token $t" -H 'Content-Type: application/json' -X $me "$F$p" "$@"; }
fj $OWNER POST /user/repos -d '{"name":"net","private":true}' | jq -r .full_name
fj $OWNER PUT /repos/owner/net/collaborators/bot -d '{"permission":"write"}'

say "Controller and devices"
cd "$root/trial"; docker compose up -d --wait 2>&1 | tail -2
connected() { docker compose logs devices | grep 'devices connected' >/dev/null; }
for _ in $(seq 120); do connected && break; sleep 5; done
connected || { docker compose ps -a; docker compose logs --tail 40 devices; echo "the devices never connected"; exit 1; }
A=https://$UNIFI_HOST:$UNIFI_PORT/api; J=$W/cookies
curl -sk -c $J -H 'Content-Type: application/json' -d "{\"username\":\"admin\",\"password\":\"$UNIFI_PASSWORD\"}" -o /dev/null $A/login
ui() { local me=$1 p=$2; shift 2; curl -fsSk -b $J -H 'Content-Type: application/json' -X $me "$A/s/default/$p" "$@"; }
ui GET stat/device | jq -r '.data[]|[.model,.name,._id]|@tsv'

say "Baseline in the repository"
cd "$W"; ubitofu init --dir net --url "https://$UNIFI_HOST:$UNIFI_PORT" --username admin --insecure; cd net
tofu init -no-color >/dev/null; ubitofu generate | tail -5; tofu apply -auto-approve -no-color | tail -2
git init -q -b main; git add .; git status --short; git commit -qm 'capture the network'
git remote add origin "http://$UNIFI_HOST:$forge_port/owner/net.git"
person() { git -c "http.extraheader=AUTHORIZATION: basic $(printf 'owner:%s' $OWNER | base64 -w0)" "$@"; }
person push -q origin main
sync() { git reset -q --hard; git clean -fdq; person fetch -q --prune origin; git reset -q --hard origin/main; }
export GITHUB_API_URL=$F GITHUB_REPOSITORY=owner/net GITHUB_EVENT_NAME=schedule
cap() { # mode, flags...
  local mode=$1; shift; : > $W/told
  UBITOFU_TOKEN=$BOT UBITOFU_ENV=$'# comment\nLOOP=1' ubitofu-capture $mode --automerge=true --min-uptime 0 \
    --notify "printf '%s\n%s\n' \"\$UBITOFU_TITLE\" \"\$UBITOFU_MESSAGE\" >> $W/told" "$@" >$W/log 2>&1 && rc=0 || rc=$?
  echo "-- $mode exit $rc"; tail -12 $W/log; [ ! -s $W/told ] || { echo "-- told:"; cat $W/told; }
}
pulls() { fj $OWNER GET "/repos/owner/net/pulls?state=$1" | jq -r '.[]|[.number,.state,.merged,.head.ref,.title]|@tsv'; }
person_merges() { # the forge refuses until it has worked out that the request can merge
  local n; n=$(pulls open | cut -f1)
  for _ in $(seq 10); do fj "$OWNER" POST "/repos/owner/net/pulls/$n/merge" -d '{"Do":"squash","delete_branch_after_merge":true}' && return; sleep 2; done
  return 1
}
want() { if eval "$2"; then echo "PASS $1"; else echo "FAIL $1"; echo "$1" >> $W/missed; pulls all; fi; }
heads() { person ls-remote --heads origin | sed 's/.*refs.heads.//' | sort | tr '\n' ' '; }
main() { person fetch -q origin main; git grep -q "$1" FETCH_HEAD -- '*.tf'; }
AP=$(ui GET stat/device | jq -r '.data[]|select(.type=="uap")|._id'); SW=$(ui GET stat/device | jq -r '.data[]|select(.type=="usw")|._id')
rename() { ui PUT rest/device/$1 -d "{\"name\":\"$2\"}" | jq -c .meta; }

say "1 first capture merges itself and records the versions"
rename $AP Hallway; cap capture
want "first capture merged" 'main Hallway && git show FETCH_HEAD:ubitofu.versions.json | jq -e .controller'
want "nobody was told" '[ ! -s $W/told ]'; sync
say "2 next UI edit merges itself"
rename $AP Landing; cap gate; want "gate refuses before the capture" '[ $rc = 1 ]'; sync
cap capture; want "merged by itself" 'main Landing && [ -z "$(pulls open)" ]'
want "branch is gone" '! heads | grep -q ubitofu/auto'; want "nobody was told" '[ ! -s $W/told ]'; echo "heads: $(heads)"; sync
git log -3 --format='%an | %s'
cap gate; want "gate passes" '[ $rc = 0 ]'
tofu plan -no-color -detailed-exitcode >/dev/null && p=0 || p=$?; want "plan is empty" '[ $p = 0 ]'
tofu apply -auto-approve -no-color | tail -1; cap applied --outcome success; want "applied agrees" '[ $rc = 0 ]'
cap capture; sync; n=$(pulls all | wc -l)
cap capture; want "a quiet run proposes nothing" '[ $rc = 0 ] && [ "$(pulls all | wc -l)" = "$n" ]'; sync
say "3 a network made in the UI, then deleted there"
ui POST rest/networkconf -d '{"name":"Lab","purpose":"corporate","vlan_enabled":true,"vlan":77,"ip_subnet":"192.0.2.1/24","networkgroup":"LAN","enabled":true,"dhcpd_enabled":false}' | jq -c .meta
cap capture; want "new network merged" 'main 192.0.2.1'; sync
tofu init -no-color >/dev/null; tofu apply -auto-approve -no-color | tail -1; git status --short
cap applied --outcome success; want "applied agrees" '[ $rc = 0 ]'; sync
id=$(ui GET rest/networkconf | jq -r '.data[]|select(.name=="Lab")|._id'); ui DELETE rest/networkconf/$id | jq -c .meta
cap capture; want "deletion merged" '! main 192.0.2.1'; pulls open; sync
tofu apply -auto-approve -no-color | tail -1; cap gate; want "gate passes after the deletion" '[ $rc = 0 ]'; cap applied --outcome success; sync
say "4 code and UI change different things"
grep -n 'Landing' *.tf; sed -i 's/"Landing"/"Attic"/' *.tf; git commit -qam 'rename in code'; person push -q origin main
rename $SW Closet; cap capture; want "UI edit merged beside the code edit" 'main Closet && main Attic'; sync
cap gate; want "gate allows the code change" '[ $rc = 0 ]'; sync
tofu apply -auto-approve -no-color | tail -1; cap applied --outcome success; want "applied agrees" '[ $rc = 0 ]'; sync
want "UniFi has the code change" '[ "$(ui GET stat/device | jq -r ".data[]|select(._id==\"$AP\")|.name")" = Attic ]'
say "5 both change the same thing"
sed -i 's/"Attic"/"FromCode"/' *.tf; git commit -qam 'rename again'; person push -q origin main
rename $AP FromUI; cap capture
want "conflict is told" '[ -s $W/told ]'; want "code is untouched" 'main FromCode && ! main FromUI'; sync
cap gate; want "gate refuses the conflict" '[ $rc = 1 ]'; sync
sed -i 's/"FromCode"/"FromUI"/' *.tf; git commit -qam 'keep the UI name'; person push -q origin main
cap capture; pulls open; sync; cap gate; want "gate passes once settled" '[ $rc = 0 ]'; sync
say "6 a failed apply sends captures to a person"
cap applied --outcome failure; want "failure is told" '[ -s $W/told ]'
rename $AP Porch; cap capture; want "goes to review" 'pulls open | grep -q ubitofu/review'; sync
cap applied --outcome success; want "an apply that did not stick is refused" '[ $rc = 1 ]'; sync
person_merges; sync
cap applied --outcome success; want "marker cleared" '[ $rc = 0 ] && ! heads | grep -q apply-failed'; echo "heads: $(heads)"
say "7 a controller that has just restarted"
rename $AP Shed; cap capture --min-uptime 24h; want "goes to review" 'pulls open | grep -q ubitofu/review && ! main Shed'
want "somebody was told" '[ -s $W/told ]'; fj $OWNER GET "/repos/owner/net/pulls?state=open" | jq -r '.[0].body'
one=$(person ls-remote origin refs/heads/ubitofu/review); sync
cap capture --min-uptime 24h; want "same news is not told twice" '[ ! -s $W/told ]'
want "an unchanged proposal is left alone" '[ "$one" = "$(person ls-remote origin refs/heads/ubitofu/review)" ]'; sync
cap capture; want "moves to auto and merges later" 'main Shed && [ -z "$(pulls open)" ]'; sync
say "8 main has a required check and allows only rebase merges"
fj $OWNER PATCH /repos/owner/net -d '{"allow_squash_merge":false,"allow_merge_commits":false}' | jq .allow_rebase
fj $OWNER POST /repos/owner/net/branch_protections -d '{"rule_name":"main","enable_push":true,"enable_status_check":true,"status_check_contexts":["plan"]}' | jq -r .rule_name
rename $AP Barn; cap capture --merge-method rebase
want "waits for the check, telling nobody" 'pulls open | grep -q ubitofu/auto && [ ! -s $W/told ]'
sha=$(person ls-remote origin refs/heads/ubitofu/auto | cut -f1); sync
fj $OWNER POST "/repos/owner/net/statuses/$sha" -d '{"context":"plan","state":"success"}' | jq -r .status
cap capture --merge-method rebase; want "the next run merges it" 'main Barn && [ -z "$(pulls open)" ]'; sync
say "Result"; pulls all
if [ -s $W/missed ]; then echo "Failed:"; cat $W/missed; exit 1; fi; echo "The capture loop works as documented."
