# syntax=docker/dockerfile:1
#
# Placeholder image for the `generic` driver: replace it with your application's build.
# local-deploy only needs an image that:
#   - listens for HTTP on DEPLOY_CONTAINER_PORT (8080 by default) on all interfaces;
#   - answers GET DEPLOY_HEALTH_PATH (/ by default) with 200 once it is ready;
#   - runs as a non-root USER whose ID matches DEPLOY_CONTAINER_UID/GID (10001 by default).
FROM busybox:1.37
RUN adduser -D -H -u 10001 app \
    && mkdir -p /www \
    && echo 'It works: replace the generic Dockerfile with your app.' > /www/index.html

USER 10001:10001
EXPOSE 8080
CMD ["httpd", "-f", "-v", "-p", "8080", "-h", "/www"]
