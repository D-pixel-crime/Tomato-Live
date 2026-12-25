# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/tomato-live ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -H -u 10001 appuser
WORKDIR /app

COPY --from=builder /out/tomato-live /app/tomato-live
USER appuser

EXPOSE 8080
ENTRYPOINT ["/app/tomato-live"]
