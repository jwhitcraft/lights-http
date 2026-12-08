# Build stage
FROM golang:1.27-alpine AS builder

# Set working directory
WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./

# Download dependencies
RUN go mod download

# Copy source code
COPY . .

# Build the application
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o lights-http .

# Runtime stage
FROM alpine:3.23

# Install ca-certificates for HTTPS requests (if needed)
RUN apk --no-cache add ca-certificates && adduser -D -u 10001 app

WORKDIR /app

# Copy the binary from builder stage
COPY --from=builder /app/lights-http .

USER app

# API and metrics ports (defaults). Device discovery uses multicast, so run
# with host networking (--network host).
EXPOSE 8080 9090

CMD ["./lights-http"]
