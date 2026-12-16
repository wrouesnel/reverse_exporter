# Builds on the host platform and cross-compiles for the target, so multi-arch
# builds don't run the Go toolchain under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /workdir
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go run mage.go releaseBin "${TARGETOS}-${TARGETARCH}" \
    && cp bin/*_"${TARGETOS}-${TARGETARCH}"/reverse_exporter /reverse_exporter

FROM scratch

LABEL org.opencontainers.image.authors="Will Rouesnel <wrouesnel@wrouesnel.com>"
EXPOSE 9998

ENV PATH=/bin
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /reverse_exporter /bin/reverse_exporter
COPY /reverse_exporter.yml /config/reverse_exporter.yml

# The default --config-file (reverse_exporter.yml) is relative, so run from
# /config: a config mounted at /config/reverse_exporter.yml is found, with or
# without other arguments.
WORKDIR /config

# Run unprivileged (nobody). Override with --user 0 if the exporter needs to read
# files, or create sockets, that only root can.
USER 65534:65534

ENTRYPOINT ["/bin/reverse_exporter"]
CMD ["--log-format=json"]
