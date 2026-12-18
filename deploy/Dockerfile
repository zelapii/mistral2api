FROM golang:1.24-bookworm AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mistral2api ./cmd/mistral2api

FROM debian:bookworm-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends chromium ca-certificates tini \
 && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/mistral2api /usr/local/bin/mistral2api

WORKDIR /app
ENV MISTRAL2API_HOST=0.0.0.0 \
    MISTRAL2API_PORT=18611 \
    MISTRAL2API_DATA_DIR=/app/data

VOLUME ["/app/data"]
EXPOSE 18611

ENTRYPOINT ["tini", "--"]
CMD ["mistral2api"]
