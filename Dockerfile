FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/donation-api ./cmd/payment-worker ./cmd/mock-provider
# Empty folder for the mock provider's data volume, owned by nonroot (65532).
RUN mkdir /data

FROM gcr.io/distroless/static-debian12:nonroot
# One image, three binaries: the API is the default, compose starts the
# worker and the mock provider from the same image with other entrypoints.
COPY --from=build /out/donation-api /out/payment-worker /out/mock-provider /
COPY --from=build --chown=65532:65532 /data /data
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/donation-api"]
