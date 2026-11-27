# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/flowbench ./cmd/flowbench \
 && mkdir -p /out/data/workflows

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/flowbench /flowbench
# library, run history and workflows live here; mount a volume
COPY --from=build --chown=65532:65532 /out/data /data
USER nonroot:nonroot
ENV FLOWBENCH_DATA=/data
EXPOSE 8080
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/flowbench", "healthcheck"]
ENTRYPOINT ["/flowbench"]
