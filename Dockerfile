FROM golang:1.22-alpine AS builder
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/jhs-laser-webui .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget
WORKDIR /app
COPY --from=builder /out/jhs-laser-webui /app/jhs-laser-webui
EXPOSE 8080
ENTRYPOINT ["/app/jhs-laser-webui"]
CMD ["-host", "0.0.0.0", "-port", "8080", "-dir", "/app"]
