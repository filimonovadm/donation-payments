FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/donation-api ./cmd/donation-api

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/donation-api /donation-api
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/donation-api"]
