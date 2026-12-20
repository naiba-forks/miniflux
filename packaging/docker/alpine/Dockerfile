FROM docker.io/library/golang:trixie AS build
RUN apt-get update && apt-get install -y --no-install-recommends build-essential git make && rm -rf /var/lib/apt/lists/*
ADD . /go/src/app
WORKDIR /go/src/app
# PIE build dynamically links libc — must compile on glibc (Debian) to match runtime.
RUN make miniflux

FROM docker.io/library/node:26-alpine AS defuddle
RUN apk add --no-cache git
RUN git clone --depth 1 https://github.com/kepano/defuddle /defuddle
WORKDIR /defuddle
RUN npm ci && npm run build

# Debian slim keeps the native headless browser on glibc instead of Alpine musl.
FROM docker.io/library/debian:trixie-slim

LABEL org.opencontainers.image.title=Miniflux
LABEL org.opencontainers.image.description="Miniflux is a minimalist and opinionated feed reader"
LABEL org.opencontainers.image.licenses=Apache-2.0
LABEL org.opencontainers.image.source=https://github.com/naiba-forks/miniflux

EXPOSE 8080
ENV LISTEN_ADDR=0.0.0.0:8080
ARG TARGETARCH
ARG MOLI_VERSION=v1.1.32
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata tini nodejs curl libfontconfig1 libstdc++6 \
    && rm -rf /var/lib/apt/lists/* \
    && case "${TARGETARCH}" in \
         amd64) ARCH=x86_64; MOLI_SHA256=9f9327ad9214b6846e7a038a7411fbc9a3691388a8c177ae70e15677c19d556e ;; \
         arm64) ARCH=aarch64; MOLI_SHA256=cb0a51db7e1e3e3b44fd6038781bc7aca2e4467489cbe962c4621fb71cc3a2b3 ;; \
         *) echo "Unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
       esac \
    && curl -fsSL -o /tmp/moli.tar.gz \
       "https://github.com/lexmount/moli/releases/download/${MOLI_VERSION}/moli-${ARCH}-unknown-linux-gnu.tar.gz" \
    && echo "${MOLI_SHA256}  /tmp/moli.tar.gz" | sha256sum -c - \
    && mkdir -p /usr/share/doc/moli \
    && tar -xzf /tmp/moli.tar.gz -C /usr/share/doc/moli --strip-components=1 \
    && mv /usr/share/doc/moli/moli /usr/bin/moli \
    && rm /tmp/moli.tar.gz \
    && /usr/bin/moli --version
COPY --from=build /go/src/app/miniflux /usr/bin/miniflux
COPY --from=defuddle /defuddle/dist /usr/share/miniflux/defuddle/dist
COPY --from=defuddle /defuddle/node_modules /usr/share/miniflux/defuddle/node_modules
COPY --from=defuddle /defuddle/package.json /usr/share/miniflux/defuddle/package.json
USER 65534
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["/usr/bin/miniflux"]
