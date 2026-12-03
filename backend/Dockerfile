FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY backend ./backend
COPY migrations ./migrations
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/scheduler ./backend

FROM alpine:3.24
RUN apk add --no-cache ca-certificates && addgroup -S -g 10001 scheduler && adduser -S -D -H -u 10001 -G scheduler scheduler
WORKDIR /app
COPY --from=builder /out/scheduler /app/scheduler
USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/app/scheduler"]
