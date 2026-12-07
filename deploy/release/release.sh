#!/usr/bin/env bash
if [ -n "${BASH_VERSION:-}" ]; then
  :
else
  exec bash "$0" "$@"
fi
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

  for comp in "$major" "$minor" "$patch"; do
    if [ "${#comp}" -gt 9 ]; then
      echo "version component too long: $comp" >&2
      return 1
    fi
  done

  major=$((10#$major))
  minor=$((10#$minor))
  patch=$((10#$patch))

  case "$bump" in
    patch) out=$(printf 'v%d.%d.%d' "$major" "$minor" "$((patch + 1))") ;;
    minor) out=$(printf 'v%d.%d.0' "$major" "$((minor + 1))") ;;
    major) out=$(printf 'v%d.0.0' "$((major + 1))") ;;
  esac

  if ! printf '%s\n' "$out" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
    echo "invalid version: $out" >&2
    return 1
  fi
  printf '%s\n' "$out"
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

  if ! jq -e '
    type == "object"
    and (
      .mediaType == "application/vnd.oci.image.manifest.v1+json"
      or .mediaType == "application/vnd.docker.distribution.manifest.v2+json"
    )
    and (.config | type == "object")
    and (.config.digest | type == "string" and test("^sha256:[0-9a-f]{64}$"))
  ' "$raw" >/dev/null 2>&1; then
    echo "invalid bare manifest: $raw" >&2
    return 1
  fi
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

cmd_prev_tag() {
  if [ "$#" -ne 1 ]; then
    echo "usage: release.sh prev-tag <version>" >&2
    return 1
  fi
  version=$1
  # grep matches per line, so a newline in the argument would let junk through
  case "$version" in
    *'
'*)
      echo "bad version: $version" >&2
      return 1
      ;;
  esac
  if ! printf '%s\n' "$version" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then
    echo "bad version: $version" >&2
    return 1
  fi
  # each stage is captured so a failure exits nonzero instead of printing an empty result
  tags=$(awk -v ver="$version" '/^v[0-9]+\.[0-9]+\.[0-9]+$/ && $0 != ver') || {
    echo "prev-tag: tag filter failed" >&2
    return 1
  }
  sorted=$(printf '%s\n%s\n' "$tags" "$version" | sort -V) || {
    echo "prev-tag: sort failed" >&2
    return 1
  }
  prev=$(printf '%s\n' "$sorted" | awk -v ver="$version" '$0 == ver { done = 1 } !done && $0 != "" { p = $0 } END { if (p != "") print p }') || {
    echo "prev-tag: select failed" >&2
    return 1
  }
  [ -z "$prev" ] || printf '%s\n' "$prev"
}

print_changelog_section() {
  title=$1
  body=$2
  [ -n "$body" ] || return 0
  printf '### %s\n\n%s\n\n' "$title" "$body"
}

cmd_changelog() {
  if [ "$#" -ne 3 ]; then
    echo "usage: release.sh changelog <repo> <prev-tag|-> <version>" >&2
    return 1
  fi
  repo=$1
  prev=$2
  version=$3
  if [ -z "$repo" ] || [ -z "$prev" ] || [ -z "$version" ]; then
    echo "usage: release.sh changelog <repo> <prev-tag|-> <version>" >&2
    return 1
  fi
  if [ "$prev" = "-" ]; then
    printf 'First release.\n'
    return 0
  fi

  tab=$(printf '\t')
  nl='
'
  breaking=''
  features=''
  fixes=''
  perf=''
  other=''
  has_commits=0

  while IFS= read -r line || [ -n "$line" ]; do
    case "$line" in
      *"$tab"*)
        sha=${line%%"$tab"*}
        subject=${line#*"$tab"}
        ;;
      *)
        echo "invalid changelog line: $line" >&2
        return 1
        ;;
    esac
    if ! check_hex "$sha" 40; then
      echo "invalid commit sha: $sha" >&2
      return 1
    fi

    has_commits=1
    short=$(printf '%.7s' "$sha")
    link="([${short}](https://github.com/${repo}/commit/${sha}))"

    is_cc=0
    breaking_mark=0
    scope=''
    type=''
    desc=''

    case "$subject" in
      *": "*)
        prefix=${subject%%": "*}
        desc=${subject#*": "}
        if [ -n "$desc" ]; then
          case "$prefix" in
            *!)
              breaking_mark=1
              head=${prefix%!}
              ;;
            *)
              head=$prefix
              ;;
          esac
          case "$head" in
            *"("*")")
              type=${head%%"("*}
              scope=${head#"${type}("}
              scope=${scope%")"}
              ;;
            *)
              type=$head
              ;;
          esac
          is_cc=1
          case "$type" in
            ""|[!a-z]*|*[!a-z0-9_-]*) is_cc=0 ;;
          esac
          case "$head" in
            *"("*")")
              case "$scope" in
                ""|*[!A-Za-z0-9._/-]*) is_cc=0 ;;
              esac
              ;;
          esac
        fi
        ;;
    esac

    if [ "$is_cc" -eq 1 ]; then
      if [ -n "$scope" ]; then
        entry="- ${scope}: ${desc} ${link}"
      else
        entry="- ${desc} ${link}"
      fi
      if [ "$breaking_mark" -eq 1 ]; then
        breaking="${breaking:+${breaking}${nl}}${entry}"
      else
        case "$type" in
          feat) features="${features:+${features}${nl}}${entry}" ;;
          fix) fixes="${fixes:+${fixes}${nl}}${entry}" ;;
          perf) perf="${perf:+${perf}${nl}}${entry}" ;;
          *) other="${other:+${other}${nl}}${entry}" ;;
        esac
      fi
    else
      entry="- ${subject} ${link}"
      other="${other:+${other}${nl}}${entry}"
    fi
  done

  if [ "$has_commits" -eq 0 ]; then
    printf 'No changes.\n\n'
  else
    print_changelog_section "Breaking changes" "$breaking"
    print_changelog_section "Features" "$features"
    print_changelog_section "Fixes" "$fixes"
    print_changelog_section "Performance" "$perf"
    print_changelog_section "Other" "$other"
  fi
  printf 'Full changelog: https://github.com/%s/compare/%s...%s\n' "$repo" "$prev" "$version"
}

if [ "$#" -lt 1 ]; then
  echo "usage: release.sh <next-version|check-platform|check-digest|check-commit|prev-tag|changelog> ..." >&2
  exit 1
fi

sub=$1
shift
case "$sub" in
  next-version) cmd_next_version "$@" ;;
  check-platform) cmd_check_platform "$@" ;;
  check-digest) cmd_check_digest "$@" ;;
  check-commit) cmd_check_commit "$@" ;;
  prev-tag) cmd_prev_tag "$@" ;;
  changelog) cmd_changelog "$@" ;;
  *)
    echo "unknown subcommand: $sub" >&2
    exit 1
    ;;
esac
