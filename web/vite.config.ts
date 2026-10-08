import { defineConfig } from "vite";
import vue from "@vitejs/plugin-vue";

export default defineConfig({
  plugins: [vue()],
  server: {
    host: "0.0.0.0",
    allowedHosts: ["localhost", "127.0.0.1", "terminal.local"],
    proxy: {
      "/api": "http://127.0.0.1:8080",
      "/oauth": "http://127.0.0.1:8080",
      "/mcp": "http://127.0.0.1:8080",
      "/install.sh": "http://127.0.0.1:8080",
      "/install.ps1": "http://127.0.0.1:8080",
      "/downloads": "http://127.0.0.1:8080"
    }
  },
  build: {
    outDir: "../cmd/mcpc-terra/webdist",
    emptyOutDir: true
  }
});
