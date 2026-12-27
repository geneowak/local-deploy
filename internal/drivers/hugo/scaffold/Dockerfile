# syntax=docker/dockerfile:1

# Use the Hugo version you write with: themes can break on an older or newer one.
# HUGO_VERSION in the env file overrides this default.
ARG HUGO_VERSION=0.173.2

# ── Stage 1: Hugo Build ──────────────────────────────────────────────────────
# The official image has Go (for Hugo Modules), Git, Node and Dart Sass. The pages are the
# same for every platform, so this stage runs on your machine's own, without emulation.
FROM --platform=$BUILDPLATFORM ghcr.io/gohugoio/hugo:v${HUGO_VERSION} AS build
WORKDIR /src

COPY --chown=hugo:hugo . .

# PostCSS, Tailwind and other npm tools, for sites and themes that use them.
RUN if [ -f package-lock.json ]; then npm ci; fi

# Hugo reads settings from HUGO_* variables, which win over hugo.toml. Each one that the env
# file sets needs an ARG here, for example `ARG HUGO_PARAMS_ANALYTICSID` for a theme's
# [params] analyticsID.
ARG HUGO_BASEURL
ARG HUGO_ENVIRONMENT
ARG HUGO_BUILDDRAFTS
ARG HUGO_BUILDFUTURE

# Without its theme, Hugo only warns, and builds a site that has no home page.
RUN --mount=type=cache,target=/cache,uid=1000,gid=1000 \
    hugo --minify && \
    if [ ! -f public/index.html ]; then \
        echo "Hugo built no home page. Is the theme missing? If it is a git submodule, run: git submodule update --init --recursive" >&2; \
        exit 1; \
    fi

# ── Stage 2: Non-Root Unprivileged Nginx Runtime (:8080, UID 101) ────────────
FROM nginxinc/nginx-unprivileged:1.27-alpine

COPY docker/nginx.conf /etc/nginx/conf.d/default.conf
COPY --chown=101:101 --from=build /src/public /usr/share/nginx/html

USER 101:101
EXPOSE 8080
