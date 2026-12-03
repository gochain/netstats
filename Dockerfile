
# Build in a stock Go builder container
FROM golang:1.23-alpine AS builder
LABEL org.opencontainers.image.source="https://github.com/gochain/netstats"

RUN apk --no-cache add build-base git gcc linux-headers npm

ENV D=/src/netstats
WORKDIR $D

# cache dependencies
ADD go.mod $D
ADD go.sum $D
RUN go mod download
# build
ADD . $D

RUN npm install -g grunt-cli
RUN npm install && grunt && grunt build

RUN rm -rf assets/dist/* && cp -r dist/index.html dist/css dist/fonts dist/images dist/js assets/dist/
RUN go build -o /tmp/netstats ./cmd/netstats

# Pull all binaries into a second stage deploy alpine container
FROM alpine:latest
LABEL org.opencontainers.image.source="https://github.com/gochain/netstats"

RUN apk add --no-cache ca-certificates
COPY --from=builder /tmp/netstats /usr/local/bin/netstats

WORKDIR /netstats

CMD ["netstats", "-strict"]
