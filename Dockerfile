# Frontend build
FROM --platform=$BUILDPLATFORM node:24-alpine AS frontend
WORKDIR /app/webs
COPY webs/ ./
RUN npm install --global pnpm@12.18.0 \
    && HUSKY=0 pnpm install --frozen-lockfile \
    && pnpm build

# Backend build
FROM golang:1.22.2-alpine AS builder
WORKDIR /app
COPY . .
COPY --from=frontend /app/webs/dist/ ./static/
RUN go mod download
RUN go build -o sublinkX

# Final stage
FROM alpine:latest
WORKDIR /app

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 sublink \
    && adduser -S -D -H -u 10001 -G sublink sublink \
    && mkdir -p /app/db /app/logs /app/template \
    && chown -R sublink:sublink /app/db /app/logs /app/template \
    && chmod 750 /app/db /app/logs /app/template

COPY --from=builder --chown=sublink:sublink /app/sublinkX /app/sublinkX
USER sublink:sublink
EXPOSE 8000
CMD ["/app/sublinkX"]

