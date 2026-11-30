# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags "-s -w \
        -X github.com/trungdlp/alertmanager-telegram-bot/internal/version.Version=${VERSION} \
        -X github.com/trungdlp/alertmanager-telegram-bot/internal/version.Commit=${COMMIT} \
        -X github.com/trungdlp/alertmanager-telegram-bot/internal/version.Date=${DATE}" \
      -o /out/alertmanager-telegram-bot ./cmd/alertmanager-telegram-bot \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot

LABEL org.opencontainers.image.title="alertmanager-telegram-bot" \
      org.opencontainers.image.source="https://github.com/trungdlp/alertmanager-telegram-bot" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=build /out/alertmanager-telegram-bot /usr/local/bin/alertmanager-telegram-bot
# Pre-create /data so new volumes inherit nonroot ownership.
COPY --from=build --chown=65532:65532 /out/data /data

# Default storage.path (data/state.db) is relative, so it resolves to /data/state.db.
WORKDIR /
USER 65532:65532
EXPOSE 8080
VOLUME /data

ENTRYPOINT ["/usr/local/bin/alertmanager-telegram-bot"]
