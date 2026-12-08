# Build context: this directory (panel/).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/panel ./cmd/panel

# Static binary, no shell, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/panel /panel
ENV PANEL_TAILNET_ADDR=:8080
EXPOSE 8080 8081
USER nonroot:nonroot
ENTRYPOINT ["/panel"]
