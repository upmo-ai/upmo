#!/bin/sh
set -eu

check_hex() {
  val=$1
  want_len=$2
  [ "${#val}" -eq "$want_len" ] || return 1
  case "$val" in
    *[!0-9a-f]*) return 1 ;;
  esac
  return 0
}

cmd_next_version() {
  if [ "$#" -ne 1 ]; then
    echo "usage: release.sh next-version <patch|minor|major>" >&2
    return 1
  fi
  bump=$1
  case "$bump" in
    patch|minor|major) ;;
    *)
      echo "unknown bump: $bump" >&2
      return 1
      ;;
  esac

  latest=$(grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -n 1 || true)
  if [ -z "$latest" ]; then
    printf 'v0.1.0\n'
    return 0
  fi

  ver=${latest#v}
  major=${ver%%.*}
  rest=${ver#*.}
  minor=${rest%%.*}
  patch=${rest#*.}

  case "$bump" in
    patch) printf 'v%d.%d.%d\n' "$major" "$minor" "$((patch + 1))" ;;
    minor) printf 'v%d.%d.0\n' "$major" "$((minor + 1))" ;;
    major) printf 'v%d.0.0\n' "$((major + 1))" ;;
  esac
}

cmd_check_platform() {
  if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
    echo "usage: release.sh check-platform <raw-manifest-json> [<config-json>]" >&2
    return 1
  fi
  raw=$1
  config=${2:-}
  if [ ! -f "$raw" ]; then
    echo "missing manifest file: $raw" >&2
    return 1
  fi

  if jq -e 'type == "object" and has("manifests")' "$raw" >/dev/null 2>&1; then
    jq -e '
      (.manifests | type == "array")
      and (
        [.manifests[] | select((.annotations["vnd.docker.reference.type"] // "") != "attestation-manifest")] as $imgs
        | ($imgs | length) >= 1
          and ($imgs | all(.platform.os == "linux" and .platform.architecture == "arm64"))
      )
    ' "$raw" >/dev/null
    return $?
  fi

  jq -e 'type == "object"' "$raw" >/dev/null 2>&1
  if [ -z "$config" ] || [ ! -f "$config" ]; then
    echo "missing config file for bare manifest" >&2
    return 1
  fi
  jq -e 'type == "object" and .os == "linux" and .architecture == "arm64"' "$config" >/dev/null
}

cmd_check_digest() {
  if [ "$#" -ne 1 ]; then
    echo "usage: release.sh check-digest <sha256-digest>" >&2
    return 1
  fi
  case "$1" in
    sha256:*) check_hex "${1#sha256:}" 64 ;;
    *) return 1 ;;
  esac
}

cmd_check_commit() {
  if [ "$#" -ne 1 ]; then
    echo "usage: release.sh check-commit <commit-sha>" >&2
    return 1
  fi
  check_hex "$1" 40
}

if [ "$#" -lt 1 ]; then
  echo "usage: release.sh <next-version|check-platform|check-digest|check-commit> ..." >&2
  exit 1
fi

sub=$1
shift
case "$sub" in
  next-version) cmd_next_version "$@" ;;
  check-platform) cmd_check_platform "$@" ;;
  check-digest) cmd_check_digest "$@" ;;
  check-commit) cmd_check_commit "$@" ;;
  *)
    echo "unknown subcommand: $sub" >&2
    exit 1
    ;;
esac
