FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN ldflags="-s -w -X github.com/upmo-ai/upmo/internal/platform/buildinfo.Version=${VERSION} -X github.com/upmo-ai/upmo/internal/platform/buildinfo.Commit=${COMMIT} -X github.com/upmo-ai/upmo/internal/platform/buildinfo.BuildTime=${BUILD_TIME}" \
  && go build -trimpath -ldflags "${ldflags}" -o /out/upmo ./cmd/upmo \
  && go build -trimpath -ldflags "${ldflags}" -o /out/gateway ./cmd/gateway \
  && go build -trimpath -ldflags "${ldflags}" -o /out/sandboxd ./cmd/sandboxd

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

# Pull in Debian security fixes the base image has not picked up yet.
RUN apt-get update \
  && apt-get upgrade -y --no-install-recommends \
  && apt-get install -y --no-install-recommends ca-certificates curl \
  && rm -rf /var/lib/apt/lists/* \
  && groupadd --gid 10001 upmo \
  && useradd --uid 10001 --gid 10001 --home-dir /var/upmo --shell /usr/sbin/nologin --no-create-home upmo \
  && mkdir -p /var/upmo/artifacts /var/upmo/knowledge /var/upmo/avatars \
  && chown -R 10001:10001 /var/upmo

COPY --from=build /out/upmo /usr/local/bin/upmo
COPY --from=build /out/gateway /usr/local/bin/gateway
COPY --from=build /out/sandboxd /usr/local/bin/sandboxd

USER 10001
ENTRYPOINT ["/usr/local/bin/upmo"]
