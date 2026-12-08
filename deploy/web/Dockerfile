FROM node:26.13.1-bookworm-slim@sha256:0042e17d232a87a2cd485be1da7900fca4d10a4ad11b29e9285da1d2e54798c9 AS build
WORKDIR /src/web
ENV COREPACK_ENABLE_DOWNLOAD_PROMPT=0
# Node 26 no longer bundles corepack.
RUN npm install --global corepack@0.37.0 && corepack enable

COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile

COPY web/ ./
ARG VITE_VERSION=dev
ARG VITE_SITE_ORIGIN=""
RUN pnpm build

FROM nginxinc/nginx-unprivileged:1.31.7-alpine@sha256:b5047b9b76845eac124358373c6852377c52e4b05834a47647e955dd91cb8f1e

# Pull in Alpine security fixes the base image has not picked up yet.
USER 0
RUN apk upgrade --no-cache
USER 101

ENV UPMO_WEB_TRUSTED_PROXIES=127.0.0.1/32

COPY --from=build /src/web/dist /srv/web
COPY deploy/web/nginx.conf.template /etc/nginx/conf.d/default.conf
COPY --chmod=0755 deploy/web/upmo-real-ip.sh /docker-entrypoint.d/40-upmo-real-ip.sh
COPY --chmod=0755 deploy/web/upmo-tls.sh /docker-entrypoint.d/41-upmo-tls.sh

EXPOSE 8080
