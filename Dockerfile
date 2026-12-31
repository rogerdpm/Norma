# syntax=docker/dockerfile:1

FROM golang:1.26.12-alpine AS builder
WORKDIR /src

RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=0.1.0
ARG COMMIT=none
ARG DATE=unknown
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /out/norma ./cmd/norma

FROM alpine:3.21
RUN apk add --no-cache ca-certificates git \
    && mkdir -p /workspace/workspaces \
    && chown -R 10001:10001 /workspace

COPY --from=builder /out/norma /usr/local/bin/norma

WORKDIR /workspace
USER 10001:10001

ENV HARNESS_PORT=8004 \
    HARNESS_WORKSPACE_ROOT=/workspace/workspaces

EXPOSE 8004

ENTRYPOINT ["/usr/local/bin/norma"]
CMD ["serve"]
