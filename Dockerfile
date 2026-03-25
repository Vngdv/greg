FROM golang:1.26.1 AS build

WORKDIR /src

ARG VERSION=dev

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev && rm -rf /var/lib/apt/lists/*
RUN CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -o /out/greg ./cmd/greg

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*

WORKDIR /app

ARG VERSION=dev
ENV VERSION=$VERSION

COPY --from=build /out/greg /app/greg

ENTRYPOINT ["/app/greg"]
