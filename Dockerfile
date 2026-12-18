# Build: golang:1.27 always points at the latest 1.27 patch release.
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /dropoff . \
 && mkdir -p /data-empty

# Run: distroless static, no shell, non-root (UID 65532 unless compose sets user:).
FROM gcr.io/distroless/static-debian13:nonroot
LABEL org.opencontainers.image.title="Dropoff" \
      org.opencontainers.image.description="Simple, self-hosted file sharing" \
      org.opencontainers.image.authors="Austin Clamon (https://github.com/austinclamon)" \
      org.opencontainers.image.source="https://github.com/austinclamon/dropoff" \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /dropoff /dropoff
COPY --from=build /src/LICENSE /LICENSE
COPY --from=build --chown=65532:65532 /data-empty /data
ENV DATA_DIR=/data PORT=8080
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=10s --start-period=10s --retries=3 CMD ["/dropoff", "healthcheck"]
ENTRYPOINT ["/dropoff"]
