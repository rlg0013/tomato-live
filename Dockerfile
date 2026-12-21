FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go schema.sql openapi.yaml ./
RUN CGO_ENABLED=0 go build -trimpath -o /tomato .
FROM alpine:3.23
RUN apk add --no-cache ca-certificates
COPY --from=build /tomato /usr/local/bin/tomato
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/tomato"]
