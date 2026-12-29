import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { mkdirSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";

function preserveDistGitkeep() {
  return {
    name: "preserve-dist-gitkeep",
    closeBundle() {
      const distDir = resolve(__dirname, "../internal/webui/dist");
      mkdirSync(distDir, { recursive: true });
      writeFileSync(resolve(distDir, ".gitkeep"), "");
    },
  };
}

export default defineConfig({
  base: "/static/",
  plugins: [react(), tailwindcss(), preserveDistGitkeep()],
  build: {
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
    rollupOptions: {
      input: {
        index: resolve(__dirname, "index.html"),
        users: resolve(__dirname, "users.html"),
        adminHome: resolve(__dirname, "admin-home.html"),
        superAdmin: resolve(__dirname, "super-admin.html"),
        privacy: resolve(__dirname, "privacy.html"),
        terms: resolve(__dirname, "terms.html"),
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/api": "http://localhost:8080",
      "/auth": "http://localhost:8080",
      "/healthz": "http://localhost:8080",
      "/daemon": "http://localhost:8080",
    },
  },
});
