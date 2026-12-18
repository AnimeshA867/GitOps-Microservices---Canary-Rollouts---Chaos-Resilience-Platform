FROM node:22-alpine AS deps

WORKDIR /app

COPY package.json package-lock.json ./
RUN npm ci --omit=dev && npm cache clean --force

FROM node:22-alpine

ENV NODE_ENV=production
WORKDIR /app

# Strip unused package managers (npm/yarn/corepack) from the runtime image
# to eliminate their CVE surface and shrink image size.
RUN apk upgrade --no-cache \
    && rm -rf /usr/local/lib/node_modules/npm \
           /usr/local/lib/node_modules/corepack \
           /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack \
           /opt/yarn* /usr/local/bin/yarn /usr/local/bin/yarnpkg

ARG SERVICE=api

COPY --from=deps --chown=node:node /app/node_modules ./node_modules
COPY --chown=node:node package.json ./
COPY --chown=node:node src/logger.js ./src/logger.js
COPY --chown=node:node src/${SERVICE}.js ./src/index.js

USER node

ENTRYPOINT ["node", "src/index.js"]
