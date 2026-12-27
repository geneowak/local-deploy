# syntax=docker/dockerfile:1

# ── Stage 1: PHP Vendor Dependencies (Composer) ─────────────────────────────
FROM composer:2 AS vendor
WORKDIR /app

COPY composer.json composer.lock ./
RUN composer install \
    --no-dev \
    --no-interaction \
    --no-plugins \
    --no-scripts \
    --prefer-dist \
    --optimize-autoloader

# ── Stage 2: Frontend Asset Compilation (Vite) ───────────────────────────────
FROM node:22-alpine AS assets
WORKDIR /app

# Declare every build-time VITE_* variable here so Vite embeds them into client bundles.
# local-deploy verifies that every VITE_* key in .env.deploy.<env> has a matching ARG.
ARG VITE_APP_NAME="Laravel"
ENV VITE_APP_NAME="${VITE_APP_NAME}"

COPY package*.json .npmrc* ./
RUN npm ci

# The whole project: Tailwind looks for class names in Blade, PHP and vendor files, and a
# config file missing here (postcss, tailwind) gives a page without styles, not an error.
COPY . .
COPY --from=vendor /app/vendor ./vendor
RUN npm run build

# ── Stage 3: Production Non-Root Runtime (PHP 8.4 FPM + Nginx :8080) ────────
FROM php:8.4-fpm-alpine
WORKDIR /var/www/html

RUN apk add --no-cache \
        nginx \
        supervisor \
        dcron \
        sqlite \
        sqlite-libs \
        icu-libs \
        libpq \
        libzip \
        oniguruma \
    && apk add --no-cache --virtual .build-deps \
        $PHPIZE_DEPS \
        icu-dev \
        libzip-dev \
        postgresql-dev \
        sqlite-dev \
    && docker-php-ext-install -j"$(nproc)" \
        bcmath \
        intl \
        opcache \
        pcntl \
        pdo_mysql \
        pdo_pgsql \
        pdo_sqlite \
        zip \
    && pecl install redis \
    && docker-php-ext-enable redis \
    && apk del .build-deps \
    && rm -rf /tmp/pear

# Create non-root user matching Laravel driver defaults (UID 1337, GID 1000).
RUN addgroup -g 1000 -S appgroup \
    && adduser -u 1337 -S appuser -G appgroup \
    && mkdir -p /run/nginx /var/lib/nginx/tmp /var/log/supervisor /var/www/html/storage /var/www/html/bootstrap/cache/views \
    && chown -R 1337:1000 /run/nginx /var/lib/nginx /var/log/nginx /var/log/supervisor /var/www/html

COPY docker/php.ini /usr/local/etc/php/conf.d/99-production.ini
COPY docker/www.conf /usr/local/etc/php-fpm.d/zz-app.conf
COPY docker/nginx.conf /etc/nginx/nginx.conf
COPY docker/supervisord.conf /etc/supervisor/conf.d/supervisord.conf
COPY --chmod=0755 docker/start-container /usr/local/bin/start-container

COPY --chown=1337:1000 . .
COPY --chown=1337:1000 --from=vendor /app/vendor ./vendor
COPY --chown=1337:1000 --from=assets /app/public/build ./public/build

# Compiled views stay in the container. In storage/, which both slots share, a new release
# would replace the views of the one that still serves traffic.
ENV VIEW_COMPILED_PATH=/var/www/html/bootstrap/cache/views

RUN php artisan package:discover --ansi || true

USER 1337:1000
EXPOSE 8080

# The base image asks for SIGQUIT. Some commands, such as reverb:start, handle only SIGTERM, and
# would keep running until Docker kills them.
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/start-container"]
