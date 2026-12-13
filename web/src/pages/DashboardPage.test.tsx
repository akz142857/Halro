import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "../api";
import type { Dashboard, OnboardingReadiness } from "../types";
import { timeContext } from "../test/fixtures";
import { DashboardPage } from "./DashboardPage";

vi.mock("../TrendChart", () => ({ default: () => <div role="img" aria-label="趋势图" /> }));

describe("DashboardPage", () => {
  beforeEach(() => {
    vi.spyOn(api, "onboardingReadiness").mockResolvedValue(onboarding());
  });

  afterEach(() => vi.restoreAllMocks());

  it("keeps micro-dollar estimates visible alongside excluded attempts", async () => {
    const data = dashboard();
    Object.assign(data.usage.today, { cost_micros_usd: 43, estimated_cost_micros_usd: 7, unknown_attempts: 1 });
    vi.spyOn(api, "dashboard").mockResolvedValue(data);
    renderPage();

    const metrics = await screen.findByLabelText("今日关键指标");
    expect(metrics).toHaveTextContent("US$0.000043");
    expect(metrics).toHaveTextContent("其中 US$0.000007 为估算 · 1 次尝试费用未知，未计入");
  });

  it("walks a never-used instance through the configuration chain", async () => {
    vi.spyOn(api, "dashboard").mockResolvedValue(dashboard({ first_value_reached: false }));
    renderPage();

    expect(await screen.findByRole("heading", { name: "开始使用 Halro" })).toBeVisible();
    const panel = (await screen.findByRole("heading", { name: "完成第一条真实请求" })).closest("section")!;
    expect(panel).toHaveTextContent("1 / 4");
    expect(within(panel).getAllByRole("listitem")).toHaveLength(4);
    expect(within(panel).getByRole("progressbar")).toHaveAttribute("aria-valuenow", "1");
    expect(panel.querySelector('li[aria-current="step"]')).toHaveTextContent("发布可调用模型");
    expect(within(panel).getByRole("link", { name: "新建模型部署" })).toHaveAttribute("href", "/admin/deployments?intent=create&onboarding=first-request");
    expect(within(panel).getByText("凭据和服务商已配置。测试模型部署时会验证连接。")).toBeVisible();
    expect(within(panel).getByText("签发具备推理权限的网关密钥后，即可验证请求。")).toBeVisible();
    expect(screen.getByText("网关可接收请求")).toBeVisible();
    expect(screen.queryByLabelText("今日关键指标")).not.toBeInTheDocument();
    // Before the first real request every runtime channel reads the same empty
    // instance the checklist is already describing, so the strip only competes
    // with the one action the page is asking for.
    expect(screen.queryByRole("region", { name: "实时运行状态" })).not.toBeInTheDocument();
  });

  it("drops the checklist only after the first successful request", async () => {
    const used = dashboard();
    used.usage.watermark_sequence = 42;
    vi.spyOn(api, "dashboard").mockResolvedValue(used);
    renderPage();

    expect(await screen.findByText("告警投递")).toBeVisible();
    expect(screen.queryByRole("heading", { name: "完成第一条真实请求" })).not.toBeInTheDocument();
    expect(api.onboardingReadiness).not.toHaveBeenCalled();
  });

  it("switches the header and content together when readiness sees the first success before the dashboard", async () => {
    const dashboardRequest = vi.spyOn(api, "dashboard").mockResolvedValue(dashboard({ first_value_reached: false }));
    vi.mocked(api.onboardingReadiness).mockResolvedValue(onboarding({ state: "first_value_reached", completed_goals: 4 }));
    renderPage();

    expect(await screen.findByRole("heading", { name: "运行总览" })).toBeVisible();
    expect(screen.queryByRole("heading", { name: "开始使用 Halro" })).not.toBeInTheDocument();
    expect(screen.getByLabelText("今日关键指标")).toBeVisible();
    expect(dashboardRequest).toHaveBeenCalledTimes(2);
  });

  it("keeps a failed first request visible with recovery evidence", async () => {
    const failed = dashboard({ first_value_reached: false });
    failed.usage.watermark_sequence = 42;
    failed.usage.today.attempts = 1;
    vi.spyOn(api, "dashboard").mockResolvedValue(failed);
    vi.mocked(api.onboardingReadiness).mockResolvedValue(onboarding({
      state: "verify_failed",
      completed_goals: 3,
      goals: [
        { key: "connect_provider", state: "complete", detail_code: "provider_ready", action_href: "/admin/providers" },
        { key: "publish_model", state: "complete", detail_code: "model_ready", action_href: "/admin/deployments" },
        { key: "grant_access", state: "complete", detail_code: "access_ready", action_href: "/admin/projects" },
        { key: "verify_request", state: "error", detail_code: "request_failed", action_href: "/admin/developer?onboarding=first-request" },
      ],
      last_verification: {
        outcome: "provider_error", request_id: "request_failed", http_status: 502,
        error_class: "upstream_timeout", completed_at: "2026-08-08T10:00:00Z",
      },
    }));
    renderPage();

    const panel = (await screen.findByRole("heading", { name: "完成第一条真实请求" })).closest("section")!;
    expect(panel).toHaveTextContent("上一条验证请求未成功");
    expect(panel).toHaveTextContent("request_failed");
    expect(panel).toHaveTextContent("upstream_timeout");
    expect(within(panel).getByRole("link", { name: "打开开发者工作台" })).toBeVisible();
  });

  it("shows the real alert and WAL queue state and marks failures unhealthy", async () => {
    vi.spyOn(api, "dashboard").mockResolvedValue(dashboard({
      alerts: { Accepted: 12, Delivered: 8, Failed: 2, Dropped: 1, Queued: 4, QueueCapacity: 16, Endpoints: 2, UnhealthyEndpoints: 1, UnknownEndpoints: 0 },
      wal: { batches: 20, records: 40, errors: 1, syncs: 20, sync_seconds: 0.08, queue_depth: 3, queue_capacity: 16 },
    }));
    renderPage();

    const alertRow = (await screen.findByText("告警投递")).closest(".status-row")!;
    expect(alertRow).toHaveTextContent("4 条排队 · 1 个目标异常");
    expect(alertRow.querySelector(".status-dot")).toHaveClass("bad");

    const walRow = screen.getByText("持久化计费").closest(".status-row")!;
    expect(walRow).toHaveTextContent("3 条排队 · 1 次错误");
    expect(walRow.querySelector(".status-dot")).toHaveClass("bad");
  });

  it("reports idle healthy channels as ready", async () => {
    vi.spyOn(api, "dashboard").mockResolvedValue(dashboard());
    renderPage();

    const alertRow = (await screen.findByText("告警投递")).closest(".status-row")!;
    const walRow = screen.getByText("持久化计费").closest(".status-row")!;
    expect(alertRow).toHaveTextContent("就绪");
    expect(walRow).toHaveTextContent("就绪");
    expect(alertRow.querySelector(".status-dot")).toHaveClass("ok");
    expect(walRow.querySelector(".status-dot")).toHaveClass("ok");
  });

  it("does not label an unverified alert destination healthy", async () => {
    const data = dashboard();
    data.alerts.UnknownEndpoints = 1;
    vi.spyOn(api, "dashboard").mockResolvedValue(data);
    renderPage();

    const alertRow = (await screen.findByText("告警投递")).closest(".status-row")!;
    expect(alertRow).toHaveTextContent("1 个目标尚未验证投递");
    expect(alertRow.querySelector(".status-dot")).not.toBeInTheDocument();
  });


  // Anomaly timestamps are rendered in that same zone, not the browser's, so
  // they line up with the totals above them.
  it("renders anomaly timestamps in the accounting zone", async () => {
    const data = dashboard();
    data.time_context = timeContext({ accounting_timezone: "Asia/Shanghai" });
    data.usage.recent_anomalies = [{
      request_id: "req_anomaly",
      attempt_id: "attempt_anomaly",
      completed_at: "2026-08-05T17:30:00Z",
      project_id: "project_a",
      status: "error",
      error_class: "upstream_timeout",
      retry_count: 0,
      fallback_count: 0,
    }];
    vi.spyOn(api, "dashboard").mockResolvedValue(data);
    renderPage();

    // 17:30Z is 01:30 the next day in Shanghai; in UTC it would read 08-05 17:30.
    const stamp = await screen.findByText(/08\/06 01:30/);
    expect(stamp).toBeInTheDocument();
  });



  it("renders empty states when collection fields are null", async () => {
    const empty = dashboard();
    empty.usage.hourly = null as unknown as Dashboard["usage"]["hourly"];
    empty.usage.recent_anomalies = null as unknown as Dashboard["usage"]["recent_anomalies"];
    empty.governance.budget.items = null as unknown as Dashboard["governance"]["budget"]["items"];
    empty.governance.capacity.items = null as unknown as Dashboard["governance"]["capacity"]["items"];
    vi.spyOn(api, "dashboard").mockResolvedValue(empty);
    renderPage();

    expect(await screen.findByText("最近请求异常")).toBeInTheDocument();
    expect(screen.getByText("今天没有失败、重试或路由回退")).toBeInTheDocument();
  });

  it("uses roving tab focus and exposes the active trend panel", async () => {
    vi.spyOn(api, "dashboard").mockResolvedValue(dashboard());
    renderPage();

    const requests = await screen.findByRole("tab", { name: "请求结果" });
    const success = screen.getByRole("tab", { name: "请求成功率" });
    expect(requests).toHaveAttribute("tabindex", "0");
    expect(success).toHaveAttribute("tabindex", "-1");
    requests.focus();
    fireEvent.keyDown(requests, { key: "ArrowRight" });
    expect(success).toHaveFocus();
    expect(success).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tabpanel", { name: "请求成功率" })).toBeVisible();
  });
});

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(["session"], {
    username: "admin", role: "administrator", locale: "system", appearance: "dark",
    csrf_token: "csrf", absolute_expires_at: "x", idle_expires_at: "x",
  });
  return render(<QueryClientProvider client={client}><DashboardPage /></QueryClientProvider>);
}

function dashboard(overrides: Partial<Dashboard> = {}): Dashboard {
  return {
    first_value_reached: true,
    usage: {
      today: { hour: "2026-08-03T00:00:00Z", requests: 0, request_errors: 0, request_latency_samples: 0, request_latency_p50_millis: 0, request_latency_p95_millis: 0, attempts: 0, input_tokens: 0, output_tokens: 0, cost_micros_usd: 0, unknown_attempts: 0, errors: 0, latency_millis: 0 },
      hourly: [], active_requests: 0, watermark_sequence: 0,
      breakdowns: {
        project: { calls: [], cost: [], errors: [] }, provider: { calls: [], cost: [], errors: [] },
        requested_model: { calls: [], cost: [], errors: [] }, provider_model: { calls: [], cost: [], errors: [] },
      },
      recent_anomalies: [],
    },
    governance: {
      policy_rejections: { route_capability: 0, rpm: 0, tpm: 0, project_concurrency: 0, provider_concurrency: 0, deployment_concurrency: 0, budget: 0, run_budget: 0, token_guard: 0, total: 0 },
      budget: { at_risk: 0, items: [] },
      capacity: { at_risk: 0, items: [] },
    },
    resource_labels: {},
    accounting_status: 0,
    runtime: { accepting_traffic: true, draining: false, activation: { stale: false, generation: 1, domains: [] } },
    time_context: timeContext(),
    alerts: { Accepted: 0, Delivered: 0, Failed: 0, Dropped: 0, Queued: 0, QueueCapacity: 16, Endpoints: 1, UnhealthyEndpoints: 0, UnknownEndpoints: 0 },
    wal: { batches: 0, records: 0, errors: 0, syncs: 0, sync_seconds: 0.08, queue_depth: 0, queue_capacity: 16 },
    ...overrides,
  };
}

function onboarding(overrides: Partial<OnboardingReadiness> = {}): OnboardingReadiness {
  return {
    version: 1,
    state: "configuring",
    completed_goals: 1,
    total_goals: 4,
    evaluated_at: "2026-08-08T10:00:00Z",
    goals: [
      { key: "connect_provider", state: "complete", detail_code: "provider_configured", action_href: "/admin/providers" },
      { key: "publish_model", state: "current", detail_code: "deployment_missing", action_href: "/admin/deployments?intent=create&onboarding=first-request" },
      { key: "grant_access", state: "blocked", detail_code: "access_waiting_for_model", action_href: "/admin/projects" },
      { key: "verify_request", state: "blocked", detail_code: "request_waiting_for_access", action_href: "/admin/developer?onboarding=first-request" },
    ],
    ...overrides,
  };
}
