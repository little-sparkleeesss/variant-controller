# syntax=docker/dockerfile:1

FROM golang:1.27 AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/variant-controller \
    ./cmd/variant-controller

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /
COPY --from=build /out/variant-controller /variant-controller
USER 65534:65534
EXPOSE 8443 8081
ENTRYPOINT ["/variant-controller"]
