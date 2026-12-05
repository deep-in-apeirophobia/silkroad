# Build context: this directory (gateway/).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway

# Static binary, no shell, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/gateway /gateway
ENV AP_LISTEN_ADDR=:8080 \
    AP_DB_PATH=/data/gateway.db
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/gateway"]
