FROM golang@sha256:957952ae74dc010608717144399a59a2c6e82ea03d63be1c7ff6577c5a135f93 AS build-env
WORKDIR /go-src
COPY go.mod /
COPY go.sum /
RUN go mod download
ADD . /go-src
RUN CGO_ENABLED=0 go test ./...
RUN CGO_ENABLED=0 go build -o /gke-deploy

FROM gcr.io/google.com/cloudsdktool/google-cloud-cli:alpine
ARG ARCH=amd64

COPY --from=build-env /gke-deploy /bin
COPY VENDOR-LICENSE /
COPY LICENSE /

RUN gcloud -q components install \
        gke-gcloud-auth-plugin \
        kubectl \
        gsutil \
        kustomize \
        local-extract \
    && if [ "${ARCH}" = "amd64" ]; then \
        gcloud -q components install nomos; \
    fi \
    && rm -rf /google-cloud-sdk/.install/.backup \
    && apk update && apk upgrade --available --no-cache \
    && apk -q --no-cache add \
        gettext \
        yq \
    && ln  /bin/gke-deploy /gke-deploy

ENTRYPOINT [ "/bin/gke-deploy" ]
