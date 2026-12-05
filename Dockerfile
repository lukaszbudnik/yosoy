FROM golang:1.27-alpine as builder

LABEL maintainer="Łukasz Budnik lukasz.budnik@gmail.com"

# install prerequisites
RUN apk update && apk add git

# build yosoy
ADD . /go/yosoy
RUN go env -w GOPROXY=direct
RUN cd /go/yosoy && go build

FROM alpine:3.24
COPY --from=builder /go/yosoy/yosoy /bin

# Run as non-root user
USER 65532:65532

# register entrypoint
ENTRYPOINT ["yosoy"]

EXPOSE 80
