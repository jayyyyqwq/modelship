# syntax=docker/dockerfile:1
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/modelship ./cmd/modelship

FROM alpine:3.25
RUN apk add --no-cache ca-certificates \
 && adduser -D -u 10001 app \
 && mkdir /data && chown app /data
COPY --from=build /out/modelship /usr/local/bin/modelship
USER 10001
WORKDIR /data
ENTRYPOINT ["modelship"]
CMD ["--help"]
