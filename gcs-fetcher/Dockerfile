FROM golang@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9 AS build-env
ADD . /go-src
WORKDIR /go-src
ARG cmd
RUN CGO_ENABLED=0 go build -o /go-app ${cmd}

FROM gcr.io/distroless/static-debian12
ARG cmd
COPY --from=build-env /go-app /
COPY ${cmd}/VENDOR-LICENSE /
COPY LICENSE /
ENTRYPOINT ["/go-app"]
