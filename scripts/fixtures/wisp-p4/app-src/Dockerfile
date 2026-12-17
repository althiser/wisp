FROM node:22-alpine
# Image-level env: the import must drop these (the compose file repeats them
# with the same values, which makes them image defaults, not settings).
ENV NODE_ENV=production \
    PORT=3000
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund
COPY lib.js server.js worker.js migrate.js ./
RUN mkdir -p /app/uploads
EXPOSE 3000
CMD ["node", "server.js"]
