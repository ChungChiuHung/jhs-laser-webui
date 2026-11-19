# DWG → DXF 轉換器：Alpine / Debian 套件庫都沒有 LibreDWG → 由 GNU 官方原始碼建置 dwg2dxf
# （tarball 已以 GNU keyring 驗證簽章（Reini Urban, RSA 38A4167B0DB69E49C5F7216CB8C28866AB27A7A2），此處以 sha256 固定）。
FROM alpine:3.20 AS dwg
ARG LIBREDWG_VERSION=0.14
ARG LIBREDWG_SHA256=62ebb73b984f865960f20ed26619ea5f8789d5e3fd088fa40a2598384da81275
RUN apk add --no-cache build-base pkgconf xz wget
WORKDIR /build
RUN wget -q "https://ftp.gnu.org/gnu/libredwg/libredwg-${LIBREDWG_VERSION}.tar.xz" \
 && echo "${LIBREDWG_SHA256}  libredwg-${LIBREDWG_VERSION}.tar.xz" | sha256sum -c - \
 && tar xf "libredwg-${LIBREDWG_VERSION}.tar.xz" \
 && cd "libredwg-${LIBREDWG_VERSION}" \
 && ./configure --disable-bindings --disable-python --disable-shared --enable-release --disable-docs --disable-dependency-tracking >/dev/null \
 && make -j"$(nproc)" -C src >/dev/null \
 && make -j"$(nproc)" -C programs dwg2dxf >/dev/null \
 && install -m 0755 programs/dwg2dxf /usr/local/bin/dwg2dxf \
 && /usr/local/bin/dwg2dxf --version

FROM golang:1.22-alpine AS builder
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/jhs-laser-webui .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget
WORKDIR /app
# dwg2dxf 只連結 musl libc（靜態連結 libredwg），GPL-3.0；/api/cad/parse 上傳 .dwg 時使用
COPY --from=dwg /usr/local/bin/dwg2dxf /usr/local/bin/dwg2dxf
COPY --from=builder /out/jhs-laser-webui /app/jhs-laser-webui
EXPOSE 8080
ENTRYPOINT ["/app/jhs-laser-webui"]
CMD ["-host", "0.0.0.0", "-port", "8080", "-dir", "/app"]
