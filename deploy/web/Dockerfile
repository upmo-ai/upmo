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

FROM caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0

RUN apk upgrade --no-cache \
  && addgroup -g 10001 upmo \
  && adduser -D -H -u 10001 -G upmo upmo \
  && chown -R 10001:10001 /data /config

COPY --from=build /src/web/dist /srv/web
COPY deploy/web/Caddyfile /etc/caddy/Caddyfile

EXPOSE 8080
USER 10001
