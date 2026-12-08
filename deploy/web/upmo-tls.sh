#!/bin/sh
# Writes the listen directive the server block includes. With
# UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE set, web serves TLS 1.3 only,
# preferring the hybrid post-quantum group. With neither set it serves plain
# HTTP, which UPMO_ENV=production refuses. Anything else stops the container
# before nginx starts.
set -eu

me=$(basename "$0")
out_file="/etc/nginx/conf.d/listen.inc"

fail() {
    printf '%s: %s\n' "$me" "$1" >&2
    exit 1
}

env=$(printf '%s' "${UPMO_ENV:-}" | tr -d ' \t\r\n' | tr '[:upper:]' '[:lower:]')
case $env in
    "" | development | production) ;;
    *) fail "UPMO_ENV must be production or development" ;;
esac

# check_file NAME VALUE: the variable NAME holds VALUE, an absolute path of
# only safe characters, so it cannot break out of the nginx directive, that
# names a readable regular file. awk reads the variable itself, so the match
# covers the whole value, newlines included.
check_file() {
    if ! awk -v name="$1" 'BEGIN { exit !(ENVIRON[name] ~ /^\/[A-Za-z0-9._\/-]+$/) }'; then
        fail "$1 must be an absolute path of letters, digits and . _ / -"
    fi
    if [ ! -f "$2" ] || [ ! -r "$2" ]; then
        fail "$1 must name a readable regular file"
    fi
}

cert=${UPMO_TLS_CERT_FILE:-}
key=${UPMO_TLS_KEY_FILE:-}
tmp="$out_file.tmp"
if [ -n "$cert" ] || [ -n "$key" ]; then
    if [ -z "$cert" ] || [ -z "$key" ]; then
        fail "set both UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE, or neither"
    fi
    check_file UPMO_TLS_CERT_FILE "$cert"
    check_file UPMO_TLS_KEY_FILE "$key"
    printf '%s\n' \
        "listen 8080 ssl;" \
        "ssl_certificate $cert;" \
        "ssl_certificate_key $key;" \
        "ssl_protocols TLSv1.3;" \
        "ssl_conf_command Groups X25519MLKEM768:X25519;" > "$tmp"
elif [ "$env" = production ]; then
    fail "UPMO_ENV=production needs UPMO_TLS_CERT_FILE and UPMO_TLS_KEY_FILE"
else
    printf '%s\n' "listen 8080;" > "$tmp"
fi
mv -f "$tmp" "$out_file"
