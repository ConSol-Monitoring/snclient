FROM golang:1.27-trixie

COPY . /src
WORKDIR /src
RUN make vendor

# Use the vendored application dependencies without the buildtools workspace.
ENV GOWORK=off
RUN make build BUILD_FLAGS=

RUN apt-get update && apt-get install -y --no-install-recommends iputils-ping \
    && rm -rf /var/lib/apt/lists/*
