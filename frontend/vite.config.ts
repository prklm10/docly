/// <reference types="vitest/config" />
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// https://vite.dev/config/
export default defineConfig({
  plugins: [react()],
  server: {
    // Local dev proxy to the Go API (see backend/internal/config, defaults
    // to :8080). This avoids needing CORS configured on the backend for
    // local development -- the browser only ever talks to the Vite dev
    // server, which forwards these paths to the API. The production build
    // does NOT use this proxy; it calls VITE_API_BASE_URL directly (see
    // src/api/client.ts), so CORS must be configured on the deployed API
    // for the deployed frontend origin (U8/deployment territory).
    proxy: {
      "/documents": "http://localhost:8080",
      "/query": "http://localhost:8080",
      "/healthz": "http://localhost:8080",
    },
  },
  test: {
    globals: true,
    environment: "jsdom",
    setupFiles: ["./src/test/setup.ts"],
  },
});
