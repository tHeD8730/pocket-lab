FROM golang:1.26-alpine AS builder
WORKDIR /app
COPY server/go.mod server/go.sum ./
RUN go mod download
COPY server/*.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o pocket-lab .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 app
WORKDIR /app
COPY --from=builder /app/pocket-lab .
COPY frontend/ ./frontend/
RUN mkdir -p /app/data && chown app /app/data
USER app
ENV FRONTEND_DIR=/app/frontend DATA_DIR=/app/data
EXPOSE 8080
CMD ["./pocket-lab"]
