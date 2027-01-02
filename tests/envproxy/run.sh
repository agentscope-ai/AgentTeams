#!/usr/bin/env bash
# Run from any checkout with local Linux Docker images, a website git checkout,
# Go, openssl, tar and unzip. No cloud or subscription credentials are used.
set -euo pipefail
: "${ENVPROXY_WEBSITE:?path to the website Git checkout}"
: "${ENVPROXY_EMBEDDED:?local Embedded base image}"
if [[ "${ENVPROXY_TEST_PATTERN:-antigravity}" == *antigravity* ]]; then
    : "${ENVPROXY_ANTIGRAVITY_IMAGE:?local Antigravity image with approved project HTTPS}"
    test "$(docker image inspect --format '{{index .Config.Labels "io.agentteams.harness.envproxy"}}' "$ENVPROXY_ANTIGRAVITY_IMAGE")" = project-https-v1
fi
export ENVPROXY_VERSION=${ENVPROXY_VERSION:-v1.3.2-preview}
export ENVPROXY_HARNESS_PREFIX=${ENVPROXY_HARNESS_PREFIX:-higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-}
root=$(cd "$(dirname "$0")/../.." && pwd)
dir=$(mktemp -d)
export ENVPROXY_FIXTURES=$dir
export ENVPROXY_IMAGE="agentteams/envproxy-test-$$:local-$(date +%Y%m%d%H%M%S)"
cleanup() {
    docker image rm "$ENVPROXY_IMAGE" >/dev/null 2>&1 || true
    rm -rf "$dir"
}
trap cleanup EXIT
mkdir "$dir/build"
mkdir -p "$dir/skills/happyshrimp-music-producer/scripts"
site=$ENVPROXY_WEBSITE
rev=${ENVPROXY_WEBSITE_REV:-ebd06f3e4c24c87d8142eba32efb00b26b66fe29}
git -C "$site" show "$rev:public/examples/happyshrimp-music-squad/v1/happyshrimp-music-producer/scripts/music.py" > "$dir/music.py"
git -C "$site" show "$rev:public/examples/happyshrimp-music-squad/v1/happyshrimp-music-producer/SKILL.md" > "$dir/skills/happyshrimp-music-producer/SKILL.md"
cp "$dir/music.py" "$dir/skills/happyshrimp-music-producer/scripts/"
for zip in happywan-video-generate-0.2.4 wan-image-generate-1.0.0; do
    git -C "$site" show "$rev:public/examples/happywan-video-squad/v1/$zip.zip" > "$dir/$zip.zip"
    unzip -q "$dir/$zip.zip" -d "$dir/skills"
done
unzip -p "$dir/happywan-video-generate-0.2.4.zip" '*/scripts/video.py' > "$dir/video.py"
unzip -p "$dir/wan-image-generate-1.0.0.zip" '*/scripts/image.py' > "$dir/image.py"
for script in "$dir"/*.py; do openssl dgst -sha256 "$script"; done
printf '[req]\ndistinguished_name=dn\n[dn]\n' | openssl req -config /dev/stdin -new -x509 \
    -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 -subj '/CN=api.test' \
    -addext 'subjectAltName=DNS:api.test,DNS:once.test,DNS:second.test,DNS:fixture.cn-beijing.maas.aliyuncs.com' \
    -keyout "$dir/key.pem" -out "$dir/build/mock.pem"
cd "$root/agentteams-controller"
arch=$(docker image inspect --format '{{.Architecture}}' "$ENVPROXY_EMBEDDED")
CGO_ENABLED=0 GOARCH=$arch GOOS=linux go build -trimpath -ldflags="-s -w" -o "$dir/build/agentteams-envproxy" ./cmd/envproxy
CGO_ENABLED=0 GOARCH=$arch GOOS=linux go build -trimpath -o "$dir/env-probe" ../tests/envproxy/probe.go
wc -c "$dir/build/agentteams-envproxy"
docker build -q -t "$ENVPROXY_IMAGE" -f - "$dir/build" <<EOF
FROM $ENVPROXY_EMBEDDED AS roots
COPY mock.pem /usr/local/share/ca-certificates/mock.crt
RUN update-ca-certificates
FROM ${ENVPROXY_STANDALONE:-$ENVPROXY_EMBEDDED}
COPY agentteams-envproxy /usr/local/bin/agentteams-envproxy
COPY --from=roots /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
EOF
go test -count=1 -v ./internal/backend -run "${ENVPROXY_TEST_PATTERN:-^TestDockerEnvProxyImages$}"
