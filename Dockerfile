# syntax=docker/dockerfile:1
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/ ./cmd/asre ./cmd/ard

# one image for both applications; ard runs with the command /usr/local/bin/ard
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/asre /out/ard /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/asre"]
CMD ["serve"]
