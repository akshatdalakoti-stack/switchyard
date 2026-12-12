# syntax=docker/dockerfile:1

# --- build --------------------------------------------------------------------
# Debian-based (not Alpine) because the TypeScript 7 compiler ships native
# glibc binaries.
FROM node:24-slim AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY . .
RUN npm run build

# --- runtime ------------------------------------------------------------------
# nginx serves the static bundle and proxies /api, /health and the docs to
# the API, so the browser sees a single origin (no CORS). The unprivileged
# image runs as a non-root user and listens on 8080.
FROM nginxinc/nginx-unprivileged:1.31-alpine
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=build /app/dist /usr/share/nginx/html
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1
