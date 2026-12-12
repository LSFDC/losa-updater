FROM golang:1.26-alpine3.23 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/losa-updater .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates \
    && mkdir -p /data/patches /data/state \
    && chown -R 10001:10001 /data
COPY --from=build /out/losa-updater /usr/local/bin/losa-updater
WORKDIR /data
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/losa-updater"]
CMD ["daemon"]
