# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web ./web
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /picapi .

FROM alpine:3.21
# su-exec lets the entrypoint start as root, chown the (often
# root-owned) host-mounted /data to app, then drop to app (10001).
RUN apk add --no-cache su-exec \
	&& adduser -D -u 10001 app && mkdir -p /photos /data && chown app:app /data
COPY --from=build /picapi /usr/local/bin/picapi
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh
ENV PORT=8899 PIC_DIR=/photos DATA_DIR=/data
EXPOSE 8899
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["/usr/local/bin/picapi"]
