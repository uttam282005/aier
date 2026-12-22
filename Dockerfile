FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/aier ./cmd/aier

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 65532 -g 65532 aier
COPY --from=build /out/aier /usr/local/bin/aier
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/aier"]
CMD ["serve"]
