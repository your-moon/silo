import { defineConfig } from "vite";
import solid from "vite-plugin-solid";

// The build goes into the Go package that embeds it. `bun run dev` proxies the API to a local `silo serve`.
export default defineConfig({
  plugins: [solid()],
  build: {
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
    target: "es2022",
    assetsInlineLimit: 0, // the page's CSP allows no data: scripts or styles
    modulePreload: { polyfill: false },
  },
  server: {
    proxy: { "/api": process.env.SILO_URL ?? "http://127.0.0.1:4180" },
    fs: { allow: [".."] }, // the stylesheet shared with `silo report`
  },
});
