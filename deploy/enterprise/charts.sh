#!/usr/bin/env bash
# Package and publish all enterprise Helm charts to an OCI registry alongside images.
set -euo pipefail
cd "$(dirname "$0")/../.."

prefix=${IMAGE_PREFIX:-local}
tag=${IMAGE_TAG:-local-dev}
helm_bin=${HELM:-./tools/helm}
revision=$(git rev-parse HEAD)
if [[ -n $(git status --porcelain) ]]; then revision+=-dirty; fi

tag_re='^enterprise-v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?$'
if [[ -n ${CHART_VERSION:-} ]]; then
  chart_version=$CHART_VERSION
elif [[ $tag =~ $tag_re ]]; then
  chart_version=${tag#enterprise-v}
else
  chart_version="0.0.0-dev.${revision:0:12}"
fi

out=target/enterprise
chart_out="$out/charts"
staged="$chart_out/staged"
charts=(agentgateway agentgateway-crds agentgateway-enterprise agentgateway-standalone)

push_chart() {
  local archive=$1 dest=$2 delay output
  for delay in 5 15 30 60 0; do
    if output=$("$helm_bin" push "$archive" "$dest" 2>&1); then
      printf '%s\n' "$output"
      return 0
    fi
    printf '%s\n' "$output" >&2
    if ((delay == 0)) || ! grep -Eiq 'unknown blob|blob[ _]unknown|timeout|50[0-9]|temporar' <<<"$output"; then
      return 1
    fi
    echo "Retrying $archive in ${delay}s" >&2
    sleep "$delay"
  done
}

case ${1:-package} in
  package)
    rm -rf "$chart_out"
    mkdir -p "$staged"

    # Lint all charts before packaging.
    "$helm_bin" lint controller/install/helm/agentgateway
    "$helm_bin" lint controller/install/helm/agentgateway-crds
    "$helm_bin" lint controller/install/helm/agentgateway-enterprise \
      --set-string "image=${prefix}/agentgateway-enterprise:${tag}"
    "$helm_bin" lint controller/install/helm/agentgateway-standalone

    # Compact CRDs on a staged copy so annotation sizes stay within Kubernetes limits.
    cp -R controller/install/helm/agentgateway-crds "$staged/agentgateway-crds"
    (cd controller && go run ./hack/compactcrds "../$staged/agentgateway-crds/files/crds")

    for name in "${charts[@]}"; do
      src="controller/install/helm/$name"
      if [[ $name == agentgateway-crds ]]; then
        src="$staged/agentgateway-crds"
      fi
      "$helm_bin" package \
        --version "$chart_version" \
        --app-version "$tag" \
        --destination "$chart_out" \
        "$src"
      archive="$chart_out/${name}-${chart_version}.tgz"
      test -f "$archive"
      meta=$("$helm_bin" show chart "$archive")
      grep -Eq "^version:[[:space:]]*['\"]?${chart_version}['\"]?$" <<<"$meta"
      grep -Eq "^appVersion:[[:space:]]*['\"]?${tag}['\"]?$" <<<"$meta"
    done
    rm -rf "$staged"
    ls -la "$chart_out"/*.tgz
    ;;
  push)
    : "${IMAGE_PREFIX:?set the target registry and namespace}" "${IMAGE_TAG:?set the release tag}"
    [[ $tag =~ $tag_re && $revision != *-dirty ]] || {
      echo "Refusing to push charts: tag '$tag' must match $tag_re on a clean tree ($revision)" >&2
      exit 2
    }
    chart_version=${tag#enterprise-v}
    dest="oci://${prefix}/charts"
    verify_dir=$(mktemp -d)
    trap 'rm -rf "$verify_dir"' EXIT
    : >"$out/chart-digests.txt"
    for name in "${charts[@]}"; do
      archive="$chart_out/${name}-${chart_version}.tgz"
      test -f "$archive"
      expected_sha=$(sha256sum "$archive" | awk '{print $1}')
      output=$(push_chart "$archive" "$dest")
      printf '%s\n' "$output"
      digest=$(awk '/^Digest:/ {print $2}' <<<"$output" | tail -n 1)
      [[ $digest == sha256:* ]] || {
        echo "Failed to parse OCI digest for $name from helm push output" >&2
        exit 1
      }
      "$helm_bin" pull "${dest}/${name}" --version "$chart_version" --destination "$verify_dir"
      pulled="$verify_dir/${name}-${chart_version}.tgz"
      pulled_sha=$(sha256sum "$pulled" | awk '{print $1}')
      [[ $pulled_sha == "$expected_sha" ]] || {
        echo "Pulled chart checksum mismatch for $name: expected $expected_sha, got $pulled_sha" >&2
        exit 1
      }
      echo "${dest}/${name}:${chart_version} ${digest}" >>"$out/chart-digests.txt"
    done
    cat "$out/chart-digests.txt"
    ;;
  *)
    echo 'Expected package or push' >&2
    exit 2
    ;;
esac
