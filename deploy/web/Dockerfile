FROM node:24.22.1-bookworm-slim@sha256:be8204d4bd327363357f532187b752ff62759c31bedf98e9e18fc08c9cbd605c AS build
WORKDIR /src/web
ENV COREPACK_ENABLE_DOWNLOAD_PROMPT=0
RUN corepack enable

COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile

COPY web/ ./
ARG VITE_VERSION=dev
ARG VITE_SITE_ORIGIN=""
RUN pnpm build

FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS caddy-build
WORKDIR /src/caddy
ENV CGO_ENABLED=0 GOTOOLCHAIN=local

COPY deploy/web/caddy/go.mod deploy/web/caddy/go.sum ./
RUN go mod download

COPY deploy/web/caddy/main.go ./
RUN go build -mod=readonly -trimpath -ldflags "-s -w" -o /out/caddy .

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# Pull in Debian security fixes the base image has not picked up yet.
RUN apt-get update \
  && apt-get upgrade -y --no-install-recommends \
  && apt-get install -y --no-install-recommends ca-certificates \
  && rm -rf /var/lib/apt/lists/* \
  && groupadd --gid 10001 upmo \
  && useradd --uid 10001 --gid 10001 --home-dir /var/empty --shell /usr/sbin/nologin --no-create-home upmo \
  && mkdir -p /config /data \
  && chown -R 10001:10001 /config /data

ENV XDG_CONFIG_HOME=/config \
    XDG_DATA_HOME=/data

COPY --from=caddy-build /out/caddy /usr/local/bin/caddy
COPY --from=build /src/web/dist /srv/web
COPY deploy/web/Caddyfile /etc/caddy/Caddyfile

EXPOSE 8080
USER 10001
ENTRYPOINT ["/usr/local/bin/caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"]
