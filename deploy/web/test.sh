#!/bin/sh
set -eu

cd "$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)"

tag="upmo/web:test-$$"
net="upmo-web-test-net-$$"
vol="upmo-web-test-vol-$$"
ca_vol="upmo-web-test-ca-$$"
sink="upmo-web-test-sink-$$"
stub="upmo-web-test-stub-$$"
holder="upmo-web-test-holder-$$"
web="upmo-web-test-web-$$"
web_trusted="upmo-web-test-web-trusted-$$"
web_noca="upmo-web-test-web-noca-$$"
web_bad_semi="upmo-web-test-web-bad-semi-$$"
web_bad_ip="upmo-web-test-web-bad-ip-$$"
web_tls="upmo-web-test-web-tls-$$"
web_bad_tls="upmo-web-test-web-bad-tls-$$"
tls_vol="upmo-web-test-tls-$$"

nginx_img="nginxinc/nginx-unprivileged:1.31.7-alpine@sha256:b5047b9b76845eac124358373c6852377c52e4b05834a47647e955dd91cb8f1e"
helper_img="mcr.microsoft.com/playwright:v1.65.2-noble@sha256:d25b33f3d4d72b7cdc149823ebe8ced8df5d9cd2ceb543cfc92e1bfac071d2e5"

cleanup() {
  docker rm -f "$sink" "$stub" "$holder" "$web" "$web_trusted" "$web_noca" "$web_bad_semi" "$web_bad_ip" "$web_tls" "$web_bad_tls" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
  docker volume rm "$vol" "$ca_vol" "$tls_vol" >/dev/null 2>&1 || true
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

# Start an HTTP upload sink that counts exact bytes received.
docker run -d --name "$sink" \
  --network "$net" --network-alias upload-sink \
  --entrypoint node "$helper_img" \
  -e '
    const http = require("http");
    const srv = http.createServer((req, res) => {
      let bytes = 0;
      req.on("data", (chunk) => { bytes += chunk.length; });
      req.on("end", () => {
        res.writeHead(200, { "Content-Type": "text/plain" });
        res.end(String(bytes));
      });
      req.on("error", () => res.destroy());
    });
    srv.listen(8081, "0.0.0.0", () => console.log("READY"));
  ' >/dev/null

deadline=$(($(date +%s) + 60))
sink_ready=0
while [ "$(date +%s)" -lt "$deadline" ]; do
  if docker logs "$sink" 2>&1 | grep -q "READY"; then
    sink_ready=1
    break
  fi
  sleep 1
done
if [ "$sink_ready" -ne 1 ]; then
  echo "timed out waiting for upload-sink" >&2
  docker logs "$sink" >&2 || true
  exit 1
fi

# Generate CA1, CA2, and three leaves (good, wrong-CA, wrong-name) plus stub nginx configs.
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
    extra_ssl=${5:-"ssl_protocols TLSv1.3;"}
    openssl genrsa -out "/work/stub/$name.key" 2048 2>/dev/null
    openssl req -new -key "/work/stub/$name.key" -subj "/CN=$cn" -out "/work/stub/$name.csr"
    printf "subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n" "$cn" > "/work/stub/$name.ext"
    openssl x509 -req -in "/work/stub/$name.csr" -CA "$ca_crt" -CAkey "$ca_key" -CAcreateserial \
      -out "/work/stub/$name.crt" -days 2 -sha256 -extfile "/work/stub/$name.ext" 2>/dev/null
    openssl x509 -in "/work/stub/$name.crt" -noout -fingerprint -sha256 > "/work/stub/$name.fp"
    cat > "/work/stub/nginx.$name.conf" <<EOF
server {
    listen 8080 ssl;
    ssl_certificate /tmp/stub/$name.crt;
    ssl_certificate_key /tmp/stub/$name.key;
    $extra_ssl

    location = /version {
        default_type application/json;
        return 200 '\''{"version":"v9.9.9"}'\'';
    }
    location = /healthz {
        default_type text/plain;
        return 200 '\''ok'\'';
    }
    location = /readyz {
        default_type text/plain;
        return 200 '\''ready'\'';
    }
    location = /api/version {
        default_type application/json;
        return 200 '\''{"version":"v9.9.9"}'\'';
    }
    location = /api/echo {
        default_type text/plain;
        return 200 '\''\$http_x_forwarded_for'\'';
    }
    location = /api/echo-headers {
        default_type text/plain;
        return 200 '\''xfh=\$http_x_forwarded_host;xfp=\$http_x_forwarded_proto'\'';
    }
    location = /api/upload-probe {
        client_max_body_size 64m;
        proxy_request_buffering off;
        proxy_pass http://upload-sink:8081;
    }
}
EOF
  }

  make_leaf good brain /work/tls/ca.crt /work/tls/ca1.key
  make_leaf wrong_ca brain /work/tls/ca2.crt /work/tls/ca2.key
  make_leaf wrong_name other /work/tls/ca.crt /work/tls/ca1.key
  make_leaf classical_only brain /work/tls/ca.crt /work/tls/ca1.key "ssl_protocols TLSv1.3; ssl_conf_command Groups X25519;"
  make_leaf tls12_only brain /work/tls/ca.crt /work/tls/ca1.key "ssl_protocols TLSv1.2;"
  chmod 0644 /work/tls/ca.crt /work/stub/*
'

wait_stub_fp() {
  leaf=$1
  want_fp=$(docker run --rm -v "$vol:/work:ro" --entrypoint cat "$helper_img" "/work/stub/$leaf.fp")
  deadline=$(($(date +%s) + 60))
  got_fp=""
  while :; do
    rem=$((deadline - $(date +%s)))
    if [ "$rem" -le 0 ]; then
      break
    fi
    got_fp=$(docker run --rm --network "$net" --entrypoint sh "$helper_img" -c \
      "timeout \"$rem\" openssl s_client -connect brain:8080 -servername brain </dev/null 2>/dev/null | openssl x509 -noout -fingerprint -sha256 2>/dev/null || true")
    if [ "$got_fp" = "$want_fp" ]; then
      return 0
    fi
    sleep 1
  done
  echo "timed out waiting for stub leaf $leaf fingerprint ($want_fp), last got ($got_fp)" >&2
  exit 1
}

start_stub() {
  leaf=$1
  docker rm -f "$stub" >/dev/null 2>&1 || true
  docker run -d --name "$stub" \
    --network "$net" --network-alias brain \
    -v "$vol:/work:ro" \
    "$nginx_img" \
    sh -c "cp -r /work/stub /tmp/stub && cp /tmp/stub/nginx.$leaf.conf /etc/nginx/conf.d/default.conf && exec nginx -g 'daemon off;'" >/dev/null
  wait_stub_fp "$leaf"
}

reload_stub() {
  leaf=$1
  before_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$stub")
  docker exec "$stub" sh -c "cp /tmp/stub/nginx.$leaf.conf /etc/nginx/conf.d/default.conf && nginx -s reload"
  wait_stub_fp "$leaf"
  after_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$stub")
  if [ -z "$before_ip" ] || [ "$before_ip" != "$after_ip" ]; then
    echo "stub IP changed across reload (before=$before_ip, after=$after_ip)" >&2
    exit 1
  fi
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

wait_container_exit_nonzero() {
  cname=$1
  deadline=$(($(date +%s) + 60))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    running=$(docker inspect -f '{{.State.Running}}' "$cname")
    if [ "$running" = "false" ]; then
      break
    fi
    sleep 1
  done
  running=$(docker inspect -f '{{.State.Running}}' "$cname")
  if [ "$running" != "false" ]; then
    echo "container $cname did not exit within 60s" >&2
    docker logs "$cname" >&2 || true
    exit 1
  fi
  exit_code=$(docker inspect -f '{{.State.ExitCode}}' "$cname")
  if [ "$exit_code" -eq 0 ]; then
    echo "container $cname exited 0, expected nonzero" >&2
    docker logs "$cname" >&2 || true
    exit 1
  fi
}

check_verify_error() {
  leaf=$1
  want_err=$2
  before_lines=$(docker logs "$web" 2>&1 | wc -l | tr -d ' ')
  out=$(docker run --rm --network "$net" --entrypoint sh "$helper_img" -c '
    set -eu
    code=$(curl -sS --max-time 30 -o /tmp/body -w "%{http_code}" "http://'"$web"':8080/version")
    body=$(cat /tmp/body)
    printf "%s\n%s\n" "$code" "$body"
  ')
  code=$(printf '%s\n' "$out" | head -n 1)
  body=$(printf '%s\n' "$out" | tail -n +2)
  deadline=$(($(date +%s) + 10))
  matched=0
  while [ "$(date +%s)" -lt "$deadline" ]; do
    new_logs=$(docker logs "$web" 2>&1 | tail -n +"$((before_lines + 1))")
    if printf '%s\n' "$new_logs" | grep -Fq "$want_err"; then
      matched=1
      break
    fi
    sleep 1
  done
  if [ "$matched" -ne 1 ]; then
    echo "$leaf error log missing [$want_err] (status=$code); got:" >&2
    docker logs "$web" 2>&1 | tail -n +"$((before_lines + 1))" >&2
    exit 1
  fi
  if [ "$code" != "502" ]; then
    echo "$leaf /version status: got $code, want 502" >&2
    exit 1
  fi
  if [ "$body" = '{"version":"v9.9.9"}' ]; then
    echo "$leaf /version returned stub body" >&2
    exit 1
  fi
}

start_stub good

docker run -d --name "$web" \
  --network "$net" \
  -v "$ca_vol:/etc/upmo/tls:ro" \
  "$tag" >/dev/null

wait_web_ready "$web"

# Good leaf: proxied paths, SPA fallback, document headers, untrusted X-Forwarded-For, stripped forwarded headers, and uploads.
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

  client_ip=$(hostname -I | awk "{print \$1}")
  if [ -z "$client_ip" ] || [ "$client_ip" = "203.0.113.7" ]; then
    echo "unexpected client container IP: [$client_ip]" >&2
    exit 1
  fi
  echo_default=$(curl -fsS --max-time 30 -H "X-Forwarded-For: 203.0.113.7" "$base/api/echo")
  if [ "$echo_default" != "$client_ip" ]; then
    echo "untrusted client X-Forwarded-For: got [$echo_default], want [$client_ip]" >&2
    exit 1
  fi

  echo_headers=$(curl -fsS --max-time 30 -H "X-Forwarded-Host: evil.example" -H "X-Forwarded-Proto: https" "$base/api/echo-headers")
  if [ "$echo_headers" != "xfh=;xfp=" ]; then
    echo "forwarded headers leaked on untrusted request: [$echo_headers]" >&2
    exit 1
  fi

  dd if=/dev/zero bs=1048576 count=2 of=/tmp/body2m 2>/dev/null
  probe2_code=$(curl -sS --max-time 30 -o /tmp/probe2_body -w "%{http_code}" -X POST --data-binary @/tmp/body2m "$base/api/upload-probe")
  probe2_body=$(cat /tmp/probe2_body)
  if [ "$probe2_code" != "200" ] || [ "$probe2_body" != "2097152" ]; then
    echo "/api/upload-probe 2 MiB POST: status=$probe2_code body=[$probe2_body], want 200 2097152" >&2
    exit 1
  fi

  dd if=/dev/zero bs=1048576 count=50 of=/tmp/body50m 2>/dev/null
  probe50_code=$(curl -sS --max-time 60 -o /tmp/probe50_body -w "%{http_code}" -X POST --data-binary @/tmp/body50m "$base/api/upload-probe")
  probe50_body=$(cat /tmp/probe50_body)
  if [ "$probe50_code" = "413" ]; then
    echo "/api/upload-probe 50 MiB POST returned 413" >&2
    exit 1
  fi
  if [ "$probe50_code" != "200" ] || [ "$probe50_body" != "52428800" ]; then
    echo "/api/upload-probe 50 MiB POST: status=$probe50_code body=[$probe50_body], want 200 52428800" >&2
    exit 1
  fi
'

# Wrong-CA and wrong-name leaves: keep stub IP fixed across certificate swaps and assert nginx's TLS verify error.
reload_stub wrong_ca
check_verify_error wrong_ca "upstream SSL certificate verify error:"

reload_stub wrong_name
check_verify_error wrong_name 'upstream SSL certificate does not match "brain"'

reload_stub classical_only
check_verify_error classical_only "SSL_do_handshake() failed"

reload_stub tls12_only
check_verify_error tls12_only "SSL_do_handshake() failed"

# Request-time DNS resolution: restart the stub so it gets a new address, /version still answers.
old_stub_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$stub")
if [ -z "$old_stub_ip" ]; then
  echo "failed to read initial stub IP" >&2
  exit 1
fi
docker rm -f "$stub" >/dev/null
docker run -d --name "$holder" --network "$net" --entrypoint sh "$nginx_img" -c "sleep 120" >/dev/null
start_stub good
new_stub_ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$net\").IPAddress}}" "$stub")
if [ -z "$new_stub_ip" ] || [ "$new_stub_ip" = "$old_stub_ip" ]; then
  echo "stub did not get a new IP address (old=$old_stub_ip, new=$new_stub_ip)" >&2
  exit 1
fi
deadline=$(($(date +%s) + 60))
dns_ok=0
while :; do
  rem=$((deadline - $(date +%s)))
  if [ "$rem" -le 0 ]; then
    break
  fi
  got=$(docker run --rm --network "$net" --entrypoint curl "$helper_img" -fsS --max-time 5 "http://$web:8080/version" 2>/dev/null || true)
  if [ "$got" = '{"version":"v9.9.9"}' ]; then
    dns_ok=1
    break
  fi
  sleep 1
done
if [ "$dns_ok" -ne 1 ]; then
  echo "timed out waiting for /version after stub moved from $old_stub_ip to $new_stub_ip" >&2
  docker logs "$web" >&2 || true
  exit 1
fi
docker rm -f "$holder" >/dev/null

# Missing CA file: web image exits nonzero within 60 s.
docker run -d --name "$web_noca" "$tag" >/dev/null
wait_container_exit_nonzero "$web_noca"

# Invalid UPMO_WEB_TRUSTED_PROXIES values: container exits nonzero before nginx starts.
check_invalid_proxy_container() {
  cname=$1
  val=$2
  bad_item=$3
  docker run -d --name "$cname" -e "UPMO_WEB_TRUSTED_PROXIES=$val" -v "$ca_vol:/etc/upmo/tls:ro" "$tag" >/dev/null
  wait_container_exit_nonzero "$cname"
  logs=$(docker logs "$cname" 2>&1)
  if ! printf '%s\n' "$logs" | grep -Fq "$bad_item"; then
    echo "$cname logs missing bad item [$bad_item]: $logs" >&2
    exit 1
  fi
  if printf '%s\n' "$logs" | grep -Fq "nginx: [emerg]"; then
    echo "$cname reached nginx instead of failing in real-ip script: $logs" >&2
    exit 1
  fi
}

check_invalid_proxy_container "$web_bad_semi" "127.0.0.1/32; return 200" "127.0.0.1/32;"
check_invalid_proxy_container "$web_bad_ip" "300.1.1.1" "300.1.1.1"

if docker run --rm -e "UPMO_WEB_TRUSTED_PROXIES=127.0.0.1/32;" --entrypoint /docker-entrypoint.d/40-upmo-real-ip.sh "$tag" >/dev/null 2>&1; then
  echo "real-ip script accepted semicolon in 127.0.0.1/32;" >&2
  exit 1
fi
if docker run --rm -e "UPMO_WEB_TRUSTED_PROXIES=" --entrypoint /docker-entrypoint.d/40-upmo-real-ip.sh "$tag" >/dev/null 2>&1; then
  echo "real-ip script accepted empty UPMO_WEB_TRUSTED_PROXIES" >&2
  exit 1
fi

# Trusted proxy forwarding: two items (subnet and 10.0.0.0/8), comma and space separated.
docker run -d --name "$web_trusted" \
  --network "$net" \
  -e "UPMO_WEB_TRUSTED_PROXIES=$subnet, 10.0.0.0/8" \
  -v "$ca_vol:/etc/upmo/tls:ro" \
  "$tag" >/dev/null

wait_web_ready "$web_trusted"
docker run --rm --network "$net" --entrypoint sh "$helper_img" -c '
  set -eu
  base="http://'"$web_trusted"':8080"
  echo_trusted=$(curl -fsS --max-time 30 -H "X-Forwarded-For: 203.0.113.7" "$base/api/echo")
  if [ "$echo_trusted" != "203.0.113.7" ]; then
    echo "trusted client X-Forwarded-For: got [$echo_trusted], want [203.0.113.7]" >&2
    exit 1
  fi
  echo_headers=$(curl -fsS --max-time 30 -H "X-Forwarded-Host: evil.example" -H "X-Forwarded-Proto: https" "$base/api/echo-headers")
  if [ "$echo_headers" != "xfh=;xfp=" ]; then
    echo "forwarded headers leaked on trusted request: [$echo_headers]" >&2
    exit 1
  fi
'

# Native TLS 1.3 on web. tls_vol holds what deploy mounts at /etc/upmo/tls:
# the CA, and web's own leaf for DNS:web signed by it. ca2.crt is another CA,
# for the client side of the wrong-CA check.
docker volume create "$tls_vol" >/dev/null
docker run --rm -v "$vol:/work:ro" -v "$tls_vol:/tls" --entrypoint sh "$helper_img" -c '
  set -eu
  umask 022
  cp /work/tls/ca.crt /tls/ca.crt
  cp /work/tls/ca2.crt /tls/ca2.crt
  openssl genrsa -out /tls/server.key 2048 2>/dev/null
  openssl req -new -key /tls/server.key -subj "/CN=web" -out /tmp/web.csr
  printf "subjectAltName=DNS:web\nextendedKeyUsage=serverAuth\n" > /tmp/web.ext
  openssl x509 -req -in /tmp/web.csr -CA /work/tls/ca.crt -CAkey /work/tls/ca1.key \
    -CAserial /tmp/ca.srl -CAcreateserial -out /tls/server.crt -days 2 -sha256 -extfile /tmp/web.ext 2>/dev/null
  chmod 0644 /tls/*
'

docker run -d --name "$web_tls" \
  --network "$net" --network-alias web \
  -e UPMO_ENV=production \
  -e UPMO_TLS_CERT_FILE=/etc/upmo/tls/server.crt \
  -e UPMO_TLS_KEY_FILE=/etc/upmo/tls/server.key \
  -v "$tls_vol:/etc/upmo/tls:ro" \
  "$tag" >/dev/null

# The Compose healthcheck, run the way Compose runs it.
healthcheck() {
  docker exec "$web_tls" curl -fsS --noproxy '*' --cacert /etc/upmo/tls/ca.crt --resolve web:8080:127.0.0.1 https://web:8080/healthz
}
deadline=$(($(date +%s) + 60))
until [ "$(healthcheck 2>/dev/null || true)" = "ok" ]; do
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "timed out waiting for the TLS healthcheck" >&2
    docker logs "$web_tls" >&2 || true
    exit 1
  fi
  sleep 1
done
if [ "$(healthcheck)" != "ok" ]; then
  echo "TLS healthcheck did not answer ok" >&2
  exit 1
fi

# tls_probe IMAGE CURL_ARGS...: runs curl from IMAGE on the test network with
# tls_vol at /tls, and prints its verbose log and the final status line.
tls_probe() {
  img=$1
  shift
  docker run --rm --network "$net" -v "$tls_vol:/tls:ro" --entrypoint curl "$img" \
    -sS -v --noproxy '*' --max-time 30 -o /dev/null -w 'status=%{http_code}\n' "$@" 2>&1
}

# check_tls_ok NAME GROUP IMAGE CURL_ARGS...: the request answers 200 over
# TLS 1.3 with key exchange GROUP.
check_tls_ok() {
  name=$1
  group=$2
  shift 2
  out=$(tls_probe "$@") || { echo "$name: curl failed: $out" >&2; exit 1; }
  if ! printf '%s\n' "$out" | grep -Fxq "status=200" ||
    ! printf '%s\n' "$out" | grep -Fq "SSL connection using TLSv1.3 / " ||
    ! printf '%s\n' "$out" | grep -Fq " / $group / "; then
    echo "$name: want 200 over TLSv1.3 with $group, got:" >&2
    printf '%s\n' "$out" >&2
    exit 1
  fi
}

# check_tls_refused NAME WANT IMAGE CURL_ARGS...: curl fails and logs WANT,
# so web never answered.
check_tls_refused() {
  name=$1
  want=$2
  shift 2
  if out=$(tls_probe "$@"); then
    echo "$name: curl succeeded, want a refusal: $out" >&2
    exit 1
  fi
  if ! printf '%s\n' "$out" | grep -Fq "$want" || printf '%s\n' "$out" | grep -Fxq "status=200"; then
    echo "$name: want [$want], got:" >&2
    printf '%s\n' "$out" >&2
    exit 1
  fi
}

# The hybrid post-quantum group with a client that has it (curl on OpenSSL
# 3.5), and the X25519 fallback with one that does not (OpenSSL 3.0).
check_tls_ok "good leaf, X25519MLKEM768" X25519MLKEM768 "$nginx_img" --cacert /tls/ca.crt --curves X25519MLKEM768 https://web:8080/healthz
check_tls_ok "good leaf, X25519 fallback" X25519 "$helper_img" --cacert /tls/ca.crt https://web:8080/healthz
check_tls_refused "wrong CA" "SSL certificate problem" "$helper_img" --cacert /tls/ca2.crt https://web:8080/healthz
check_tls_refused "wrong SAN" "no alternative certificate subject name matches" "$helper_img" --cacert /tls/ca.crt "https://$web_tls:8080/healthz"
check_tls_refused "TLS 1.2" "alert protocol version" "$helper_img" --cacert /tls/ca.crt --tlsv1.2 --tls-max 1.2 https://web:8080/healthz
plain=$(docker run --rm --network "$net" --entrypoint curl "$helper_img" -sS --noproxy '*' --max-time 30 -o /dev/null -w '%{http_code}' http://web:8080/healthz)
if [ "$plain" != "400" ]; then
  echo "plain HTTP to the TLS listener: got $plain, want 400" >&2
  exit 1
fi

# check_tls_env_refused WANT DOCKER_RUN_ARGS...: web exits nonzero with WANT
# from 41-upmo-tls.sh before nginx starts.
check_tls_env_refused() {
  want=$1
  shift
  docker rm -f "$web_bad_tls" >/dev/null 2>&1 || true
  docker run -d --name "$web_bad_tls" -v "$tls_vol:/etc/upmo/tls:ro" "$@" "$tag" >/dev/null
  wait_container_exit_nonzero "$web_bad_tls"
  logs=$(docker logs "$web_bad_tls" 2>&1)
  if ! printf '%s\n' "$logs" | grep -Fq "41-upmo-tls.sh: $want"; then
    echo "$web_bad_tls logs missing [41-upmo-tls.sh: $want]: $logs" >&2
    exit 1
  fi
  if printf '%s\n' "$logs" | grep -Fq "nginx: [emerg]"; then
    echo "$web_bad_tls reached nginx instead of failing in the TLS script: $logs" >&2
    exit 1
  fi
  docker rm -f "$web_bad_tls" >/dev/null
}

check_tls_env_refused "set both UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE, or neither" \
  -e UPMO_TLS_CERT_FILE=/etc/upmo/tls/server.crt
check_tls_env_refused "set both UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE, or neither" \
  -e UPMO_ENV=production -e UPMO_TLS_KEY_FILE=/etc/upmo/tls/server.key
check_tls_env_refused "UPMO_ENV=production needs UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE" \
  -e UPMO_ENV=production
check_tls_env_refused "UPMO_TLS_CERT_FILE must be an absolute path" \
  -e UPMO_ENV=production -e "UPMO_TLS_CERT_FILE=/etc/upmo/tls/server.crt;ssl_verify_client off" -e UPMO_TLS_KEY_FILE=/etc/upmo/tls/server.key
check_tls_env_refused "UPMO_TLS_KEY_FILE must be an absolute path" \
  -e UPMO_ENV=production -e UPMO_TLS_CERT_FILE=/etc/upmo/tls/server.crt -e "UPMO_TLS_KEY_FILE=/etc/upmo/tls/server.key ssl"

# The same refusals straight from the script, for values a container
# environment is awkward to carry.
nl='
'
# shellcheck disable=SC2016 # a literal $ is one of the refused characters
for bad in "/etc/upmo/tls/server.crt${nl}listen 9090" '/etc/upmo/tls/$cert' "/etc/upmo/tls/server.crt'" '/etc/upmo/tls/server.crt"' '/etc/upmo/tls\server.crt' 'etc/upmo/tls/server.crt' /etc/upmo/tls /etc/upmo/tls/missing.crt; do
  if docker run --rm -v "$tls_vol:/etc/upmo/tls:ro" -e UPMO_ENV=production -e "UPMO_TLS_CERT_FILE=$bad" -e UPMO_TLS_KEY_FILE=/etc/upmo/tls/server.key \
    --entrypoint /docker-entrypoint.d/41-upmo-tls.sh "$tag" >/dev/null 2>&1; then
    echo "TLS script accepted UPMO_TLS_CERT_FILE [$bad]" >&2
    exit 1
  fi
done
if docker run --rm -e UPMO_ENV=staging --entrypoint /docker-entrypoint.d/41-upmo-tls.sh "$tag" >/dev/null 2>&1; then
  echo "TLS script accepted UPMO_ENV=staging" >&2
  exit 1
fi

# Development, and no UPMO_ENV at all, with no certificate: plain HTTP.
for env in UPMO_ENV=development UPMO_ENV=; do
  got=$(docker run --rm -e "$env" --entrypoint sh "$tag" -c '/docker-entrypoint.d/41-upmo-tls.sh && cat /etc/nginx/conf.d/listen.inc')
  if [ "$got" != "listen 8080;" ]; then
    echo "$env without certificates: listen.inc = [$got], want [listen 8080;]" >&2
    exit 1
  fi
done
