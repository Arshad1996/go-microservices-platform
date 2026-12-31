# syntax=docker/dockerfile:1

# ---- build stage --------------------------------------------------------------
FROM golang:1.26.12-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/api ./cmd/api \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/relay ./cmd/relay

# ---- runtime stage ------------------------------------------------------------
FROM alpine:3.22
RUN apk add --no-cache ca-certificates wget \
 && addgroup -S app && adduser -S -G app -H -s /sbin/nologin app
WORKDIR /app
COPY --from=build /out/api /out/relay /app/
USER app
EXPOSE 8080
# The default command runs the API. The relay service overrides it with
# "command: /app/relay" (see docker-compose.yml).
CMD ["/app/api"]

