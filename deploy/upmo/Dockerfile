FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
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

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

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
