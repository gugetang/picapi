# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web ./web
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /picapi .

FROM alpine:3.21
RUN adduser -D -u 10001 app && mkdir -p /photos /data && chown app:app /data
COPY --from=build /picapi /usr/local/bin/picapi
USER app
ENV PORT=8899 PIC_DIR=/photos DATA_DIR=/data
EXPOSE 8899
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/picapi"]
