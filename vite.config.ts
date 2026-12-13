import { defineConfig } from "vite";

export default defineConfig({
  server: {
    // The app loads this address during `mygo dev` (devUrl in mygo.config.ts).
    port: 5173,
    strictPort: true,
    // The development app and the packaged builds are not the page's.
    watch: { ignored: ["**/.mygo/**", "**/build/**"] },
    proxy: {
      "/api": {
        target: "http://127.0.0.1:43115",
        changeOrigin: true,
      },
    },
  },
  build: {
    rollupOptions: {
      // Production bundles contain the app only. `reader-dev.html` (the M0 reader harness) is served by
      // the dev server (`bun run dev:web`) and is a build input only when `ARMARI_READER_DEV=1`, for the
      // packaged-app memory runbook (docs/perf/reader-memory-check.md).
      input: {
        main: "index.html",
        ...(process.env.ARMARI_READER_DEV === "1" ? { "reader-dev": "reader-dev.html" } : {}),
      },
    },
  },
});
