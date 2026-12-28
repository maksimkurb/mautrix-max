FROM golang:1.27-alpine AS builder

RUN apk add --no-cache build-base
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY pkg pkg
ARG TAG=unknown COMMIT=unknown BUILD_TIME=unknown
# The framework needs cgo for its SQLite types. The binary is static, so the final image has nothing but it.
RUN CGO_ENABLED=1 go build -trimpath \
    -ldflags="-s -w -linkmode external -extldflags -static -X main.Tag=$TAG -X main.Commit=$COMMIT -X main.BuildTime=$BUILD_TIME" \
    -o /mautrix-max ./cmd/mautrix-max

FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=builder /mautrix-max /usr/bin/mautrix-max
COPY LICENSE /LICENSE
ENTRYPOINT ["/usr/bin/mautrix-max"]
CMD ["-n", "-c", "/config/config.yaml"]
