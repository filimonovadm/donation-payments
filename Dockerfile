FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/donation-api ./cmd/payment-worker

FROM gcr.io/distroless/static-debian12:nonroot
# One image, two binaries: the API is the default, compose starts the
# worker from the same image with a different entrypoint.
COPY --from=build /out/donation-api /out/payment-worker /
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/donation-api"]
