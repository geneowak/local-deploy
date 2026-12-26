# syntax=docker/dockerfile:1

# ── Stage 1: Node Build ──────────────────────────────────────────────────────
FROM node:22-alpine AS build
WORKDIR /app

# Declare every build-time frontend variable (VITE_*, PUBLIC_*, REACT_APP_*, etc.)
# so Docker passes --build-arg values into the bundler environment.
ARG VITE_API_URL=""
ENV VITE_API_URL="${VITE_API_URL}"

COPY package*.json .npmrc* ./
RUN npm ci

COPY . .
RUN npm run build

# ── Stage 2: Non-Root Unprivileged Nginx Runtime (:8080, UID 101) ────────────
FROM nginxinc/nginx-unprivileged:1.27-alpine

COPY docker/nginx.conf /etc/nginx/conf.d/default.conf
COPY --chown=101:101 --from=build /app/dist /usr/share/nginx/html

USER 101:101
EXPOSE 8080
