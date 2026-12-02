FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /axh ./cmd/axh

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /axh /usr/local/bin/axh
ENTRYPOINT ["/usr/local/bin/axh"]
CMD ["serve"]
