# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /kaitsumami ./cmd/kaitsumami

FROM alpine:3.22
RUN apk add --no-cache ca-certificates ffmpeg \
 && mkdir -p /data && chown 65532:65532 /data
COPY --from=build /kaitsumami /usr/local/bin/kaitsumami
# コンテナ内は 0.0.0.0 のままにし、公開範囲は docker run -p のホスト側で決める。
ENV KT_LISTEN=0.0.0.0:8090 \
    KT_DB_PATH=/data/kaitsumami.db \
    KT_WORK_DIR=/data/work \
    KT_BACKUP_DIR=/data/backup
VOLUME ["/data"]
EXPOSE 8090
USER 65532:65532
ENTRYPOINT ["kaitsumami"]
CMD ["serve"]
