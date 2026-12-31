FROM golang:1.26.11-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
COPY third_party ./third_party
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o gobds .

FROM alpine:latest AS runner

RUN apk --no-cache add ca-certificates tzdata

WORKDIR /app

COPY --from=builder /build/gobds .

EXPOSE 19132/udp
CMD ["./gobds"]
