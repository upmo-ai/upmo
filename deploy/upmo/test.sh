#!/bin/sh
set -eu

cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)"

tag="upmo/upmo:test-$$"
version="v9.9.9-stamp"
commit="0123456789abcdef0123456789abcdef01234567"
build_time="2026-01-02T03:04:05Z"

cleanup() {
  docker rmi -f "$tag" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

docker build \
  --build-arg "VERSION=$version" \
  --build-arg "COMMIT=$commit" \
  --build-arg "BUILD_TIME=$build_time" \
  -t "$tag" \
  -f deploy/upmo/Dockerfile \
  .

docker run --rm --entrypoint sh "$tag" -c '
  set -eu
  version=$1
  commit=$2
  build_time=$3
  uid=$(id -u)
  if [ "$uid" != "10001" ]; then
    echo "expected uid 10001, got $uid" >&2
    exit 1
  fi
  for bin in /usr/local/bin/upmo /usr/local/bin/gateway /usr/local/bin/sandboxd; do
    if [ ! -x "$bin" ]; then
      echo "$bin is not executable" >&2
      exit 1
    fi
    for needle in "$version" "$commit" "$build_time"; do
      count=$(grep -a -c -F "$needle" "$bin" || true)
      if [ "$count" -lt 1 ]; then
        echo "$bin missing $needle" >&2
        exit 1
      fi
    done
  done
  for dir in /var/upmo/artifacts /var/upmo/knowledge /var/upmo/avatars; do
    if [ ! -d "$dir" ] || [ ! -w "$dir" ]; then
      echo "$dir is not writable by uid $uid" >&2
      exit 1
    fi
  done
' _ "$version" "$commit" "$build_time"
