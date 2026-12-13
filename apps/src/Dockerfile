FROM node:22-alpine AS deps

WORKDIR /app

COPY package.json package-lock.json ./
RUN npm ci --omit=dev && npm cache clean --force

FROM node:22-alpine

ENV NODE_ENV=production
WORKDIR /app

ARG SERVICE=api

COPY --from=deps --chown=node:node /app/node_modules ./node_modules
COPY --chown=node:node package.json ./
COPY --chown=node:node src/logger.js ./src/logger.js
COPY --chown=node:node src/${SERVICE}.js ./src/index.js

USER node

ENTRYPOINT ["node", "src/index.js"]
