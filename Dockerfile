# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /helm-patch-proxy ./cmd/helm-patch-proxy

FROM gcr.io/distroless/static-debian13:debug-nonroot
COPY --from=build /helm-patch-proxy /usr/local/bin/helm-patch-proxy
# helm reads registry credentials from $HOME/.config/helm/registry/config.json;
# set HOME explicitly instead of relying on the runtime to derive it.
ENV HOME=/home/nonroot
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/helm-patch-proxy"]
CMD ["serve", "-config", "/etc/helm-patch-proxy/config.yaml"]
