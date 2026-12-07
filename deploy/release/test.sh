#!/bin/sh
set -eu

cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)"
rel="deploy/release/release.sh"

tmp=$(mktemp -d)
cleanup() {
  rm -rf "$tmp"
}
trap cleanup EXIT INT TERM

# next-version fixtures
got=$(printf 'v0.1.9\nv0.1.10\nv0.1.11-rc.1\n' | sh "$rel" next-version patch)
[ "$got" = "v0.1.11" ] || { echo "patch: got $got, want v0.1.11" >&2; exit 1; }

got=$(printf '' | sh "$rel" next-version patch)
[ "$got" = "v0.1.0" ] || { echo "none: got $got, want v0.1.0" >&2; exit 1; }

got=$(printf 'v1.2.3\n' | sh "$rel" next-version minor)
[ "$got" = "v1.3.0" ] || { echo "minor: got $got, want v1.3.0" >&2; exit 1; }

got=$(printf 'v1.2.3\n' | sh "$rel" next-version major)
[ "$got" = "v2.0.0" ] || { echo "major: got $got, want v2.0.0" >&2; exit 1; }

if printf 'v1.2.3\n' | bash "$rel" next-version foo >/dev/null 2>&1; then
  echo "unknown bump foo should fail" >&2
  exit 1
fi

got=$(printf 'v1.2.010\n' | bash "$rel" next-version patch)
[ "$got" = "v1.2.11" ] || { echo "octal-like 010: got $got, want v1.2.11" >&2; exit 1; }

got=$(printf 'v1.2.010\n' | sh "$rel" next-version patch)
[ "$got" = "v1.2.11" ] || { echo "sh fallback 010: got $got, want v1.2.11" >&2; exit 1; }

if printf 'v1.2.1234567890\n' | bash "$rel" next-version patch >/dev/null 2>&1; then
  echo "10-digit component should fail" >&2
  exit 1
fi

if printf 'v1.2.0000000001\n' | bash "$rel" next-version patch >/dev/null 2>&1; then
  echo "10-digit zero-padded component should fail" >&2
  exit 1
fi

# prev-tag fixtures
got=$(printf 'v0.1.0\nv0.1.1\nv0.2.0\n' | sh "$rel" prev-tag v0.3.0)
[ "$got" = "v0.2.0" ] || { echo "prev-tag older only: got $got, want v0.2.0" >&2; exit 1; }

got=$(printf 'v0.2.0\nv0.3.0\n' | sh "$rel" prev-tag v0.3.0)
[ "$got" = "v0.2.0" ] || { echo "prev-tag current present: got $got, want v0.2.0" >&2; exit 1; }

got=$(printf 'v0.2.0\nv0.3.0\nv0.4.0\n' | sh "$rel" prev-tag v0.3.0)
[ "$got" = "v0.2.0" ] || { echo "prev-tag newer present: got $got, want v0.2.0" >&2; exit 1; }

got=$(printf 'v0.2.0\nv0.3.0-rc.1\nlatest\nv1\n' | sh "$rel" prev-tag v0.3.0)
[ "$got" = "v0.2.0" ] || { echo "prev-tag prerelease and junk: got $got, want v0.2.0" >&2; exit 1; }

got=$(printf 'v0.9.0\nv0.10.0\n' | sh "$rel" prev-tag v1.0.0)
[ "$got" = "v0.10.0" ] || { echo "prev-tag version sort: got $got, want v0.10.0" >&2; exit 1; }

printf '' | sh "$rel" prev-tag v0.1.0 > "$tmp/prev-none.got"
[ ! -s "$tmp/prev-none.got" ] || { echo "prev-tag no tags: want empty output" >&2; exit 1; }

for bad_version in "" "0.3.0" "v0.3" "v0.3.0-rc.1" "v01.0.0"; do
  if printf 'v0.1.0\n' | sh "$rel" prev-tag "$bad_version" >/dev/null 2>&1; then
    echo "prev-tag bad version passed: $bad_version" >&2
    exit 1
  fi
done

if printf 'v0.1.0\n' | sh "$rel" prev-tag "$(printf 'v0.3.0\njunk')" >/dev/null 2>&1; then
  echo "prev-tag multiline version passed" >&2
  exit 1
fi

# a failing sort must fail prev-tag, never print an empty result
mkdir "$tmp/badsort"
printf '#!/bin/sh\nexit 1\n' > "$tmp/badsort/sort"
chmod +x "$tmp/badsort/sort"
status=0
printf 'v0.1.0\nv0.2.0\n' | PATH="$tmp/badsort:$PATH" sh "$rel" prev-tag v0.3.0 >/dev/null 2>&1 || status=$?
[ "$status" -eq 1 ] || { echo "prev-tag sort failure: exit $status, want 1" >&2; exit 1; }

# check-platform fixtures
cat > "$tmp/idx-ok.json" <<'EOF'
{
  "manifests": [
    {"platform": {"os": "linux", "architecture": "arm64"}},
    {
      "platform": {"os": "unknown", "architecture": "unknown"},
      "annotations": {"vnd.docker.reference.type": "attestation-manifest"}
    }
  ]
}
EOF
sh "$rel" check-platform "$tmp/idx-ok.json"

cat > "$tmp/idx-multi.json" <<'EOF'
{
  "manifests": [
    {"platform": {"os": "linux", "architecture": "arm64"}},
    {"platform": {"os": "linux", "architecture": "amd64"}}
  ]
}
EOF
if sh "$rel" check-platform "$tmp/idx-multi.json" >/dev/null 2>&1; then
  echo "arm64 + amd64 index should fail" >&2
  exit 1
fi

cat > "$tmp/idx-unknown-no-att.json" <<'EOF'
{
  "manifests": [
    {"platform": {"os": "linux", "architecture": "arm64"}},
    {"platform": {"os": "unknown", "architecture": "unknown"}}
  ]
}
EOF
if sh "$rel" check-platform "$tmp/idx-unknown-no-att.json" >/dev/null 2>&1; then
  echo "unknown/unknown without attestation annotation should fail" >&2
  exit 1
fi

cat > "$tmp/idx-empty.json" <<'EOF'
{
  "manifests": []
}
EOF
if sh "$rel" check-platform "$tmp/idx-empty.json" >/dev/null 2>&1; then
  echo "empty index should fail" >&2
  exit 1
fi

cat > "$tmp/bare-manifest.json" <<'EOF'
{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.manifest.v1+json",
  "config": {"digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
  "layers": []
}
EOF
cat > "$tmp/bare-docker-manifest.json" <<'EOF'
{
  "schemaVersion": 2,
  "mediaType": "application/vnd.docker.distribution.manifest.v2+json",
  "config": {"digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
  "layers": []
}
EOF
cat > "$tmp/bare-empty.json" <<'EOF'
{}
EOF
cat > "$tmp/cfg-arm64.json" <<'EOF'
{"os": "linux", "architecture": "arm64"}
EOF
cat > "$tmp/cfg-amd64.json" <<'EOF'
{"os": "linux", "architecture": "amd64"}
EOF
bash "$rel" check-platform "$tmp/bare-manifest.json" "$tmp/cfg-arm64.json"
bash "$rel" check-platform "$tmp/bare-docker-manifest.json" "$tmp/cfg-arm64.json"
if bash "$rel" check-platform "$tmp/bare-manifest.json" "$tmp/cfg-amd64.json" >/dev/null 2>&1; then
  echo "bare manifest amd64 config should fail" >&2
  exit 1
fi
if bash "$rel" check-platform "$tmp/bare-empty.json" "$tmp/cfg-arm64.json" >/dev/null 2>&1; then
  echo "empty bare manifest {} should fail" >&2
  exit 1
fi

# check-digest fixtures: 1 valid, 3 invalid
valid_digest="sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
sh "$rel" check-digest "$valid_digest"
for bad_digest in \
  "sha256:0123456789abcdef" \
  "sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef" \
  "md5:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"; do
  if sh "$rel" check-digest "$bad_digest" >/dev/null 2>&1; then
    echo "invalid digest passed: $bad_digest" >&2
    exit 1
  fi
done

# check-commit fixtures: 1 valid, 3 invalid
valid_commit="0123456789abcdef0123456789abcdef01234567"
sh "$rel" check-commit "$valid_commit"
for bad_commit in \
  "0123456789abcdef0123456789abcdef0123456" \
  "0123456789ABCDEF0123456789abcdef01234567" \
  "0123456789abcdef0123456789abcdef0123456g"; do
  if sh "$rel" check-commit "$bad_commit" >/dev/null 2>&1; then
    echo "invalid commit passed: $bad_commit" >&2
    exit 1
  fi
done

# changelog fixtures: mixed types, breaking, scoped/unscoped, non-conventional, order preserved
sha01="1111111111111111111111111111111111111111"
sha02="2222222222222222222222222222222222222222"
sha03="3333333333333333333333333333333333333333"
sha04="4444444444444444444444444444444444444444"
sha05="5555555555555555555555555555555555555555"
sha06="6666666666666666666666666666666666666666"
sha07="7777777777777777777777777777777777777777"
sha08="8888888888888888888888888888888888888888"
sha09="9999999999999999999999999999999999999999"
sha10="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
sha11="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

printf '%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n%s\t%s\n' \
  "$sha01" "chore(deps): bump alpine" \
  "$sha02" "perf(db): index task runs" \
  "$sha03" "feat!: drop legacy v0 token" \
  "$sha04" "fix(web): keep sidebar scroll (UPM-102)" \
  "$sha05" "Merge pull request #12 from upmo-ai/init" \
  "$sha06" "feat(api): add webhooks (UPM-101)" \
  "$sha07" "feat: support dark theme" \
  "$sha08" "fix(web)!: require csrf header" \
  "$sha09" "fix: handle empty body" \
  "$sha10" "perf: reuse connection pool" \
  "$sha11" "docs: add install guide" \
  | sh "$rel" changelog upmo-ai/upmo v0.1.0 v0.2.0 > "$tmp/changelog-mixed.got"

cat > "$tmp/changelog-mixed.want" <<'EOF'
### Breaking changes

- drop legacy v0 token ([3333333](https://github.com/upmo-ai/upmo/commit/3333333333333333333333333333333333333333))
- web: require csrf header ([8888888](https://github.com/upmo-ai/upmo/commit/8888888888888888888888888888888888888888))

### Features

- api: add webhooks (UPM-101) ([6666666](https://github.com/upmo-ai/upmo/commit/6666666666666666666666666666666666666666))
- support dark theme ([7777777](https://github.com/upmo-ai/upmo/commit/7777777777777777777777777777777777777777))

### Fixes

- web: keep sidebar scroll (UPM-102) ([4444444](https://github.com/upmo-ai/upmo/commit/4444444444444444444444444444444444444444))
- handle empty body ([9999999](https://github.com/upmo-ai/upmo/commit/9999999999999999999999999999999999999999))

### Performance

- db: index task runs ([2222222](https://github.com/upmo-ai/upmo/commit/2222222222222222222222222222222222222222))
- reuse connection pool ([aaaaaaa](https://github.com/upmo-ai/upmo/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa))

### Other

- deps: bump alpine ([1111111](https://github.com/upmo-ai/upmo/commit/1111111111111111111111111111111111111111))
- Merge pull request #12 from upmo-ai/init ([5555555](https://github.com/upmo-ai/upmo/commit/5555555555555555555555555555555555555555))
- add install guide ([bbbbbbb](https://github.com/upmo-ai/upmo/commit/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb))

Full changelog: https://github.com/upmo-ai/upmo/compare/v0.1.0...v0.2.0
EOF

diff -u "$tmp/changelog-mixed.want" "$tmp/changelog-mixed.got"

# empty sections omitted
printf '%s\t%s\n' "$sha06" "feat(api): add webhooks (UPM-101)" \
  | sh "$rel" changelog upmo-ai/upmo v0.1.0 v0.1.1 > "$tmp/changelog-feat-only.got"
cat > "$tmp/changelog-feat-only.want" <<'EOF'
### Features

- api: add webhooks (UPM-101) ([6666666](https://github.com/upmo-ai/upmo/commit/6666666666666666666666666666666666666666))

Full changelog: https://github.com/upmo-ai/upmo/compare/v0.1.0...v0.1.1
EOF
diff -u "$tmp/changelog-feat-only.want" "$tmp/changelog-feat-only.got"

# empty range with previous tag
printf '' | sh "$rel" changelog upmo-ai/upmo v0.1.0 v0.1.1 > "$tmp/changelog-empty.got"
cat > "$tmp/changelog-empty.want" <<'EOF'
No changes.

Full changelog: https://github.com/upmo-ai/upmo/compare/v0.1.0...v0.1.1
EOF
diff -u "$tmp/changelog-empty.want" "$tmp/changelog-empty.got"

# first release ignores stdin
printf '%s\t%s\n' "$sha06" "feat(api): ignored" \
  | sh "$rel" changelog upmo-ai/upmo - v0.1.0 > "$tmp/changelog-first.got"
cat > "$tmp/changelog-first.want" <<'EOF'
First release.
EOF
diff -u "$tmp/changelog-first.want" "$tmp/changelog-first.got"

# invalid inputs exit non-zero
for bad_line in \
  "0123456	feat: short sha" \
  "0123456789ABCDEF0123456789abcdef01234567	feat: upper hex" \
  "0123456789abcdef0123456789abcdef0123456g	feat: bad char" \
  "no-tab-separator"; do
  if printf '%s\n' "$bad_line" | sh "$rel" changelog upmo-ai/upmo v0.1.0 v0.1.1 >/dev/null 2>&1; then
    echo "invalid changelog line passed: $bad_line" >&2
    exit 1
  fi
done

if printf '' | sh "$rel" changelog "" v0.1.0 v0.1.1 >/dev/null 2>&1; then
  echo "empty repo should fail" >&2
  exit 1
fi
if printf '' | sh "$rel" changelog upmo-ai/upmo "" v0.1.1 >/dev/null 2>&1; then
  echo "empty prev should fail" >&2
  exit 1
fi
if printf '' | sh "$rel" changelog upmo-ai/upmo v0.1.0 "" >/dev/null 2>&1; then
  echo "empty version should fail" >&2
  exit 1
fi
