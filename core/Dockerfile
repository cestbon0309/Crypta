FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/crypta ./cmd/crypta
# pikpakcli fetches from PikPak for pikpak:/path jobs. It is published for
# amd64 and arm64; elsewhere the image is built without PikPak.
ARG TARGETARCH
RUN case "${TARGETARCH:-$(go env GOARCH)}" in \
      amd64) f=x86_64 sum=91bb9407a239c587aeb7a52b2bbf0bfe1319e44d3c9e6a8b278b5f5423566073 ;; \
      arm64) f=arm64 sum=172bc7c962cfdb60e82dd81741236b6e32c5b2720c39ee3afadd5eaf2ab37c87 ;; \
      *) echo "no pikpakcli build for this architecture, PikPak is left out" >&2; exit 0 ;; \
    esac \
 && wget -qO /tmp/pikpakcli.tar.gz "https://github.com/52funny/pikpakcli/releases/download/v0.23/pikpakcli_Linux_$f.tar.gz" \
 && echo "$sum  /tmp/pikpakcli.tar.gz" | sha256sum -c - \
 && tar -xzf /tmp/pikpakcli.tar.gz -C /out pikpakcli
# BaiduPCS-Go fetches share, magnet and ed2k links through Baidu netdisk. Same
# two architectures; elsewhere the image is built without it.
RUN case "${TARGETARCH:-$(go env GOARCH)}" in \
      amd64) sum=b5f51388b510433668ca22fa5a1cb8840fb4d9725c5edc830554645010a62339 ;; \
      arm64) sum=d3568749f6475f9409b2d395466fa495133ca97f0582dbb15649a7074ed0b7fc ;; \
      *) echo "no BaiduPCS-Go build for this architecture, Baidu netdisk is left out" >&2; exit 0 ;; \
    esac \
 && f="BaiduPCS-Go-v4.0.2-linux-${TARGETARCH:-$(go env GOARCH)}" \
 && wget -qO /tmp/baidupcs.zip "https://github.com/qjfoidnh/BaiduPCS-Go/releases/download/v4.0.2/$f.zip" \
 && echo "$sum  /tmp/baidupcs.zip" | sha256sum -c - \
 && unzip -q /tmp/baidupcs.zip "$f/BaiduPCS-Go" -d /tmp \
 && install -m 0755 "/tmp/$f/BaiduPCS-Go" /out/BaiduPCS-Go

FROM alpine:3.21
# ffmpeg makes the thumbnails of the pictures and videos the server uploads.
RUN apk add --no-cache ca-certificates tzdata ffmpeg
COPY --from=build /out/ /usr/local/bin/
VOLUME ["/data", "/downloads"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["crypta"]
CMD ["serve"]
