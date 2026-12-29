FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG LICENSE_PUBLIC_KEY=
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=$VERSION -X github.com/propelgrid/safebridge-mcp/internal/license.PublicKey=$LICENSE_PUBLIC_KEY" -o /out/safebridge ./cmd/safebridge

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/safebridge /safebridge
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/safebridge"]
