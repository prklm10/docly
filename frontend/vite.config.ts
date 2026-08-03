/// <reference types="vitest/config" />
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Backend target for the dev proxy below. Defaults to localhost:8080 for a
// bare-metal `npm run dev`; override with BACKEND_URL when the backend isn't
// reachable at localhost (e.g. `BACKEND_URL=http://backend:8080` when this
// dev server runs inside Docker Compose and the API is a separate container
// reachable by service name).
const backendTarget = process.env.BACKEND_URL ?? "http://localhost:8080";

// https://vite.dev/config/
export default defineConfig({
  plugins: [react()],
  server: {
    // Local dev proxy to the Go API. This avoids needing CORS configured on
    // the backend for local development -- the browser only ever talks to
    // the Vite dev server, which forwards these paths to the API. The
    // production build does NOT use this proxy; it calls VITE_API_BASE_URL
    // directly (see src/api/client.ts), so CORS must be configured on the
    // deployed API for the deployed frontend origin (U8/deployment territory).
    host: true,
    proxy: {
      "/documents": backendTarget,
      "/query": backendTarget,
      "/healthz": backendTarget,
    },
  },
  test: {
    globals: true,
    environment: "jsdom",
    setupFiles: ["./src/test/setup.ts"],
  },
});
