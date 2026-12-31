#!/usr/bin/env bash
# Native Linux builds. Package only the selected executable, never .env or the checkout.
set -euo pipefail
cd "$(dirname "$0")/../.."
prefix=${IMAGE_PREFIX:-local}
tag=${IMAGE_TAG:-local-dev}
revision=$(git rev-parse HEAD)
if [[ -n $(git status --porcelain) ]]; then revision+=-dirty; fi
export GIT_REVISION=$revision VERSION=$tag
out=target/enterprise
mkdir -p "$out"
components=(agentgateway agentgateway-controller agentgateway-enterprise)
# GHCR can report a missing blob while committing a manifest after layers
# have uploaded. Retry the same tested image, never a failed build or login.
push_image() {
  local image=$1 delay output
  for delay in 5 15 30 60 0; do
    if output=$(docker push "$image" 2>&1); then
      printf '%s\n' "$output"
      return 0
    fi
    printf '%s\n' "$output" >&2
    if ((delay == 0)) || ! grep -Eiq 'unknown blob|blob[ _]unknown' <<<"$output"; then
      return 1
    fi
    echo "Retrying $image in ${delay}s" >&2
    sleep "$delay"
  done
}

case ${1:-build} in
  build)
    [[ $(uname -s) == Linux ]] || { echo 'Build on Linux' >&2; exit 1; }
    (cd ui && pnpm install --frozen-lockfile && pnpm build)
    rm -rf "$out/ui"
    cp -R ui/dist "$out/ui"
    if [[ $(uname -m) == aarch64 ]]; then export JEMALLOC_SYS_WITH_LG_PAGE=16; fi
    profile=${PROFILE:-quick-release}
    [[ $profile == quick-release || $profile == dev || $profile == release ]] || exit 2
    cargo build --locked -p agentgateway-app --features ui,schema --profile "$profile"
    install -m 755 "${CARGO_TARGET_DIR:-target}/${profile/dev/debug}/agentgateway" "$out/agentgateway"
    export CGO_ENABLED=0
    go build -mod=readonly -trimpath -tags=disable_pgv,agent \
      -ldflags="-s -w -X github.com/agentgateway/agentgateway/controller/pkg/version.Version=$tag" \
      -o "$out/agentgateway-controller" ./controller/cmd/agentgateway
    go build -mod=readonly -trimpath -ldflags='-s -w' -o "$out/agentgateway-enterprise" ./controller/cmd/enterprise
    ;;
  package) ;; # Use binaries already built in target/enterprise.
  push)
    : "${IMAGE_PREFIX:?set the target registry and namespace}" "${IMAGE_TAG:?set the release tag}"
    [[ $tag =~ ^enterprise-v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?$ && $revision != *-dirty ]] || exit 2
    for name in "${components[@]}"; do
      [[ $(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$prefix/$name:$tag") == "$revision" ]]
    done
    : >"$out/digests.txt"
    for name in "${components[@]}"; do
      image="$prefix/$name:$tag"
      expected=$(docker image inspect --format '{{.Id}}' "$image")
      push_image "$image"
      digest=$(docker buildx imagetools inspect "$image" --format '{{json .Manifest}}' | jq -er '.digest')
      ref="$prefix/$name@$digest"
      docker pull "$ref"
      [[ $(docker image inspect --format '{{.Id}}' "$ref") == "$expected" ]]
      echo "$ref" >>"$out/digests.txt"
    done
    cat "$out/digests.txt"
    exit 0
    ;;
  *) echo 'Expected build, package or push' >&2; exit 2 ;;
esac
for name in "${components[@]}"; do
  image="$prefix/$name:$tag"
  dockerfile=deploy/enterprise/Dockerfile
  if [[ $name == agentgateway-enterprise ]]; then
    test -f "$out/ui/index.html"
    dockerfile=controller/cmd/enterprise/Dockerfile
  fi
  docker build -f "$dockerfile" --build-arg BINARY="$name" \
    --label "org.opencontainers.image.source=https://github.com/${GITHUB_REPOSITORY:-rambow-cloud/agentgateway}" \
    --label "org.opencontainers.image.revision=$revision" --label "org.opencontainers.image.version=$tag" \
    -t "$image" "$out"
  if [[ $name == agentgateway ]]; then
    docker run --rm "$image" --version | jq -e --arg rev "$revision" --arg tag "$tag" \
      '.git_revision == $rev and .version == $tag'
  else
    docker run --rm "$image" --help >/dev/null
  fi
done
