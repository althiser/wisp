import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App";
import { initTheme } from "./lib/theme";
import "./app.css";

declare const __MOCK__: boolean;

initTheme();

async function boot() {
  if (__MOCK__) {
    // Dev only: replaces the network transport with an in-browser
    // implementation of docs/api.md. Dropped from production builds.
    const { installMock } = await import("./mock/server");
    installMock();
  }
  createRoot(document.getElementById("root")!).render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}

void boot();
