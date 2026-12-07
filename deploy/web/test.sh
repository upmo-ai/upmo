#!/bin/sh
set -eu

cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)"

tag="upmo/web:test-$$"
net="upmo-web-test-net-$$"
vol="upmo-web-test-vol-$$"
ca_vol="upmo-web-test-ca-$$"
stub="upmo-web-test-stub-$$"
web="upmo-web-test-web-$$"
web_trusted="upmo-web-test-web-trusted-$$"
web_noca="upmo-web-test-web-noca-$$"

caddy_img="caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0"
helper_img="mcr.microsoft.com/playwright:v1.65.2-noble@sha256:d25b33f3d4d72b7cdc149823ebe8ced8df5d9cd2ceb543cfc92e1bfac071d2e5"

cleanup() {
  docker rm -f "$stub" "$web" "$web_trusted" "$web_noca" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  docker volume rm "$vol" "$ca_vol" >/dev/null 2>&1 || true
  docker rmi -f "$tag" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

docker build \
  --build-arg "VITE_VERSION=v9.9.9-webtest" \
  -t "$tag" \
  -f deploy/web/Dockerfile \
  .

docker network create "$net" >/dev/null
subnet=$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' "$net")
if [ -z "$subnet" ]; then
  echo "failed to determine subnet for network $net" >&2
  exit 1
fi

docker volume create "$vol" >/dev/null
docker volume create "$ca_vol" >/dev/null

# Generate CA1, CA2, and three leaves (good, wrong-CA, wrong-name) plus stub Caddyfiles.
docker run --rm -v "$vol:/work" -v "$ca_vol:/ca" --entrypoint sh "$helper_img" -c '
  set -eu
  umask 022
  mkdir -p /work/tls /work/stub

  openssl genrsa -out /work/tls/ca1.key 2048 2>/dev/null
  openssl req -x509 -new -nodes -key /work/tls/ca1.key -sha256 -days 2 \
    -subj "/CN=Upmo Test CA 1" -out /work/tls/ca.crt
  cp /work/tls/ca.crt /ca/ca.crt
  chmod 0644 /ca/ca.crt

  openssl genrsa -out /work/tls/ca2.key 2048 2>/dev/null
  openssl req -x509 -new -nodes -key /work/tls/ca2.key -sha256 -days 2 \
    -subj "/CN=Upmo Test CA 2" -out /work/tls/ca2.crt

  make_leaf() {
    name=$1
    cn=$2
    ca_crt=$3
    ca_key=$4
    openssl genrsa -out "/work/stub/$name.key" 2048 2>/dev/null
    openssl req -new -key "/work/stub/$name.key" -subj "/CN=$cn" -out "/work/stub/$name.csr"
    printf "subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n" "$cn" > "/work/stub/$name.ext"
    openssl x509 -req -in "/work/stub/$name.csr" -CA "$ca_crt" -CAkey "$ca_key" -CAcreateserial \
      -out "/work/stub/$name.crt" -days 2 -sha256 -extfile "/work/stub/$name.ext" 2>/dev/null
    openssl x509 -in "/work/stub/$name.crt" -noout -fingerprint -sha256 > "/work/stub/$name.fp"
    cat > "/work/stub/Caddyfile.$name" <<EOF
{
	auto_https off
	admin off
}

:8444 {
	tls /stub/$name.crt /stub/$name.key
	handle /version {
		respond "{\"version\":\"v9.9.9\"}" 200
	}
	handle /healthz {
		respond "ok" 200
	}
	handle /readyz {
		respond "ready" 200
	}
	handle /api/version {
		respond "{\"version\":\"v9.9.9\"}" 200
	}
	handle /api/echo {
		respond "{http.request.header.X-Forwarded-For}" 200
	}
}
EOF
  }

  make_leaf good brain /work/tls/ca.crt /work/tls/ca1.key
  make_leaf wrong_ca brain /work/tls/ca2.crt /work/tls/ca2.key
  make_leaf wrong_name other /work/tls/ca.crt /work/tls/ca1.key
  chmod 0644 /work/tls/ca.crt /work/stub/*
'

start_stub() {
  leaf=$1
  docker rm -f "$stub" >/dev/null 2>&1 || true
  docker run -d --name "$stub" \
    --network "$net" --network-alias brain \
    -v "$vol:/work:ro" \
    "$caddy_img" \
    sh -c "cp -r /work/stub /stub && exec caddy run --config /stub/Caddyfile.$leaf --adapter caddyfile" >/dev/null

  want_fp=$(docker run --rm -v "$vol:/work:ro" --entrypoint cat "$helper_img" "/work/stub/$leaf.fp")
  deadline=$(($(date +%s) + 60))
  got_fp=""
  while :; do
    rem=$((deadline - $(date +%s)))
    if [ "$rem" -le 0 ]; then
      break
    fi
    got_fp=$(docker run --rm --network "$net" --entrypoint sh "$helper_img" -c \
      "timeout \"$rem\" openssl s_client -connect brain:8444 -servername brain </dev/null 2>/dev/null | openssl x509 -noout -fingerprint -sha256 2>/dev/null || true")
    if [ "$got_fp" = "$want_fp" ]; then
      return 0
    fi
    sleep 1
  done
  echo "timed out waiting for stub leaf $leaf fingerprint ($want_fp), last got ($got_fp)" >&2
  exit 1
}

wait_web_ready() {
  host=$1
  deadline=$(($(date +%s) + 60))
  while :; do
    rem=$((deadline - $(date +%s)))
    if [ "$rem" -le 0 ]; then
      break
    fi
    if docker run --rm --network "$net" --entrypoint curl "$helper_img" -fsS --max-time "$rem" -o /dev/null "http://$host:8080/"; then
      return 0
    fi
    sleep 1
  done
  echo "timed out waiting for http://$host:8080/" >&2
  docker logs "$host" >&2 || true
  exit 1
}

start_stub good

docker run -d --name "$web" \
  --network "$net" \
  -v "$ca_vol:/etc/upmo/tls:ro" \
  "$tag" >/dev/null

wait_web_ready "$web"

# Good leaf: proxied paths, SPA fallback, document headers, and default untrusted X-Forwarded-For.
docker run --rm --network "$net" --entrypoint sh "$helper_img" -c '
  set -eu
  base="http://'"$web"':8080"

  check_body() {
    path=$1
    want=$2
    got=$(curl -fsS --max-time 30 "$base$path")
    if [ "$got" != "$want" ]; then
      echo "$path: got $got, want $want" >&2
      exit 1
    fi
  }

  check_body /version "{\"version\":\"v9.9.9\"}"
  check_body /healthz "ok"
  check_body /readyz "ready"
  check_body /api/version "{\"version\":\"v9.9.9\"}"

  index_body=$(curl -fsS --max-time 30 "$base/index.html")
  fallback_body=$(curl -fsS --max-time 30 "$base/no/such/page")
  if [ "$fallback_body" != "$index_body" ]; then
    echo "/no/such/page did not match /index.html" >&2
    exit 1
  fi
  case "$index_body" in
    *"<!doctype html>"*|*"<!DOCTYPE html>"*) ;;
    *) echo "index.html does not look like HTML" >&2; exit 1 ;;
  esac

  headers=$(curl -fsS --max-time 30 -D - -o /dev/null "$base/" | tr -d "\r")
  check_header() {
    name=$1
    want=$2
    got=$(printf "%s\n" "$headers" | awk -v k="$name:" "BEGIN{IGNORECASE=1} tolower(\$1)==tolower(k) {sub(/^[^:]+:[[:space:]]*/, \"\"); print; exit}")
    if [ "$got" != "$want" ]; then
      echo "header $name: got [$got], want [$want]" >&2
      exit 1
    fi
  }

  want_csp="default-src '\''self'\''; script-src '\''self'\''; style-src '\''self'\''; style-src-elem '\''self'\'' '\''unsafe-inline'\''; style-src-attr '\''unsafe-inline'\''; font-src '\''self'\''; img-src '\''self'\'' data:; connect-src '\''self'\''; worker-src '\''self'\'' blob:; frame-src '\''self'\'' about:; frame-ancestors '\''none'\''; object-src '\''none'\''; base-uri '\''self'\''; form-action '\''self'\''"
  check_header "Content-Security-Policy" "$want_csp"
  check_header "Strict-Transport-Security" "max-age=15552000"
  check_header "X-Content-Type-Options" "nosniff"
  check_header "X-Frame-Options" "DENY"
  check_header "Referrer-Policy" "strict-origin-when-cross-origin"
  check_header "Permissions-Policy" "camera=(), microphone=(), geolocation=(), payment=(), publickey-credentials-get=(self)"

  echo_default=$(curl -fsS --max-time 30 -H "X-Forwarded-For: 203.0.113.7" "$base/api/echo")
  case "$echo_default" in
    *203.0.113.7*)
      echo "untrusted client X-Forwarded-For leaked through: $echo_default" >&2
      exit 1
      ;;
  esac
'

# Wrong-CA leaf: /version returns 502 and not the stub body.
start_stub wrong_ca
docker run --rm --network "$net" --entrypoint sh "$helper_img" -c '
  set -eu
  code=$(curl -sS --max-time 30 -o /tmp/body -w "%{http_code}" "http://'"$web"':8080/version")
  body=$(cat /tmp/body)
  if [ "$code" != "502" ]; then
    echo "wrong-CA /version status: got $code, want 502" >&2
    exit 1
  fi
  if [ "$body" = "{\"version\":\"v9.9.9\"}" ]; then
    echo "wrong-CA /version returned stub body" >&2
    exit 1
  fi
'

# Wrong-name leaf: /version returns 502 and not the stub body.
start_stub wrong_name
docker run --rm --network "$net" --entrypoint sh "$helper_img" -c '
  set -eu
  code=$(curl -sS --max-time 30 -o /tmp/body -w "%{http_code}" "http://'"$web"':8080/version")
  body=$(cat /tmp/body)
  if [ "$code" != "502" ]; then
    echo "wrong-name /version status: got $code, want 502" >&2
    exit 1
  fi
  if [ "$body" = "{\"version\":\"v9.9.9\"}" ]; then
    echo "wrong-name /version returned stub body" >&2
    exit 1
  fi
'

# Missing CA file: web image exits nonzero within 60 s.
docker run -d --name "$web_noca" "$tag" >/dev/null
deadline=$(($(date +%s) + 60))
while [ "$(date +%s)" -lt "$deadline" ]; do
  running=$(docker inspect -f '{{.State.Running}}' "$web_noca")
  if [ "$running" = "false" ]; then
    break
  fi
  sleep 1
done
running=$(docker inspect -f '{{.State.Running}}' "$web_noca")
if [ "$running" != "false" ]; then
  echo "web container without CA did not exit within 60s" >&2
  exit 1
fi
exit_code=$(docker inspect -f '{{.State.ExitCode}}' "$web_noca")
if [ "$exit_code" -eq 0 ]; then
  echo "web container without CA exited 0, expected nonzero" >&2
  exit 1
fi

# Trusted proxy forwarding: with UPMO_WEB_TRUSTED_PROXIES set to network subnet, X-Forwarded-For reaches upstream.
start_stub good
docker run -d --name "$web_trusted" \
  --network "$net" \
  -e "UPMO_WEB_TRUSTED_PROXIES=$subnet" \
  -v "$ca_vol:/etc/upmo/tls:ro" \
  "$tag" >/dev/null

wait_web_ready "$web_trusted"
docker run --rm --network "$net" --entrypoint sh "$helper_img" -c '
  set -eu
  echo_trusted=$(curl -fsS --max-time 30 -H "X-Forwarded-For: 203.0.113.7" "http://'"$web_trusted"':8080/api/echo")
  case "$echo_trusted" in
    *203.0.113.7*) ;;
    *)
      echo "trusted client X-Forwarded-For did not reach upstream: $echo_trusted" >&2
      exit 1
      ;;
  esac
'
