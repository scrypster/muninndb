import { defineConfig } from "vite";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

export default defineConfig({
  root: "static",
  plugins: [
    {
      name: "console-scripts",
      apply: "build",
      generateBundle() {
        const scripts = {
          "alpine.js": "alpinejs/dist/cdn.min.js",
          "chart.js": "chart.js/dist/chart.umd.min.js",
          "cytoscape.js": "cytoscape/dist/cytoscape.min.js",
          "layout-base.js": "layout-base/layout-base.js",
          "cose-base.js": "cose-base/cose-base.js",
          "cytoscape-fcose.js": "cytoscape-fcose/cytoscape-fcose.js",
        };
        for (const [fileName, path] of Object.entries(scripts)) {
          const source = readFileSync(
            resolve(import.meta.dirname, "node_modules", path),
          );
          this.emitFile({ type: "asset", fileName, source });
        }
      },
    },
  ],
  build: {
    outDir: resolve(import.meta.dirname, "static/dist"),
    emptyOutDir: true,
    rollupOptions: {
      input: resolve(import.meta.dirname, "static/css/app.css"),
      output: {
        assetFileNames: "[name][extname]",
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/api": { target: "http://localhost:8475", changeOrigin: true },
      "/events": { target: "http://localhost:8476", changeOrigin: true },
    },
  },
  test: {
    root: resolve(import.meta.dirname), // look for tests in web/ not web/static/
    environment: "node",
    globals: false,
    // e2e/ holds Playwright specs, which import @playwright/test and cannot run
    // under vitest. Without this, `npm test` reports 5 failing files alongside 33
    // passing tests — a red result that means nothing. CI only ever runs
    // `npm run test:e2e`, so the noise was invisible there and misleading locally.
    exclude: ["**/node_modules/**", "**/dist/**", "e2e/**"],
  },
});
