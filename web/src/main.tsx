import React from "react";
import ReactDOM from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ApiError } from "./api";
import { App } from "./App";
import { ErrorBoundary } from "./components";
import { NotificationProvider } from "./notifications";
import { initI18n, resolveLocale } from "./i18n";
import "./design-system/index.css";
import "./styles.css";

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      refetchOnWindowFocus: false,
      retry: (count, error) => !(error instanceof ApiError && error.status < 500) && count < 2,
    },
    mutations: { retry: false },
  },
});

void initI18n().then(() => {
  ReactDOM.createRoot(document.getElementById("root")!).render(
    <React.StrictMode>
      <QueryClientProvider client={queryClient}>
        <NotificationProvider>
          <ErrorBoundary>
            <App />
          </ErrorBoundary>
        </NotificationProvider>
      </QueryClientProvider>
    </React.StrictMode>,
  );
}, () => {
  // The first chunk failed before React or the translated error boundary mounted.
  const locale = resolveLocale();
  const chinese = locale === "zh-CN";
  document.documentElement.lang = locale;
  document.title = chinese ? "Halro 控制台" : "Halro Console";
  const root = document.getElementById("root")!;
  root.className = "boot";
  const message = document.createElement("div");
  message.className = "notice error";
  message.setAttribute("role", "alert");
  message.textContent = chinese
    ? "无法加载控制台语言包。请检查网络连接，然后重新加载。"
    : "The console language pack could not load. Check your connection and reload.";
  const retry = document.createElement("button");
  retry.className = "button primary";
  retry.textContent = chinese ? "重新加载" : "Reload";
  retry.onclick = () => window.location.reload();
  root.replaceChildren(message, retry);
});
