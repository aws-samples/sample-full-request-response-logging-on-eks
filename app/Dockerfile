FROM public.ecr.aws/docker/library/golang:1.26 AS builder

WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./

ENV GOPROXY=direct

# Download dependencies
RUN go mod download

# Copy source
COPY grpc_server.go ./

# Build
RUN CGO_ENABLED=0 GOOS=linux go build -o grpc_server .

# Smaller runtime image — pinned version, non-root user
FROM public.ecr.aws/docker/library/alpine:3.21
RUN addgroup -S appgroup && adduser -S appuser -G appgroup
WORKDIR /app
COPY --from=builder /app/grpc_server .
RUN chown appuser:appgroup grpc_server

USER 1000

EXPOSE 18080

CMD ["./grpc_server"]