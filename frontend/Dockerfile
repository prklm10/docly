# Dev-mode image for local checking (docker-compose up). Runs the Vite dev
# server with hot reload rather than a production static build -- this is
# for confirming the app works locally, not for deployment (see
# docs/DEPLOYMENT.md for the actual Vercel/Netlify static-build path).
FROM node:22-alpine
WORKDIR /app

COPY package.json package-lock.json ./
# --legacy-peer-deps works around a reproducible npm/Arborist bug triggered
# by vitest 4's optional browser-mode peer deps (see U7 implementation notes).
RUN npm install --legacy-peer-deps

COPY . .

EXPOSE 5173
CMD ["npm", "run", "dev", "--", "--host", "0.0.0.0"]
