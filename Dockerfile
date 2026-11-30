FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/onp ./cmd/onp

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 onp
USER onp
COPY --from=build /out/onp /usr/local/bin/onp
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/onp"]
