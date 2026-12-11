# Snippet of a monorepo Dockerfile (comments trimmed).
ARG NODE_IMAGE=node:24.20.0-slim@sha256:ba849c60be29959425b8734d57b8b4b7d56f98edd9504c9af091d5281095a71e

FROM ${NODE_IMAGE} AS build
RUN corepack enable
WORKDIR /app
COPY . .
RUN pnpm install --frozen-lockfile
RUN pnpm build

FROM ${NODE_IMAGE} AS runtime
ENV NODE_ENV=production
ENV COREPACK_HOME=/opt/corepack
RUN corepack enable
WORKDIR /app
COPY --from=build /app ./
RUN mkdir -p "$COREPACK_HOME" && corepack prepare --activate && chown -R node:node "$COREPACK_HOME"
ENV CLIENT_DIST_DIR=/app/apps/client/dist
RUN rm -rf /app/.sim && mkdir -p /app/.sim/lab /app/.sim/capacity && chown -R node:node /app/.sim
USER node
EXPOSE 3003
CMD ["node", "apps/server/dist/index.js"]
