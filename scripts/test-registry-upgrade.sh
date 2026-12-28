#!/usr/bin/env bash
# Rehearse a coordinated v0.1.4 upgrade using the isolated Lima installer hosts.
set -euo pipefail
cd "$(dirname "$0")/.."
server=skali-e2e
agent=skali-e2e-agent
hosts=("$server")
case ${1:-single} in
  single) ;;
  pair) hosts+=("$agent") ;;
  *) echo "usage: $0 [single|pair]" >&2; exit 2 ;;
esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
old=v0.1.4
target=${SKALI_TEST_UPGRADE_TARGET:-v0.1.5-rc.5}
[[ "$target" =~ ^v0\.1\.5(-rc\.[0-9]+)?$ ]] || { echo "Expected v0.1.5 or a v0.1.5 release candidate" >&2; exit 2; }
image=ghcr.io/hinkolas/skalid
guest=/tmp/rehearsal

vm() { local name=$1; shift; limactl shell "$name" -- "$@"; }
server_cli() { vm "$server" sudo "$guest/old/skali" cluster "$@"; }
address() { vm "$1" ip -4 -o addr show dev eth0 | awk 'NR == 1 {split($4, ip, "/"); print ip[1]}'; }

for host in "${hosts[@]}"; do
  vm "$host" sudo bash -se -- "$host" <<'GUEST'
test "$(hostname)" = "lima-$1"
for path in /tmp/rehearsal /var/lib/skali /var/lib/rancher/k3s /etc/skali \
            /etc/systemd/system/skali-coordinator.service.d /etc/systemd/system/k3s.service.d/rehearsal.conf; do
  if [[ -e "$path" || -L "$path" ]]; then
    echo "Expected a fresh installer VM. Found $path on $1." >&2
    exit 1
  fi
done
if command -v k3s; then exit 1; fi
GUEST
done

case $(vm "$server" uname -m) in
  aarch64) arch=arm64 ;;
  x86_64) arch=amd64 ;;
  *) exit 1 ;;
esac
mkdir "$work"/{src,old,new}
git archive "$old" | tar -xf - -C "$work/src"
build() {
  go run ./cmd/skali-schema --schema release --version "$1" --output "$work/$2/release.json"
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build \
    -ldflags "-X github.com/Hinkolas/skali/internal/version.Version=$1" \
    -o "$work/$2/" ./cmd/skali ./cmd/skali-hostd
}
(cd "$work/src" && build "$old" old)
build "$target" new
docker image inspect "$image:$old" >/dev/null 2>&1 || docker pull "$image:$old"
docker build --build-arg VERSION="$target" -t "skali-rehearsal:$target" -f build/skalid.Dockerfile .
docker save "skali-rehearsal:$target" "$image:$old" -o "$work/images.tar"

for host in "${hosts[@]}"; do
  vm "$host" mkdir -m 700 "$guest"
  for file in old new images.tar; do
    limactl cp -r "$work/$file" "$host:$guest/"
  done
  vm "$host" sudo bash -se -- "$arch" "$target" <<'GUEST'
cd /tmp/rehearsal
# Initializing a tagged release also checks its own metadata.
stage_release() {
  local dir=release/Hinkolas/skali/releases/download/$2
  mkdir -p "$dir"
  cp "$1/skali-hostd" "$dir/skali-hostd_linux_$3"
  (cd "$dir"; sha256sum skali-hostd_linux_* > checksums.txt
   cp "/tmp/rehearsal/$1/release.json" release.json)
}
stage_release old v0.1.4 "$1"
stage_release new "$2" "$1"
printf '%s\n' "$2" > target-version
systemd-run --unit=skali-rehearsal-feed python3 -m http.server 18754 --directory /tmp/rehearsal/release --bind 127.0.0.1
mkdir /etc/skali
echo 'SKALI_RELEASE_BASE=http://127.0.0.1:18754' >/etc/skali/hostd.env
GUEST
done

ip=$(address "$server")
vm "$server" bash -se -- "$ip" <<'GUEST'
cd /tmp/rehearsal
printf 'cluster: e2e\nrole: server\ncapabilities: [application, database, object-storage, registry, edge]\nnodeIP: %s\n' "$1" > node.yaml
sudo old/skali cluster install --config node.yaml
GUEST
if [[ ${#hosts[@]} == 2 ]]; then
  # Only the single-use invitation crosses between the test guests.
  server_cli token | sed -n "s/.*sudo skali cluster join --token '\\(skali\\.[^']*\\)'.*/\\1/p" |
    vm "$agent" bash -c 'umask 077; cat >/tmp/rehearsal/token; test -s /tmp/rehearsal/token'
  vm "$agent" sudo "$guest/old/skali" cluster join --server "$ip" --token-file "$guest/token" \
    --cluster e2e --role agent --capabilities registry,object-storage --node-ip "$(address "$agent")"
  server_cli apply --yes --wait
fi
for host in "${hosts[@]}"; do
  vm "$host" sudo bash -se -- "$target" <<'GUEST'
cd /tmp/rehearsal
k3s ctr images import images.tar >/dev/null
k3s ctr images tag "docker.io/library/skali-rehearsal:$1" "ghcr.io/hinkolas/skalid:$1"
GUEST
done
vm "$server" sudo bash -se <<'GUEST'
cd /tmp/rehearsal
umask 077
openssl rand -hex 18 > password
cat > init.yaml <<'YAML'
endpoints:
  api: skali.e2e.test
  registry: registry.skali.e2e.test
tls:
  issuerEmail: admin@skali.e2e.test
  acmeServer: https://acme-staging-v02.api.letsencrypt.org/directory
admin:
  email: admin@skali.e2e.test
  passwordFile: /tmp/rehearsal/password
skalid:
  image: ghcr.io/hinkolas/skalid:v0.1.4
YAML
old/skali cluster init --config init.yaml
GUEST
limactl cp build/lima/registry-upgrade.py "$server:$guest/guest.py"
vm "$server" sudo bash -se -- "${#hosts[@]}" <<'GUEST'
cd /tmp/rehearsal
# Scope the trust anchor and DNS override to the coordinator service.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -keyout /etc/skali/test.key \
  -out /etc/skali/test.crt -subj '/CN=registry.skali.e2e.test' \
  -addext 'subjectAltName=DNS:registry.skali.e2e.test' 2>/dev/null
k3s kubectl -n skali-system create secret tls skali-registry-tls --cert=/etc/skali/test.crt --key=/etc/skali/test.key
cp /etc/hosts /etc/skali/test.hosts
echo "$(k3s kubectl get svc traefik -n kube-system -o jsonpath='{.spec.clusterIP}') registry.skali.e2e.test" >> /etc/skali/test.hosts
mkdir /etc/systemd/system/skali-coordinator.service.d
cat >/etc/systemd/system/skali-coordinator.service.d/rehearsal.conf <<'UNIT'
[Service]
Environment=SSL_CERT_FILE=/etc/skali/test.crt
BindReadOnlyPaths=/etc/skali/test.hosts:/etc/hosts
UNIT
systemctl daemon-reload
systemctl restart skali-coordinator
python3 guest.py seed
# v0.1.4 finishes init before the object store's first reconciliation.
for resource in statefulset/seaweed-master daemonset/seaweed-volume deployment/seaweed-filer; do
  k3s kubectl -n skali-platform wait --for=create "$resource" --timeout=120s
  k3s kubectl -n skali-platform rollout status "$resource" --timeout=120s
done
new/skali cluster migrate-registry --check
systemd-run --unit=skali-rehearsal-watch --working-directory=/tmp/rehearsal --collect \
  --property=RuntimeMaxSec=1800 python3 guest.py interrupt
python3 guest.py upgrade
python3 guest.py cleanup "$1"
GUEST

# A new containerd pull must use the public token endpoint too. Give the
# test service the same private DNS override and temporary trust anchor.
vm "$server" sudo bash -se <<'GUEST'
mkdir -p /etc/systemd/system/k3s.service.d
cp /etc/systemd/system/skali-coordinator.service.d/rehearsal.conf /etc/systemd/system/k3s.service.d/
systemctl daemon-reload
systemctl restart k3s
k3s kubectl -n skali-system rollout status deploy/skali-registry --timeout=120s
ref=registry.skali.internal/cache/docker.io/library/alpine:rehearsal
if k3s crictl inspecti "$ref" >/dev/null 2>&1; then
  echo "Expected a cold pull, but the test image is already cached." >&2
  exit 1
fi
k3s crictl pull "$ref"
k3s crictl inspecti "$ref" | python3 -c '
import json, sys
expected = json.load(open("/tmp/rehearsal/source.json"))["manifest"]
digests = json.load(sys.stdin)["status"]["repoDigests"]
assert any(d.endswith("@" + expected) for d in digests), digests
'
GUEST

# Tear down only a successfully verified test installation. Leave failures
# available for diagnosis, just as the installer test does.
# Keep both storage hosts available until all local claims are released.
vm "$server" sudo "$guest/new/skali" cluster uninstall --scope bundle --confirm e2e
if [[ ${#hosts[@]} == 2 ]]; then
  vm "$server" sudo "$guest/new/skali" cluster node remove "lima-$agent"
  vm "$server" sudo "$guest/new/skali" cluster apply --yes --wait
fi
vm "$server" sudo "$guest/new/skali" cluster uninstall --scope node --confirm e2e
for host in "${hosts[@]}"; do
  vm "$host" sudo bash -se <<'GUEST'
systemctl stop skali-rehearsal-feed
rm -f /etc/systemd/system/{skali-coordinator,k3s}.service.d/rehearsal.conf
rmdir /etc/systemd/system/{skali-coordinator,k3s}.service.d 2>/dev/null || true
rm -f /etc/skali/{hostd.env,test.hosts,test.crt,test.key}
rmdir /etc/skali 2>/dev/null || true
systemctl daemon-reload
rm -rf /tmp/rehearsal
GUEST
done
