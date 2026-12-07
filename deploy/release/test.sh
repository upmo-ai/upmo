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
