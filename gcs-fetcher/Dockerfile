FROM golang@sha256:957952ae74dc010608717144399a59a2c6e82ea03d63be1c7ff6577c5a135f93 AS build-env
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
