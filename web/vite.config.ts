import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// `vite --mode mock` (pnpm dev) runs the UI against the in-browser mock API.
// Any other mode talks to the real backend under /api. The mock is only
// imported behind `__MOCK__`, so production builds contain none of it.
export default defineConfig(({ mode }) => {
  const mock = mode === "mock" || process.env.NEXTSERVER_MOCK === "1";
  const backend = process.env.NEXTSERVER_API ?? "http://127.0.0.1:7080";
  return {
    plugins: [react(), tailwindcss()],
    define: { __MOCK__: JSON.stringify(mock) },
    server: {
      port: 5173,
      strictPort: false,
      proxy: mock ? undefined : { "/api": { target: backend, changeOrigin: false } },
    },
    build: {
      target: "es2022",
      outDir: "dist",
      assetsInlineLimit: 0,
      sourcemap: false,
      reportCompressedSize: true,
    },
  };
});
