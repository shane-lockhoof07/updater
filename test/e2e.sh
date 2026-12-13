#!/usr/bin/env bash
#
# Real updates on a throwaway k3s in Docker, with a local registry and a
# stand-in for GitHub's API: a good release, two kinds of bad ones, and an
# updater that is killed in the middle. Needs Docker only; takes ~6 minutes.
#
#   test/e2e.sh          removes everything it made when it ends
#   KEEP=1 test/e2e.sh   leaves it for a look
set -euo pipefail
export MSYS_NO_PATHCONV=1 # Git Bash on Windows
cd "$(dirname "$0")/.."

K3S=${K3S:-rancher/k3s:v1.34.1-k3s1}
P=updater-e2e
REG=127.0.0.1:5055

cleanup() {
    docker rm -fv $P-k3s $P-registry $P-github >/dev/null 2>&1 || true
    docker network rm $P >/dev/null 2>&1 || true
}
on_exit() {
    local rc=$?
    [[ $rc -eq 0 ]] || { echo "FAILED"; k -n app-updater logs deploy/app-updater --tail=40; k -n demo get pods; } || true
    [[ -n "${KEEP:-}" ]] || cleanup
    exit $rc
}
k() { docker exec -i $P-k3s kubectl "$@"; }
say() { printf '\n== %s\n' "$*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
is() { [[ "$2" == "$3" ]] || fail "$1: got '$2', want '$3'"; echo "ok: $1"; }
field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | head -1; }

cleanup
trap on_exit EXIT

say "network, registry, GitHub stand-in, k3s"
docker network create $P >/dev/null
docker run -d --name $P-registry --network $P --network-alias registry -p $REG:5000 registry:2 >/dev/null
docker run -d --name $P-github --network $P busybox:1.37 sh -c 'mkdir -p /w/repos/me/demo/releases/assets; echo "[]" > /w/repos/me/demo/releases/index.html; httpd -f -p 80 -h /w' >/dev/null
docker create --name $P-k3s --privileged --network $P "$K3S" server \
    --disable traefik --disable metrics-server --disable servicelb >/dev/null
tmp="$(mktemp -d)"
mkdir -p "$tmp/etc/rancher/k3s"
printf 'mirrors:\n  "registry:5000":\n    endpoint: ["http://registry:5000"]\n' > "$tmp/etc/rancher/k3s/registries.yaml"
tar -C "$tmp" -cf - etc | docker cp - $P-k3s:/
docker start $P-k3s >/dev/null
for _ in $(seq 90); do k get sa default >/dev/null 2>&1 && break; sleep 2; done
k wait --for=condition=Ready node --all --timeout=120s

say "images"
docker build -q -t $REG/app-updater:e2e --build-arg VERSION=e2e . >/dev/null
docker push -q $REG/app-updater:e2e >/dev/null
# image VERSION COMMAND
image() {
    printf 'FROM busybox:1.37\nRUN mkdir /w && echo %s | tee /version > /w/version\nCMD %s\n' "$1" "$2" |
        docker build -q -t $REG/demo:$1 - >/dev/null
    docker push -q $REG/demo:$1 >/dev/null
}
good='httpd -f -p 8080 -h /w'
image v1.0.0 "$good"
image v1.1.0 "$good"
image v1.2.0 'echo planted bad release; exit 1'
image v1.3.0 "httpd -p 8080 -h /w; sleep 12; exit 1"
image v1.4.0 "$good"
image v1.5.0 'echo planted bad release; exit 1'
image v1.6.0 "$good"
digest() { docker image inspect --format '{{index .RepoDigests 0}}' $REG/demo:$1 | cut -d@ -f2; }

releases=""
# publish VERSION MANUAL: GitHub now has this release
publish() {
    local id; id="$(tr -dc 0-9 <<<"$1")"
    releases="{\"tag_name\":\"$1\",\"html_url\":\"https://example.com/$1\",\"assets\":[{\"id\":$id,\"name\":\"update.json\"}]}${releases:+,$releases}"
    echo "[$releases]" | docker exec -i $P-github sh -c 'cat > /w/repos/me/demo/releases/index.html'
    echo "{\"version\":\"$1\",\"previous\":\"\",\"images\":{\"demo\":\"registry:5000/demo@$(digest $1)\"},\"manual_steps\":$2,\"schema_change\":false}" |
        docker exec -i $P-github sh -c "cat > /w/repos/me/demo/releases/assets/$id"
}
publish v1.0.0 false

say "install the app and the updater"
k apply -f - < test/demo.yaml >/dev/null
tok="$(docker run --rm $REG/app-updater:e2e new-token)"
token="$(sed -n 's/^token (.*: //p' <<<"$tok")" hash="$(sed -n 's/^token_sha256.*: *//p' <<<"$tok")"
github="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' $P-github)"
cat > "$tmp/config.json" <<CONFIG
{ "github_api": "http://$github",
  "apps": [{ "name": "demo", "repo": "me/demo", "images": {"demo": "registry:5000/demo"}, "token_sha256": "$hash",
    "rollout_timeout": "90s", "watch": "20s", "rollback_watch": "5s", "backup_timeout": "60s",
    "kubernetes": {"namespace": "demo", "deployments": ["demo"], "cronjobs": ["demo-cleanup"], "backup_cronjob": "db-backup"} }] }
CONFIG
tar -cf - deploy | docker exec -i $P-k3s tar -C /tmp -xf -
k kustomize /tmp/deploy/k8s/base | sed 's#ghcr.io/.*/app-updater:latest#registry:5000/app-updater:e2e#' | k apply -f - >/dev/null
k -n app-updater create configmap app-updater --from-file=config.json=/dev/stdin < "$tmp/config.json" >/dev/null
k apply -f - < deploy/k8s/enroll-example.yaml >/dev/null
# Only here: the stand-in isn't on the internet.
k apply -f - >/dev/null <<NP
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: { name: fake-github, namespace: app-updater }
spec: { podSelector: {}, policyTypes: [Egress], egress: [{ to: [{ ipBlock: { cidr: $github/32 } }], ports: [{ protocol: TCP, port: 80 }] }] }
NP
rm -rf "$tmp"
k -n demo rollout status deploy/demo --timeout=180s
k -n app-updater rollout status deploy/app-updater --timeout=180s

# call METHOD PATH [BODY]: from inside the app's pod, as the app would
call() {
    local args=(-q -O - -T 60 --header "Authorization: Bearer $token")
    [[ "$1" == GET ]] || args+=(--post-data "${3:-}")
    k -n demo exec deploy/demo -c demo -- wget "${args[@]}" "http://app-updater.app-updater:8080$2" 2>&1 || true
}
running() { k -n demo exec deploy/demo -c demo -- cat /version; }
images() { k -n demo get deploy/demo cronjob/demo-cleanup -o jsonpath='{range .items[*]}{.spec.template.spec.initContainers[*].image} {.spec.template.spec.containers[*].image} {.spec.jobTemplate.spec.template.spec.containers[*].image} {end}' | tr ' ' '\n' | sed '/^$/d' | sort | uniq -c | sed 's/^ *//'; }
updater() { k -n app-updater exec deploy/app-updater -- /app-updater "$@"; }
# A release that just came out is looked up at most every 30 seconds.
start() {
    local out
    for _ in $(seq 20); do
        out="$(call POST /v1/app/update "{\"to\":\"$1\"}")"
        job="$(field id <<<"$out")"
        [[ -z "$job" ]] || return 0
        sleep 4
    done
    fail "update to $1 not accepted: $out"
}
# Read from the data folder's job, through a pod that is always there.
jobjson() { k -n demo exec deploy/demo -c demo -- true 2>/dev/null && call GET "/v1/jobs/$job"; }
phase() { jobjson | field phase; }
finish() {
    for _ in $(seq 120); do
        out="$(jobjson || true)"
        if [[ "$(field phase <<<"$out")" == done ]]; then
            outcome="$(field outcome <<<"$out")"
            echo "$out" | sed 's/.*"phase"/"phase"/; s/"images_before".*//'
            return 0
        fi
        sleep 2
    done
    fail "job $job didn't finish: $out"
}
for _ in $(seq 20); do [[ -n "$(call GET /v1/app | field current)" ]] && break; sleep 2; done

say "what the app sees"
out="$(call GET /v1/app)"
is "current version" "$(field current <<<"$out")" v1.0.0
k create ns stranger >/dev/null
k -n stranger run s --image=registry:5000/demo:v1.0.0 --restart=Never >/dev/null
k -n stranger wait --for=condition=Ready pod/s --timeout=60s >/dev/null
is "a namespace that isn't enrolled can't connect" "$(k -n stranger exec s -- wget -q -T 5 -O - http://app-updater.app-updater:8080/healthz 2>&1 | grep -c '"ok"' || true)" 0
sa=system:serviceaccount:app-updater:app-updater
for no in "get secrets -n demo" "patch deployment/bystander -n demo" "delete deployment/demo -n demo" "create pods -n demo" "create pods/exec -n demo" "list pods -n kube-system" "create jobs -n kube-system"; do
    is "may not $no" "$(k auth can-i $no --as=$sa 2>/dev/null || true)" no
done

say "a good release"
publish v1.1.0 false
start v1.1.0; finish
is outcome "$outcome" deployed
is "running version" "$(running)" v1.1.0
is "all three containers, by digest" "$(images)" "3 registry:5000/demo:v1.1.0@$(digest v1.1.0)"
is "backup before it" "$(k -n demo logs job/update-backup-$job)" "backup tag=pre-v1.1.0"
is "the backup CronJob itself is unchanged" "$(k -n demo get cronjob db-backup -o yaml | grep -c BACKUP_TAG: || true)" 0

say "a release that doesn't start"
publish v1.2.0 false
start v1.2.0; finish
is outcome "$outcome" rolled-back
is "running version" "$(running)" v1.1.0
is "images" "$(images)" "3 registry:5000/demo:v1.1.0@$(digest v1.1.0)"
updater holds
is "refused while on hold" "$(call POST /v1/app/update '{"to":"v1.2.0"}' | grep -c 409)" 1
updater release-hold demo

say "a release that starts, then dies"
publish v1.3.0 false
start v1.3.0; finish
is outcome "$outcome" rolled-back
is "running version" "$(running)" v1.1.0
updater release-hold demo

kill_updater() {
    k -n app-updater delete pod -l app=app-updater --force --grace-period=0 >/dev/null 2>&1
    k -n app-updater rollout status deploy/app-updater --timeout=120s >/dev/null
    echo "updater killed and back: $(k -n app-updater logs deploy/app-updater | grep resuming || echo 'NOTHING RESUMED')"
}
# The log, not the API: the app's pod is down during part of this.
until_log() { for _ in $(seq 100); do k -n app-updater logs deploy/app-updater | grep -q "$job.*$1" && return; sleep 1; done; fail "never logged: $1"; }

say "killed while watching a good release"
publish v1.4.0 false
start v1.4.0; until_log "watching for"
kill_updater; finish
is outcome "$outcome" deployed
is "running version" "$(running)" v1.4.0

say "killed while a bad release is starting"
publish v1.5.0 false
start v1.5.0; until_log "images changed"
kill_updater; finish
is outcome "$outcome" rolled-back
is "running version" "$(running)" v1.4.0
updater release-hold demo

say "a release that needs manual steps"
publish v1.6.0 true
for _ in $(seq 12); do call POST /v1/app/update '{"to":"v1.6.0"}' >/dev/null; out="$(call GET /v1/app)"; [[ "$(field latest <<<"$out")" == v1.6.0 ]] && break; sleep 4; done
is "shown, with the reason" "$(grep -c '"can_update":false,"manual_steps":true.*changes more than' <<<"$out")" 1
is "refused" "$(call POST /v1/app/update '{"to":"v1.6.0"}' | grep -c 409)" 1
is "running version" "$(running)" v1.4.0

say "all passed"
