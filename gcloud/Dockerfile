FROM gcr.io/cloud-builders/gcloud-slim

ARG TARGETARCH
ARG USE_GKE_GCLOUD_AUTH_PLUGIN=true
ARG USE_PUBLIC_DEPS="true"

RUN . /etc/os-release && \
    if [ "${USE_PUBLIC_DEPS}" != "true" ] && [ "${TARGETARCH}" = "amd64" ]; then \
        if [ -f /etc/apt/sources.list ]; then mv /etc/apt/sources.list /etc/apt/sources.list.bak; fi && \
        if [ -d /etc/apt/sources.list.d ]; then mv /etc/apt/sources.list.d /etc/apt/sources.list.d.bak; fi && \
        mkdir -p /etc/apt/sources.list.d && \
        REPO_URL="https://us-apt.pkg.dev/remote/artifact-foundry-prod/ubuntu-3p-remote" ; \
        echo "deb ${REPO_URL}-${VERSION_CODENAME} ${VERSION_CODENAME} main universe" > /etc/apt/sources.list.d/artifact-registry.list && \
        echo "deb ${REPO_URL}-${VERSION_CODENAME}-updates ${VERSION_CODENAME}-updates main universe" >> /etc/apt/sources.list.d/artifact-registry.list && \
        echo "deb ${REPO_URL}-${VERSION_CODENAME}-security ${VERSION_CODENAME}-security main universe" >> /etc/apt/sources.list.d/artifact-registry.list ; \
    fi && \
    \
    apt-get -y update && \
    # JRE is required for cloud-datastore-emulator
    apt-get -y install default-jre && \

    # Install all available components
    /builder/google-cloud-sdk/bin/gcloud -q components install \
        alpha beta \
        app-engine-go \
        app-engine-java \
        app-engine-python \
        app-engine-python-extras \
        bigtable \
        cbt \
        cloud-datastore-emulator \
        cloud-firestore-emulator \
        gke-gcloud-auth-plugin \
        docker-credential-gcr \
        kpt \
        kubectl \
        kustomize \
        local-extract \
        nomos \
        package-go-module \
        pubsub-emulator \
        skaffold \
        && \

    /builder/google-cloud-sdk/bin/gcloud -q components update && \
    /builder/google-cloud-sdk/bin/gcloud components list && \
    # clean up
    \
    if [ "${USE_PUBLIC_DEPS}" != "true" ] && [ "${TARGETARCH}" = "amd64" ]; then \
        rm -rf /etc/apt/sources.list.d && \
        if [ -d /etc/apt/sources.list.d.bak ]; then mv /etc/apt/sources.list.d.bak /etc/apt/sources.list.d; else mkdir -p /etc/apt/sources.list.d; fi && \
        if [ -f /etc/apt/sources.list.bak ]; then mv /etc/apt/sources.list.bak /etc/apt/sources.list; fi ; \
    fi && \
    \
    rm -rf /var/lib/apt/lists/*
