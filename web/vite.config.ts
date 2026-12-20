import { defineConfig } from "vite-plus";
import preact from "@preact/preset-vite";
import tailwindcss from "@tailwindcss/vite";
import path from "node:path";
import { fileURLToPath } from "node:url";
import pkg from "./package.json" with { type: "json" };

const __dirname = path.dirname(fileURLToPath(import.meta.url));

export default defineConfig({
  plugins: [preact(), tailwindcss()],
  // inject package.json version so the UI badge never goes stale
  define: {
    __APP_VERSION__: JSON.stringify(
      (process.env.BANSOS_VERSION || pkg.version).replace(/^v/, ""),
    ),
  },
  root: __dirname,
  publicDir: path.resolve(__dirname, "public"),
  build: {
    // embedded into the Go binary (internal/server/ui.go); build output
    // is gitignored and compiled on demand by CI/release workflows
    outDir: path.resolve(__dirname, "../internal/server/ui-dist"),
    emptyOutDir: true,
    minify: "oxc",
    cssMinify: "lightningcss",
    modulePreload: { polyfill: false },
    reportCompressedSize: false,
  },
  server: {
    port: 5173,
    proxy: {
      "/v1": "http://127.0.0.1:17070",
      "/bansos-go": "http://127.0.0.1:17070",
      "/health": "http://127.0.0.1:17070",
    },
  },
});
