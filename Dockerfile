# syntax=docker/dockerfile:1
FROM node:24-alpine AS web-builder
WORKDIR /src
COPY package.json package-lock.json tsconfig.json vite.config.ts ./
COPY web ./web
RUN npm ci && npm run build

FROM golang:1.24-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web-builder /src/internal/liveviewer/dist ./internal/liveviewer/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o /out/browserd ./cmd/browserd

FROM alpine:3.20
RUN apk add --no-cache \
    tini \
    chromium \
    xvfb \
    openbox \
    x11vnc \
    novnc \
    websockify \
    nss \
    freetype \
    harfbuzz \
    fontconfig \
    font-noto-cjk \
    ca-certificates \
    ttf-freefont
RUN mkdir -p /tmp/.X11-unix && chown 0:0 /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix
RUN addgroup -S app && adduser -S app -G app
USER app
WORKDIR /app
COPY --from=builder /out/browserd /app/browserd
ENV CHROME_BIN=/usr/bin/chromium-browser
EXPOSE 7011
ENTRYPOINT ["/sbin/tini", "--", "/app/browserd"]
