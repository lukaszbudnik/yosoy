FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

LABEL maintainer="Łukasz Budnik lukasz.budnik@gmail.com"

ARG TARGETOS=linux
ARG TARGETARCH

# build yosoy
WORKDIR /go/yosoy
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -buildvcs=false -o /go/yosoy/yosoy .

FROM alpine:3.24
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /go/yosoy/yosoy /bin/yosoy

# register entrypoint
ENTRYPOINT ["yosoy"]

EXPOSE 80
