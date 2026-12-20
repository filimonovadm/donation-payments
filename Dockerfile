FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/donation-api ./cmd/payment-worker ./cmd/mock-provider

FROM gcr.io/distroless/static-debian12:nonroot
# One image, three binaries: the API is the default, compose starts the
# worker and the mock provider from the same image with other entrypoints.
COPY --from=build /out/donation-api /out/payment-worker /out/mock-provider /
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/donation-api"]
