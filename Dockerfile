# Release image, built by GoReleaser (dockers_v2) from the binaries it has
# already compiled: no compiler, no shell, no package manager in the image.
#
#   docker run --rm -it -v ~/.kube:/home/nonroot/.kube:ro ghcr.io/theo-mrn/vigie
#
# Base: distroless static, nonroot (uid 65532), pinned by digest. Renovate /
# Dependabot keep the digest current.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/vigie /usr/local/bin/vigie

ENV HOME=/home/nonroot \
    XDG_CONFIG_HOME=/home/nonroot/.config \
    XDG_STATE_HOME=/home/nonroot/.local/state \
    TERM=xterm-256color
USER 65532:65532
WORKDIR /home/nonroot
ENTRYPOINT ["/usr/local/bin/vigie"]
