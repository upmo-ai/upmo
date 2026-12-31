# Sandbox images. Language toolchains are not baked in; they install on
# first use into the /opt/mise volume. Build from the repository root:
# docker build -f deploy/sandbox/Dockerfile --target cli .

FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c AS base
# Pull in Debian security fixes the base image has not picked up yet.
RUN apt-get update \
  && apt-get upgrade -y --no-install-recommends \
  && apt-get install -y --no-install-recommends ca-certificates git \
  && rm -rf /var/lib/apt/lists/*
ENV MISE_DATA_DIR=/opt/mise
RUN mkdir -p /opt/mise
VOLUME /opt/mise

# Records the engine names this image supports. The programs themselves are
# not downloaded here.
FROM base AS cli
RUN mkdir -p /opt/engines
COPY deploy/sandbox/engines.txt /opt/engines/engines.txt
