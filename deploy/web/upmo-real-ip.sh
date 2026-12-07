#!/bin/sh
set -eu

me=$(basename "$0")
out_file="/etc/nginx/conf.d/real-ip.conf"

awk -v me="$me" -v out_file="$out_file" '
function is_ipv4(s,    n, a, i) {
    if (s !~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/) return 0
    n = split(s, a, ".")
    if (n != 4) return 0
    for (i = 1; i <= 4; i++) {
        if (a[i] !~ /^(0|[1-9][0-9]*)$/) return 0
        if ((a[i] + 0) > 255) return 0
    }
    return 1
}

function count_v6_groups(part, allow_v4,    n, a, i, total) {
    if (part == "") return 0
    if (part ~ /^:/ || part ~ /:$/) return -1
    n = split(part, a, ":")
    total = 0
    for (i = 1; i <= n; i++) {
        if (a[i] == "") return -1
        if (index(a[i], ".") > 0) {
            if (!allow_v4 || i != n || !is_ipv4(a[i])) return -1
            total += 2
        } else {
            if (a[i] !~ /^[0-9a-fA-F]+$/ || length(a[i]) > 4) return -1
            total += 1
        }
    }
    return total
}

function is_ipv6(s,    idx, left, right, lc, rc) {
    if (index(s, ":") == 0) return 0
    if (s !~ /^[0-9a-fA-F:.]+$/) return 0
    if (index(s, ":::") > 0) return 0
    idx = index(s, "::")
    if (idx == 0) {
        lc = count_v6_groups(s, 1)
        return (lc == 8)
    }
    left = substr(s, 1, idx - 1)
    right = substr(s, idx + 2)
    if (index(right, "::") > 0) return 0
    lc = count_v6_groups(left, 0)
    rc = count_v6_groups(right, 1)
    if (lc < 0 || rc < 0) return 0
    return ((lc + rc) < 8)
}

function is_valid_item(item,    slash, addr, prefix, max_prefix) {
    if (item == "") return 0
    slash = index(item, "/")
    if (slash == 0) {
        return is_ipv4(item) || is_ipv6(item)
    }
    addr = substr(item, 1, slash - 1)
    prefix = substr(item, slash + 1)
    if (index(prefix, "/") > 0) return 0
    if (prefix !~ /^(0|[1-9][0-9]*)$/) return 0
    if (is_ipv4(addr)) {
        max_prefix = 32
    } else if (is_ipv6(addr)) {
        max_prefix = 128
    } else {
        return 0
    }
    return ((prefix + 0) <= max_prefix)
}

BEGIN {
    raw = ENVIRON["UPMO_WEB_TRUSTED_PROXIES"]
    n = split(raw, items, /[ \t\r\n,]+/)
    out = ""
    count = 0
    for (i = 1; i <= n; i++) {
        item = items[i]
        if (item == "") continue
        if (!is_valid_item(item)) {
            printf "%s: invalid trusted proxy '\''%s'\''\n", me, item > "/dev/stderr"
            exit 1
        }
        out = out "set_real_ip_from " item ";\n"
        count++
    }
    if (count == 0) {
        printf "%s: UPMO_WEB_TRUSTED_PROXIES is empty\n", me > "/dev/stderr"
        exit 1
    }
    printf "%s", out > out_file
    close(out_file)
    exit 0
}'
