import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, api } from "../api";
import { navigate, navigationConfirmationEvent } from "../navigation";
import { PoliciesPage } from "./PoliciesPage";
import { NotificationProvider } from "../notifications";
import { ProjectsPage } from "./ProjectsPage";
import type { MFAStatus } from "../types";

const tokenGuardPolicy = {
  id: "tgp_1", name: "Production guard", enabled: true, action: "alert", revision: 1,
};
const redactionPolicy = {
  id: "rp_1", name: "Strict redaction", enabled: true, mode: "strict", rules: [], revision: 1,
};

function project(overrides: Record<string, unknown> = {}) {
  return {
    id: "prj_1", name: "Inference", enabled: true, allowed_models: ["chat"], rpm: 60, tpm: 1000,
    max_concurrency: 8, daily_budget_micros_usd: 0, max_input_tokens: 0, max_output_tokens: 0,
    max_request_bytes: 0, max_stream_duration: 0, deferred_responses: false, max_deferred_queue: 0, allowed_cidrs: [], redaction_policy_id: "",
    token_guard_policy_id: "", revision: 1, created_at: "", updated_at: "", ...overrides,
  };
}

function deployment(id: string, overrides: Record<string, unknown> = {}) {
  return { id, name: id, provider_id: "prv_1", provider_model: "gpt-test", enabled: true, revision: 1, ...overrides };
}

function gatewayKey(overrides: Record<string, unknown> = {}) {
  return {
    id: "key_1", project_id: "prj_1", name: "service-a", enabled: true,
    created_at: "2026-01-01T00:00:00Z", revision: 1, ...overrides,
  };
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={client}><NotificationProvider><ProjectsPage /></NotificationProvider></QueryClientProvider>);
}

describe("projects page", () => {
  beforeEach(() => {
    vi.spyOn(api, "projects").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "projectsPage").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "keysPage").mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.spyOn(api, "routes").mockResolvedValue({ items: [], next_cursor: "" });
    // The alias picker counts effective candidates, so it reads the deployments
    // an enabled route names as well as the routes themselves.
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.spyOn(api, "tokenGuardPolicies").mockResolvedValue({ items: [tokenGuardPolicy], next_cursor: "" } as never);
    vi.spyOn(api, "redactionPolicies").mockResolvedValue({ items: [redactionPolicy], next_cursor: "" } as never);
    vi.spyOn(api, "tokenGuardPoliciesPage").mockResolvedValue({ items: [tokenGuardPolicy], next_cursor: "" } as never);
    vi.spyOn(api, "redactionPoliciesPage").mockResolvedValue({ items: [redactionPolicy], next_cursor: "" } as never);
  });

  afterEach(() => vi.restoreAllMocks());

  it("links administrators to AI configuration from the projects header", async () => {
    renderPage();
    await screen.findByRole("button", { name: "创建第一个项目" });
    expect(screen.getByRole("link", { name: "AI 配置向导" })).toHaveAttribute("href", "/admin/settings/ai-configuration");
  });

  it("guides the operator to routes before creating the first key when the authorized route is disabled", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project({ rpm: 0 })], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ items: [
      { id: "route_chat", public_model: "chat", deployment_id: "dep_chat", enabled: false },
      { id: "route_other", public_model: "other", deployment_id: "dep_chat", enabled: true },
    ], next_cursor: "" } as never);
    vi.mocked(api.deployments).mockResolvedValue({ items: [deployment("dep_chat")], next_cursor: "" } as never);
    renderPage();

    const status = await screen.findByRole("region", { name: "调用状态" });
    expect(await within(status).findByText("已授权的模型没有启用的路由")).toBeVisible();
    expect(within(status).getByText("已授权 1 个模型")).toBeVisible();
    expect(within(status).getByText("0 个模型有可用路由")).toBeVisible();
    expect(within(status).getByRole("link", { name: "查看模型路由" })).toHaveAttribute("href", "/admin/routes");
    const keys = screen.getByRole("region", { name: "网关密钥" });
    expect(within(keys).getByRole("button", { name: "创建第一枚网关密钥" })).toBeVisible();
    expect(screen.getAllByRole("button", { name: /创建.*密钥/ })).toHaveLength(1);
    expect(within(screen.getByRole("region", { name: "项目列表" })).getByText(/项目请求速率未设上限/)).toBeVisible();
  });

  it.each([
    { items: [], next_cursor: "", verdict: "下一步是创建网关密钥" },
    { items: [gatewayKey({ scopes: ["outcome:write"] })], next_cursor: "", verdict: "缺少有效的推理密钥" },
    { items: [gatewayKey({ expires_at: "2020-01-01T00:00:00Z" })], next_cursor: "", verdict: "缺少有效的推理密钥" },
    { items: [gatewayKey({ enabled: false })], next_cursor: "", verdict: "推理密钥已禁用" },
    { items: [gatewayKey({ enabled: false })], next_cursor: "key_1", verdict: "还需检查其余网关密钥" },
    { items: [gatewayKey({ scopes: [] })], next_cursor: "", verdict: "调用配置已就绪" },
  ])("shows $verdict for the loaded gateway keys once a route is available", async ({ items, next_cursor, verdict }) => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ items: [
      { id: "route_chat", public_model: "chat", deployment_id: "dep_chat", enabled: true },
    ], next_cursor: "" } as never);
    vi.mocked(api.deployments).mockResolvedValue({ items: [deployment("dep_chat")], next_cursor: "" } as never);
    vi.mocked(api.keysPage).mockResolvedValue({ items, next_cursor } as never);
    renderPage();

    const status = await screen.findByRole("region", { name: "调用状态" });
    expect(await within(status).findByText(verdict)).toBeVisible();
    expect(within(status).getByText("1 个模型有可用路由")).toBeVisible();
  });

  it("distinguishes a withheld target from an unavailable route read", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ items: [
      { id: "route_chat", public_model: "chat", deployment_id: "dep_chat", enabled: true, withheld: { kind: "reference", reason: "pricing_quarantined" } },
    ], next_cursor: "" } as never);
    vi.mocked(api.deployments).mockRejectedValueOnce(new ApiError(500, "request failed (500)", "", ""));
    vi.mocked(api.deployments).mockResolvedValue({ items: [deployment("dep_chat")], next_cursor: "" } as never);
    renderPage();

    const status = await screen.findByRole("region", { name: "调用状态" });
    expect(await within(status).findByText("暂时无法确认路由状态")).toBeVisible();
    expect(within(status).queryByText("0 个模型有可用路由")).not.toBeInTheDocument();
    fireEvent.click(within(status).getByRole("button", { name: "重试" }));
    expect(await within(status).findByText("已授权的模型没有可用的路由目标")).toBeVisible();
  });

  it("selects a routable alias by default when generating connection instructions", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project({ allowed_models: ["disabled-chat", "chat"] })], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ items: [
      { id: "route_chat", public_model: "chat", deployment_id: "dep_chat", enabled: true },
    ], next_cursor: "" } as never);
    vi.mocked(api.deployments).mockResolvedValue({ items: [deployment("dep_chat")], next_cursor: "" } as never);
    vi.spyOn(api, "developerConfig").mockResolvedValue({ gateway_base_url: "https://gateway.example", enabled: true });
    renderPage();

    await screen.findByText("1 个模型有可用路由");
    fireEvent.click(screen.getByRole("button", { name: "生成接入说明" }));
    expect(within(screen.getByRole("dialog")).getByRole("combobox", { name: "模型" })).toHaveValue("chat");
  });

  it("opens AI integration for each selected project without requiring write access", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project({ enabled: false })], next_cursor: "" } as never);
    const config = vi.spyOn(api, "developerConfig").mockResolvedValue({ gateway_base_url: "https://gateway.example", enabled: false });
    const mint = vi.spyOn(api, "createKey");
    const execute = vi.spyOn(api, "developerExecute");
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    client.setQueryData(["session"], { username: "viewer", role: "read_only" });
    render(<QueryClientProvider client={client}><NotificationProvider><ProjectsPage /></NotificationProvider></QueryClientProvider>);
    const entry = await screen.findByRole("button", { name: "生成接入说明" });
    expect(screen.queryByRole("link", { name: "AI 配置向导" })).not.toBeInTheDocument();
    expect(entry).toBeEnabled();
    entry.focus();
    fireEvent.click(entry);
    const dialog = screen.getByRole("dialog", { name: "生成接入说明" });
    expect(within(dialog).getByText("Inference")).toBeVisible();
    expect(within(dialog).getByText("项目已停用，启用后可导出接入说明。")).toBeVisible();
    expect(within(dialog).getByRole("button", { name: "复制接入说明" })).toBeDisabled();
    await waitFor(() => expect(config).toHaveBeenCalledOnce());
    expect(mint).not.toHaveBeenCalled();
    expect(execute).not.toHaveBeenCalled();
    fireEvent.keyDown(document, { key: "Escape" });
    expect(screen.queryByRole("dialog", { name: "生成接入说明" })).not.toBeInTheDocument();
    expect(entry).toHaveFocus();
  });

  it("opens the create form after the policies page filled the shared cache", async () => {
    // The policies page pages the same resources through useInfiniteQuery. Sharing a query
    // key would hand this page {pages} instead of {items} and blank the whole console.
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const policies = render(<QueryClientProvider client={client}><PoliciesPage /></QueryClientProvider>);
    expect(await screen.findByText("Production guard")).toBeVisible();
    policies.unmount();

    render(<QueryClientProvider client={client}><ProjectsPage /></QueryClientProvider>);
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(screen.getByRole("heading", { name: "创建项目" })).toBeVisible();
    await waitFor(() => expect(screen.getByRole("option", { name: /Production guard/ })).toBeInTheDocument());
    expect(screen.getByRole("option", { name: /Strict redaction/ })).toBeInTheDocument();
  });

  it("authorizes one public model alias instead of exposing each candidate route", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_openai", public_model: "chat", deployment_id: "dep_openai", strategy: "ordered", enabled: true },
      { id: "rt_azure", public_model: "chat", deployment_id: "dep_azure", strategy: "ordered", enabled: true },
      { id: "rt_disabled", public_model: "chat", deployment_id: "dep_retired", strategy: "ordered", enabled: false },
      { id: "rt_embed", public_model: "embedding", deployment_id: "dep_embed", strategy: "round_robin", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [
      deployment("dep_openai"), deployment("dep_azure"), deployment("dep_retired"), deployment("dep_embed"),
    ] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(await screen.findByText("允许的公共模型别名")).toBeVisible();
    expect(screen.queryByRole("searchbox", { name: "搜索模型别名或路由 ID" })).not.toBeInTheDocument();
    expect(await screen.findAllByRole("checkbox", { name: /chat/ })).toHaveLength(1);
    expect(screen.getByRole("checkbox", { name: /chat/ })).toHaveAccessibleName(/2 个目标/);
    expect(screen.queryByRole("checkbox", { name: /rt_openai/ })).not.toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: /embedding/ })).toBeVisible();
  });

  // The count already ignored disabled routes; the strategy beside it did not,
  // so one retired row with the other strategy blanked the label rather than
  // describing the routes that actually serve the alias.
  it("describes the alias by its enabled routes alone", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_live", public_model: "chat", deployment_id: "dep_live", strategy: "round_robin", enabled: true },
      { id: "rt_live_two", public_model: "chat", deployment_id: "dep_live_two", strategy: "round_robin", enabled: true },
      { id: "rt_retired", public_model: "chat", deployment_id: "dep_retired", strategy: "ordered", enabled: false },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [
      deployment("dep_live"), deployment("dep_live_two"), deployment("dep_retired"),
    ] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(await screen.findByText("允许的公共模型别名")).toBeVisible();
    expect(await screen.findByRole("checkbox", { name: /chat/ })).toHaveAccessibleName(/2 个目标 · 轮询/);
  });

  // The label said "1 enabled route · ordered failover" for an alias with one
  // target, which named a fallback rule where there is nothing to fall back to.
  it("says a single-target alias has no failover, and names no strategy", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_only", public_model: "chat", deployment_id: "dep_only", strategy: "ordered", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [deployment("dep_only")] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    const alias = await screen.findByRole("checkbox", { name: /chat/ });
    expect(alias).toHaveAccessibleName(/单一目标 · 无回退/);
    expect(alias).not.toHaveAccessibleName(/顺序回退/);
  });

  // The count is of candidates the gateway would reach, not of enabled routes:
  // it drops a candidate whose deployment is off and one whose probe failed, so
  // counting rows would promise two targets where the engine has one.
  it("counts effective candidates rather than enabled routes", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_serving", public_model: "chat", deployment_id: "dep_serving", strategy: "ordered", enabled: true },
      { id: "rt_probe_failed", public_model: "chat", deployment_id: "dep_unhealthy", strategy: "ordered", enabled: true },
      { id: "rt_switched_off", public_model: "chat", deployment_id: "dep_off", strategy: "ordered", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [
      deployment("dep_serving"),
      deployment("dep_unhealthy", { probe: { state: "unhealthy" } }),
      deployment("dep_off", { enabled: false }),
    ] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(await screen.findByRole("checkbox", { name: /chat/ })).toHaveAccessibleName(/单一目标 · 无回退/);
  });

  // `not_probed` is not a failed probe: the gateway routes to a deployment no
  // probe has answered for yet, so the picker has to count it too.
  it("counts a candidate no probe has answered for yet", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_probed", public_model: "chat", deployment_id: "dep_probed", strategy: "ordered", enabled: true },
      { id: "rt_unprobed", public_model: "chat", deployment_id: "dep_unprobed", strategy: "ordered", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [
      deployment("dep_probed", { probe: { state: "healthy" } }),
      deployment("dep_unprobed", { probe: { state: "not_probed" } }),
    ] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(await screen.findByRole("checkbox", { name: /chat/ })).toHaveAccessibleName(/2 个目标 · 顺序回退/);
  });

  // The route list already showed such a route as withheld. The picker derived
  // its own answer from the deployment alone, so the two pages contradicted
  // each other about one alias — and the picker was the one promising a
  // fallback that does not exist.
  it("does not count a route the registry withheld", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_serving", public_model: "chat", deployment_id: "dep_serving", strategy: "ordered", enabled: true },
      // Deployment enabled, probe healthy — nothing this page could derive on
      // its own says this route is not a candidate.
      { id: "rt_drifted", public_model: "chat", deployment_id: "dep_drifted", strategy: "ordered", enabled: true,
        withheld: { kind: "capability_drift", reason: "profile_narrowed" } },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [
      deployment("dep_serving", { probe: { state: "healthy" } }),
      deployment("dep_drifted", { probe: { state: "healthy" } }),
    ] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(await screen.findByRole("checkbox", { name: /chat/ })).toHaveAccessibleName(/单一目标 · 无回退/);
  });

  // A failed read is not a fact about the configuration. This said "no usable
  // target" beside every alias when the deployments request errored, which
  // reads as a verdict on routes that are fine.
  it("does not present a failed deployments read as a configuration verdict", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_only", public_model: "chat", deployment_id: "dep_only", strategy: "ordered", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockRejectedValue(new ApiError(500, "request failed (500)", "", ""));

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    const alias = await screen.findByRole("checkbox", { name: /chat/ });
    expect(alias).toHaveAccessibleName(/目标状态读取失败/);
    expect(alias).not.toHaveAccessibleName(/没有可用目标/);
    expect(alias).not.toHaveAccessibleName(/单一目标/);
  });

  // An alias whose every enabled route points at something unusable is not
  // "no enabled routes" — the routes are there, and saying so sends the
  // operator to the wrong page.
  it("separates an alias with no usable target from one with no enabled route", async () => {
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_off", public_model: "chat", deployment_id: "dep_off", strategy: "ordered", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [
      deployment("dep_off", { enabled: false }),
    ] } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    expect(await screen.findByRole("checkbox", { name: /chat/ })).toHaveAccessibleName(/没有可用目标/);
  });

  it("places project enablement in the footer action area", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));

    const enable = screen.getByRole("checkbox", { name: /启用项目/ });
    const actions = screen.getByRole("button", { name: "创建项目" }).closest<HTMLElement>(".sticky-form-actions")!;
    expect(actions).toContainElement(enable);
    expect(within(actions).getByText("启用项目")).toBeVisible();
  });

  it("keeps budget and model access visible while folding optional controls with summaries", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByLabelText("每日预算（USD）")).toBeVisible();
    expect(within(dialog).getByText("允许的公共模型别名")).toBeVisible();
    const capacity = within(dialog).getByText("请求限制").closest("details")!;
    expect(capacity).not.toHaveAttribute("open");
    expect(capacity.querySelector("summary")).toHaveTextContent("60 RPM · 10万 TPM");
    expect(within(dialog).getByLabelText("最大并发")).not.toBeVisible();
    fireEvent.click(capacity.querySelector("summary")!);
    expect(within(dialog).getByLabelText("最大并发")).toBeVisible();
    fireEvent.change(within(dialog).getByLabelText("最大并发"), { target: { value: "12" } });
    fireEvent.click(capacity.querySelector("summary")!);
    expect(capacity.querySelector("summary")).toHaveTextContent("并发 12");
  });

  it("reveals a collapsed security section when submitting an invalid CIDR", async () => {
    const create = vi.spyOn(api, "createProject").mockResolvedValue({} as never);
    vi.mocked(api.routes).mockResolvedValue({ items: [
      { id: "rt_live", public_model: "chat", deployment_id: "dep_live", strategy: "ordered", enabled: true },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ items: [deployment("dep_live")] } as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Protected" } });
    fireEvent.click(await screen.findByRole("checkbox", { name: /chat/ }));
    const security = screen.getByText("安全与访问").closest("details")!;
    fireEvent.click(security.querySelector("summary")!);
    fireEvent.change(screen.getByLabelText(/^允许的 CIDR/), { target: { value: "invalid-range" } });
    fireEvent.click(security.querySelector("summary")!);
    fireEvent.submit(screen.getByRole("button", { name: "创建项目" }).closest("form")!);
    await waitFor(() => expect(security).toHaveAttribute("open"));
    expect(screen.getByLabelText(/^允许的 CIDR/)).toHaveAttribute("aria-invalid", "true");
    await waitFor(() => expect(screen.getByLabelText(/^允许的 CIDR/)).toHaveFocus());
    expect(create).not.toHaveBeenCalled();
  });

  it("retains configured run ceilings and queue depth in collapsed summaries", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    const run = screen.getByText("运行治理", { selector: ".disclosure-title" }).closest("details")!;
    fireEvent.click(run.querySelector("summary")!);
    fireEvent.click(within(run).getByRole("checkbox"));
    fireEvent.change(screen.getByLabelText("最大活跃 Runs"), { target: { value: "25" } });
    fireEvent.change(screen.getByLabelText("最大开放 Work Units"), { target: { value: "40" } });
    fireEvent.click(run.querySelector("summary")!);
    expect(run.querySelector("summary")).toHaveTextContent("Runs ≤ 25 · Work Units ≤ 40");
    expect(screen.getByLabelText("最大活跃 Runs")).not.toBeVisible();

    const deferred = screen.getByText("延迟取回", { selector: ".disclosure-title" }).closest("details")!;
    fireEvent.click(deferred.querySelector("summary")!);
    fireEvent.click(within(deferred).getByRole("checkbox"));
    fireEvent.change(screen.getByLabelText(/^队列深度/), { target: { value: "30" } });
    fireEvent.click(deferred.querySelector("summary")!);
    expect(deferred.querySelector("summary")).toHaveTextContent("已启用 · 队列 30");
  });

  it("renders a project whose allowed_models came back as null", async () => {
    // The admin API accepts a project without allowed_models and serialises it as null;
    // dereferencing it used to throw during render and blank the whole console.
    vi.mocked(api.projectsPage).mockResolvedValue({
      items: [project({ name: "NoRoutes", allowed_models: null })],
      next_cursor: "",
    } as never);

    renderPage();

    expect(await screen.findByRole("heading", { name: /NoRoutes/ })).toBeVisible();
    expect(screen.getByText("允许的公共模型别名").nextSibling).toHaveTextContent("无");
  });

  it("keeps the policies page working after the project form filled the shared cache", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const projects = render(<QueryClientProvider client={client}><ProjectsPage /></QueryClientProvider>);
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    await waitFor(() => expect(screen.getByRole("option", { name: /Production guard/ })).toBeInTheDocument());
    projects.unmount();

    render(<QueryClientProvider client={client}><PoliciesPage /></QueryClientProvider>);
    expect(await screen.findByText("Production guard")).toBeVisible();
  });

  it("follows next_cursor so a project past the first page stays reachable", async () => {
    // An unpaged list is truncated at 50 by the server. A project that never renders is a
    // project whose budget and keys nobody can administer.
    vi.mocked(api.projectsPage)
      .mockResolvedValueOnce({ items: [project()], next_cursor: "prj_1" } as never)
      .mockResolvedValueOnce({ items: [project({ id: "prj_2", name: "Batch" })], next_cursor: "" } as never);

    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "加载更多" }));
    expect(await screen.findByText("Batch")).toBeVisible();
    expect(api.projectsPage).toHaveBeenLastCalledWith("?limit=50&cursor=prj_1");
  });

  it.each([
    [true, "禁用项目", false],
    [false, "启用项目", true],
  ])("switches project status from the detail actions without changing its policy (%s)", async (enabled, actionLabel, nextEnabled) => {
    const current = project({
      enabled,
      allowed_models: ["chat"],
      allowed_cidrs: ["10.0.0.0/8"],
      max_input_tokens: 128_000,
      max_output_tokens: 16_384,
      max_request_bytes: 1_048_576,
      max_stream_duration: 600_000_000_000,
      deferred_responses: false, max_deferred_queue: 0,
      redaction_policy_id: "rp_1",
      token_guard_policy_id: "tgp_1",
    });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    const update = vi.spyOn(api, "updateProject").mockResolvedValue({ ...current, enabled: nextEnabled } as never);

    renderPage();
    expect(await screen.findByText(enabled ? "已启用" : "已禁用", { selector: ".detail-title .badge" })).toHaveClass(enabled ? "good" : "muted");
    if (enabled) fireEvent.click(screen.getByLabelText("更多项目操作"));
    fireEvent.click(await screen.findByRole("button", { name: actionLabel }));
    // Disabling a project revokes every gateway key under it at once, so it asks
    // first; enabling one restores nothing that was not already configured.
    if (enabled) {
      const dialog = await screen.findByRole("alertdialog");
      fireEvent.click(within(dialog).getByRole("button", { name: actionLabel }));
    }

    await waitFor(() => expect(update).toHaveBeenCalledWith("prj_1", {
      name: "Inference",
      enabled: nextEnabled,
      allowed_models: ["chat"],
      rpm: 60,
      tpm: 1000,
      max_concurrency: 8,
      daily_budget_micros_usd: 0,
      max_input_tokens: 128_000,
      max_output_tokens: 16_384,
      max_request_bytes: 1_048_576,
      max_stream_duration_seconds: 600,
      // Carried through, not defaulted: a toggle on one field must not silently
      // switch deferred responses off.
      deferred_responses: false,
      max_deferred_queue: 0,
      allowed_cidrs: ["10.0.0.0/8"],
      redaction_policy_id: "rp_1",
      token_guard_policy_id: "tgp_1",
    }, '"1"', { currentPassword: "", totpCode: "" }));
  });

  // A project that had deferred responses turned on must still have them turned
  // on after an unrelated toggle. The update body carries the whole project, so
  // a field left out of it is a field set back to zero — which for this one
  // means silently switching the feature off.
  it("keeps deferred responses on when the status is toggled", async () => {
    const current = project({
      enabled: true,
      allowed_cidrs: ["10.0.0.0/8"],
      max_input_tokens: 128_000,
      max_output_tokens: 16_384,
      max_request_bytes: 1_048_576,
      max_stream_duration: 600_000_000_000,
      deferred_responses: true, max_deferred_queue: 250,
      redaction_policy_id: "rp_1",
      token_guard_policy_id: "tgp_1",
    });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    const update = vi.spyOn(api, "updateProject").mockResolvedValue({ ...current, enabled: false } as never);

    renderPage();
    fireEvent.click(await screen.findByLabelText("更多项目操作"));
    fireEvent.click(screen.getByRole("button", { name: "禁用项目" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "禁用项目" }));

    await waitFor(() => expect(update).toHaveBeenCalledWith(
      "prj_1",
      expect.objectContaining({ deferred_responses: true, max_deferred_queue: 250 }),
      '"1"',
      { currentPassword: "", totpCode: "" },
    ));
  });

  it("states how many gateway keys a project disable takes down", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    vi.mocked(api.keysPage).mockResolvedValue({
      items: [gatewayKey(), gatewayKey({ id: "key_2", name: "service-b" })], next_cursor: "",
    } as never);

    renderPage();
    await waitFor(() => expect(screen.getByText("service-b")).toBeVisible());
    fireEvent.click(screen.getByLabelText("更多项目操作"));
    fireEvent.click(screen.getByRole("button", { name: "禁用项目" }));

    expect(await screen.findByText(/该项目下已创建的 2 个网关密钥/)).toBeVisible();
  });

  it("mints one key even when Enter submits the create form repeatedly", async () => {
    // The submit button is disabled while in flight, but Enter inside a field bypasses it.
    // Each extra key is live and its plaintext is never shown to anyone.
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    let resolve: (value: unknown) => void = () => {};
    const createKey = vi.spyOn(api, "createKey").mockReturnValue(
      new Promise((settle) => { resolve = settle; }) as never,
    );

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    expect(screen.getByRole("checkbox", { name: "调用模型" })).toBeVisible();
    const nameField = screen.getByLabelText(/密钥名称/);
    fireEvent.change(nameField, { target: { value: "service-a" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    const form = nameField.closest("form")!;
    await waitFor(() => expect(screen.getByRole("button", { name: "生成密钥" })).toBeEnabled());
    fireEvent.submit(form);
    await waitFor(() => expect(createKey).toHaveBeenCalledTimes(1));
    fireEvent.submit(form);
    fireEvent.submit(form);

    await waitFor(() => expect(createKey).toHaveBeenCalledTimes(1));
    resolve({ data: { key: "gw_secret", metadata: gatewayKey() }, etag: "" });
  });

  it.each(["pending", "error"] as const)("does not mint a key while MFA enrollment is %s and resumes only with the enrolled factor", async (state) => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    const enabled: MFAStatus = { enabled: true, policy: "optional", required: false, authenticators: [] };
    let resolveStatus: (value: MFAStatus) => void = () => {};
    const status = vi.spyOn(api, "mfaStatus");
    if (state === "pending") status.mockImplementationOnce(() => new Promise<MFAStatus>((resolve) => { resolveStatus = resolve; }));
    else status.mockRejectedValueOnce(new Error("synthetic MFA lookup failed"));
    status.mockResolvedValue(enabled);
    const mint = vi.spyOn(api, "createKey").mockResolvedValue({ data: { key: "gw_secret", metadata: gatewayKey() }, etag: "" } as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    const name = screen.getByLabelText(/密钥名称/);
    fireEvent.change(name, { target: { value: "service-a" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    const generate = screen.getByRole("button", { name: "生成密钥" });
    if (state === "error") await screen.findByRole("button", { name: "重试" });
    expect(generate).toBeDisabled();
    fireEvent.click(generate);
    fireEvent.submit(name.closest("form")!);
    expect(mint).not.toHaveBeenCalled();
    expect(status).toHaveBeenCalledOnce();
    if (state === "pending") resolveStatus(enabled);
    else fireEvent.click(screen.getByRole("button", { name: "重试" }));
    const code = await screen.findByLabelText(/^身份验证器验证码/);
    expect(generate).toBeDisabled();
    fireEvent.submit(name.closest("form")!);
    expect(mint).not.toHaveBeenCalled();
    fireEvent.change(code, { target: { value: "123456" } });
    expect(generate).toBeEnabled();
    fireEvent.click(generate);
    await waitFor(() => expect(mint).toHaveBeenCalledOnce());
    expect(mint.mock.calls[0][3]).toEqual({ currentPassword: "a passphrase", totpCode: "123456" });
  });

  it("cannot configure discovery without inference", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    const inference = screen.getByRole("checkbox", { name: "调用模型" });
    const discovery = screen.getByRole("checkbox", { name: "发现模型" });

    expect(inference).toBeChecked();
    expect(discovery).not.toBeChecked();
    fireEvent.click(discovery);
    expect(inference).toBeChecked();
    expect(discovery).toBeChecked();
    fireEvent.click(inference);
    expect(inference).not.toBeChecked();
    expect(discovery).not.toBeChecked();
    fireEvent.click(discovery);
    expect(inference).toBeChecked();
    expect(discovery).toBeChecked();
    fireEvent.click(discovery);
    expect(inference).toBeChecked();
    expect(discovery).not.toBeChecked();
  });

  it("explains permissions individually and keeps collapsed governance selections in the key payload", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    const mint = vi.spyOn(api, "createKey").mockResolvedValue({ data: { key: "gw_secret", metadata: gatewayKey() }, etag: "" } as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    const scopes = screen.getByRole("group", { name: "权限范围" });
    expect(within(scopes).getByRole("checkbox", { name: "调用模型" })).toBeChecked();
    expect(within(scopes).getByRole("checkbox", { name: "发现模型" })).toHaveAccessibleDescription(/同时选中“调用模型”/);
    const summary = within(scopes).getByText("运行治理");
    // jsdom does not implement a summary's native toggle action.
    const disclosure = summary.closest("details")!;
    expect(disclosure.open).toBe(false);
    expect(within(scopes).getByRole("checkbox", { name: "上报业务结果" })).not.toBeVisible();
    disclosure.open = true;
    fireEvent(disclosure, new Event("toggle"));
    expect(within(scopes).getAllByRole("checkbox")).toHaveLength(7);
    fireEvent.click(within(scopes).getByText("上报业务结果"));
    expect(within(scopes).getByRole("checkbox", { name: "上报业务结果" })).toBeChecked();
    expect(within(scopes).getByText("已选 1 项")).toBeVisible();
    disclosure.open = false;
    fireEvent(disclosure, new Event("toggle"));
    expect(within(scopes).getByRole("checkbox", { name: "上报业务结果" })).not.toBeVisible();

    fireEvent.change(screen.getByLabelText(/密钥名称/), { target: { value: "outcome-reporter" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    await waitFor(() => expect(screen.getByRole("button", { name: "生成密钥" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "生成密钥" }));
    await waitFor(() => expect(mint).toHaveBeenCalledOnce());
    expect(mint.mock.calls[0][5]).toEqual(["inference", "outcome:write"]);
  });

  it("refuses keyboard submission without scopes and permits an outcome-only key", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    const mint = vi.spyOn(api, "createKey").mockResolvedValue({ data: { key: "gw_secret", metadata: gatewayKey() }, etag: "" } as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    const name = screen.getByLabelText(/密钥名称/);
    fireEvent.change(name, { target: { value: "outcomes-only" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    const generate = screen.getByRole("button", { name: "生成密钥" });
    await waitFor(() => expect(generate).toBeEnabled());
    fireEvent.click(screen.getByRole("checkbox", { name: "调用模型" }));
    expect(generate).toBeDisabled();
    await act(async () => { fireEvent.submit(name.closest("form")!); });
    expect(mint).not.toHaveBeenCalled();

    const disclosure = screen.getByText("运行治理", { selector: ".disclosure-title" }).closest("details")!;
    disclosure.open = true;
    fireEvent(disclosure, new Event("toggle"));
    fireEvent.click(screen.getByRole("checkbox", { name: "上报业务结果" }));
    expect(generate).toBeEnabled();
    fireEvent.submit(name.closest("form")!);
    await waitFor(() => expect(mint).toHaveBeenCalledOnce());
    expect(mint.mock.calls[0][5]).toEqual(["outcome:write"]);
  });

  it("freezes permissions while key creation is pending and restores them after an error", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    let reject = (_error: unknown) => {};
    const mint = vi.spyOn(api, "createKey").mockReturnValue(new Promise((_resolve, rejectCall) => { reject = rejectCall; }) as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    fireEvent.change(screen.getByLabelText(/密钥名称/), { target: { value: "service-a" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    await waitFor(() => expect(screen.getByRole("button", { name: "生成密钥" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "生成密钥" }));
    await waitFor(() => expect(mint).toHaveBeenCalledOnce());
    const permissions = within(screen.getByRole("group", { name: "权限范围" })).getAllByRole("checkbox", { hidden: true });
    expect(permissions).toHaveLength(7);
    permissions.forEach((permission) => expect(permission).toBeDisabled());
    await act(async () => { reject(new ApiError(503, "temporarily unavailable")); });
    await screen.findByText("无法完成请求");
    permissions.forEach((permission) => expect(permission).toBeEnabled());
    expect(screen.getByRole("checkbox", { name: "调用模型" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "发现模型" })).not.toBeChecked();
  });

  it("carries one idempotency key so a retried create cannot mint a second credential", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    const createKey = vi.spyOn(api, "createKey").mockRejectedValue(new ApiError(503, "upstream unavailable"));

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    fireEvent.change(screen.getByLabelText(/密钥名称/), { target: { value: "service-a" } });
    // Minting now asks for the operator's password, so the form cannot submit
    // until it is supplied.
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    await waitFor(() => expect(screen.getByRole("button", { name: "生成密钥" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "生成密钥" }));
    await screen.findByText("无法完成请求");
    fireEvent.click(screen.getByRole("button", { name: "生成密钥" }));
    await waitFor(() => expect(createKey).toHaveBeenCalledTimes(2));

    const [, , firstToken] = createKey.mock.calls[0];
    const [, , retryToken] = createKey.mock.calls[1];
    expect(firstToken).toBeTruthy();
    expect(retryToken).toBe(firstToken);
  });

  it("reports a failed key revocation instead of leaving the row looking untouched", async () => {
    // Silence here reads as success, and the operator walks away from a live credential.
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    vi.mocked(api.keysPage).mockResolvedValue({ items: [gatewayKey()], next_cursor: "" } as never);
    vi.spyOn(api, "deleteKey").mockRejectedValue(new ApiError(412, "resource revision conflict"));

    renderPage();
    const row = (await screen.findByText("service-a")).closest(".key-row")!;
    fireEvent.click(within(row as HTMLElement).getByRole("button", { name: "删除" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "删除" }));

    expect(await screen.findByText("无法完成请求")).toBeVisible();
  });

  it("surfaces the server's reason for a rejected project", async () => {
    // A localized "the request is invalid" alone cannot tell name from CIDR from policy.
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", enabled: true, revision: 1 },
    ] } as never);
    vi.spyOn(api, "createProject").mockRejectedValue(
      new ApiError(409, "allowed_models references unknown model alias chatt"),
    );

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Inference" } });
    fireEvent.click(await screen.findByRole("checkbox", { name: /chat/ }));
    fireEvent.click(screen.getByRole("button", { name: "创建项目" }));

    expect(await screen.findByText("allowed_models references unknown model alias chatt")).toBeVisible();
  });

  // The dialog closes on success, so the acknowledgement has nothing left on
  // the page to attach to and goes to the notification column.
  it("confirms a created project in the notification column", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", enabled: true, revision: 1 },
    ] } as never);
    const createProject = vi.spyOn(api, "createProject").mockResolvedValue({ data: project(), etag: '"1"' } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Inference" } });
    fireEvent.click(await screen.findByRole("checkbox", { name: /chat/ }));
    fireEvent.click(screen.getByRole("button", { name: "创建项目" }));

    await waitFor(() => expect(createProject).toHaveBeenCalledOnce());
    const confirmation = await screen.findByText("项目已创建");
    expect(confirmation.closest("[aria-live]")).toHaveAttribute("aria-live", "polite");
    expect(screen.getByText("Inference")).toBeVisible();
  });

  // The Gateway now applies this ceiling to the body, so the console has to be
  // able to set it — and a new project must not be handed a tighter limit than
  // the instance's that nobody chose.
  it("sends the project request-body ceiling, defaulting to the instance limit", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", enabled: true, revision: 1 },
    ] } as never);
    const createProject = vi.spyOn(api, "createProject").mockResolvedValue({ data: project(), etag: '"1"' } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Inference" } });
    fireEvent.click(await screen.findByRole("checkbox", { name: /chat/ }));
    const ceiling = screen.getByLabelText(/单请求体上限/);
    expect(ceiling).toHaveValue(0);

    fireEvent.change(ceiling, { target: { value: "2048" } });
    fireEvent.click(screen.getByRole("button", { name: "创建项目" }));
    await waitFor(() => expect(createProject).toHaveBeenCalledOnce());
    expect(createProject.mock.calls[0][0]).toMatchObject({ max_request_bytes: 2048 * 1024 });
  });

  it.each([500, 1023, 1025])("preserves an exact %i-byte ceiling during an unrelated edit", async (bytes) => {
    const current = project({ max_request_bytes: bytes });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", deployment_id: "dep_1", enabled: true, revision: 1 },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [deployment("dep_1")] } as never);
    const update = vi.spyOn(api, "updateProject").mockResolvedValue(current as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));

    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0][1]).toMatchObject({ max_request_bytes: bytes });
  });

  // The Gateway now ends a stream at this limit. It used to be written as 600 on
  // every new project from a field the form never showed, which would cut
  // streams at ten minutes on an instance whose own limit is longer.
  it("sends the project stream limit, defaulting to the instance limit", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", enabled: true, revision: 1 },
    ] } as never);
    const createProject = vi.spyOn(api, "createProject").mockResolvedValue({ data: project(), etag: '"1"' } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Inference" } });
    fireEvent.click(await screen.findByRole("checkbox", { name: /chat/ }));
    const limit = screen.getByLabelText(/流式请求时长上限/);
    expect(limit).toHaveValue(0);

    fireEvent.change(limit, { target: { value: "1800" } });
    fireEvent.click(screen.getByRole("button", { name: "创建项目" }));
    await waitFor(() => expect(createProject).toHaveBeenCalledOnce());
    expect(createProject.mock.calls[0][0]).toMatchObject({ max_stream_duration_seconds: 1800 });
  });

  it("preserves a project's stream limit during an unrelated edit", async () => {
    const current = project({ max_stream_duration: 600_000_000_000 });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", deployment_id: "dep_1", enabled: true, revision: 1 },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [deployment("dep_1")] } as never);
    const update = vi.spyOn(api, "updateProject").mockResolvedValue(current as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));
    expect(screen.getByLabelText(/流式请求时长上限/)).toHaveValue(600);
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));

    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0][1]).toMatchObject({ max_stream_duration_seconds: 600 });
  });

  it("rejects an unparsable CIDR before the request leaves the browser", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", enabled: true, revision: 1 },
    ] } as never);
    const createProject = vi.spyOn(api, "createProject");

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一个项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Inference" } });
    fireEvent.click(await screen.findByRole("checkbox", { name: /chat/ }));
    fireEvent.change(screen.getByLabelText(/允许的 CIDR/), { target: { value: "999.1.1.1/24" } });
    fireEvent.click(screen.getByRole("button", { name: "创建项目" }));

    expect(await screen.findByText("存在无法解析的 IP 或 CIDR，请检查每一项")).toBeVisible();
    expect(createProject).not.toHaveBeenCalled();
  });

  it("holds the one-time plaintext until the operator confirms it was stored", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    vi.spyOn(api, "createKey").mockResolvedValue({
      data: { key: "gw_plaintext", metadata: gatewayKey() }, etag: "",
    } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    fireEvent.change(screen.getByLabelText(/密钥名称/), { target: { value: "service-a" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    await waitFor(() => expect(screen.getByRole("button", { name: "生成密钥" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "生成密钥" }));

    expect(await screen.findByText("gw_plaintext")).toBeVisible();
    expect(screen.getByRole("button", { name: "关闭" })).toBeDisabled();
    fireEvent.keyDown(document, { key: "Escape" });
    expect(screen.getByText("gw_plaintext")).toBeVisible();

    fireEvent.click(screen.getByRole("checkbox", { name: "我已将密钥保存到安全的密钥管理器" }));
    expect(screen.getByRole("button", { name: "关闭" })).toBeEnabled();
    fireEvent.click(screen.getByRole("button", { name: "完成并清除明文" }));
    await waitFor(() => expect(screen.queryByText("gw_plaintext")).not.toBeInTheDocument());
  });

  it("marks an expired key as dead even while it is still enabled", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    vi.mocked(api.keysPage).mockResolvedValue({
      items: [gatewayKey({ expires_at: "2020-01-01T00:00:00Z" })], next_cursor: "",
    } as never);

    renderPage();

    expect(await screen.findByText(/已于.*过期/)).toBeVisible();
  });
  describe("project links", () => {
    const linked = project({ id: "prj_51", name: "Linked project" });
    function pendingProject() {
      type Result = Awaited<ReturnType<typeof api.project>>;
      let resolve!: (value: Result) => void;
      const promise = new Promise<Result>((done) => { resolve = done; });
      return { promise, resolve };
    }
    beforeEach(() => {
      window.history.replaceState({}, "", "/admin/projects?project_id=prj_51");
      const items = Array.from({ length: 50 }, (_, i) => project({ id: "prj_" + (i + 1), name: "Project " + (i + 1) }));
      vi.mocked(api.projectsPage).mockResolvedValue({ items, next_cursor: "prj_50" });
    });
    afterEach(() => window.history.replaceState({}, "", "/admin/projects"));

    it("waits for the requested project beyond the first page without reading another project's keys", async () => {
      const pending = pendingProject();
      const get = vi.spyOn(api, "project").mockReturnValue(pending.promise);
      renderPage();
      expect(within(await screen.findByRole("region", { name: "项目列表" })).getByText("Project 1")).toBeVisible();
      expect(api.keysPage).not.toHaveBeenCalled();
      await waitFor(() => expect(get).toHaveBeenCalledWith(linked.id));
      await act(async () => pending.resolve({ data: linked, etag: '"1"' }));
      expect(await screen.findByRole("heading", { name: /Linked project/ })).toBeVisible();
      expect(screen.getByRole("button", { name: /Linked project/ })).toHaveAttribute("aria-current", "true");
      expect(vi.mocked(api.keysPage).mock.calls.map(([id]) => id)).toEqual([linked.id]);
      expect(api.projectsPage).toHaveBeenCalledOnce();
    });

    it.each([
      [404, "链接指向的项目不存在或已删除。"],
      [403, "当前账号无权查看链接指向的项目。"],
    ] as const)("does not select the first project on a %i", async (code, message) => {
      vi.spyOn(api, "project").mockRejectedValue(new ApiError(code, "unavailable"));
      renderPage();
      expect(await screen.findByText(message)).toBeVisible();
      expect(api.keysPage).not.toHaveBeenCalled();
      expect(screen.queryByRole("button", { name: "编辑项目" })).toBeNull();
      fireEvent.click(screen.getByText("Project 2"));
      expect(await screen.findByRole("heading", { name: /^Project 2[^0-9]/ })).toBeVisible();
      expect(vi.mocked(api.keysPage).mock.calls.map(([id]) => id)).toEqual(["prj_2"]);
    });

    it("follows history and ignores a late response for the previous URL", async () => {
      const pending = pendingProject();
      const get = vi.spyOn(api, "project").mockReturnValueOnce(pending.promise).mockResolvedValue({ data: linked, etag: '"1"' });
      renderPage();
      await waitFor(() => expect(get).toHaveBeenCalledWith(linked.id));
      act(() => navigate("/admin/projects?project_id=prj_2"));
      expect(await screen.findByRole("heading", { name: /^Project 2[^0-9]/ })).toBeVisible();
      await act(async () => pending.resolve({ data: linked, etag: '"1"' }));
      expect(vi.mocked(api.keysPage).mock.calls.map(([id]) => id)).toEqual(["prj_2"]);
      window.history.back();
      expect(await screen.findByRole("heading", { name: /Linked project/ })).toBeVisible();
      window.history.forward();
      expect(await screen.findByRole("heading", { name: /^Project 2[^0-9]/ })).toBeVisible();
      expect(vi.mocked(api.keysPage).mock.calls.map(([id]) => id)).toEqual(["prj_2", linked.id, "prj_2"]);
    });

    it("does not offer actions for a linked project excluded by the filter", async () => {
      vi.spyOn(api, "project").mockResolvedValue({ data: linked, etag: '"1"' });
      renderPage();
      await screen.findByRole("heading", { name: /Linked project/ });
      fireEvent.change(screen.getByRole("searchbox", { name: /搜索/ }), { target: { value: "Project 2" } });
      expect(screen.queryByRole("button", { name: "编辑项目" })).toBeNull();
      expect(vi.mocked(api.keysPage).mock.calls.map(([id]) => id)).toEqual([linked.id]);
    });

    it("keeps a dirty draft on its target until navigation is confirmed", async () => {
      vi.spyOn(api, "project").mockResolvedValue({ data: linked, etag: '"1"' });
      renderPage();
      fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));
      fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Draft" } });
      const confirm = vi.fn();
      window.addEventListener(navigationConfirmationEvent, confirm, { once: true });
      act(() => navigate("/admin/projects?project_id=prj_2"));
      expect(confirm).toHaveBeenCalledOnce();
      expect(screen.getByLabelText("名称")).toHaveValue("Draft");
      act(() => confirm.mock.calls[0][0].detail.onConfirm());
      expect(await screen.findByRole("heading", { name: /^Project 2[^0-9]/ })).toBeVisible();
      expect(screen.queryByRole("dialog")).toBeNull();
    });

    it.each(["same", "other"])("preserves a new draft for the %s project when an earlier save finishes", async (target) => {
      window.history.replaceState({}, "", "/admin/projects?project_id=prj_1");
      const first = project({ name: "First" });
      const second = project({ id: "prj_2", name: "Second" });
      const saved = { ...second, name: "Saved", revision: 2 };
      vi.mocked(api.projectsPage)
        .mockResolvedValueOnce({ items: [first, second], next_cursor: "" })
        .mockResolvedValue({ items: [first, saved], next_cursor: "" });
      const pending = pendingProject();
      const update = vi.spyOn(api, "updateProject").mockReturnValueOnce(pending.promise);
      renderPage();
      fireEvent.click(await screen.findByText("Second"));
      fireEvent.click(screen.getByRole("button", { name: "编辑项目" }));
      fireEvent.change(screen.getByLabelText("名称"), { target: { value: saved.name } });
      fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));
      await waitFor(() => expect(update).toHaveBeenCalledWith(second.id, expect.objectContaining({ name: saved.name }), '"1"', expect.anything()));

      const confirm = vi.fn();
      window.addEventListener(navigationConfirmationEvent, confirm, { once: true });
      window.history.back();
      await waitFor(() => expect(confirm).toHaveBeenCalledOnce());
      act(() => confirm.mock.calls[0][0].detail.onConfirm());
      await screen.findByRole("heading", { name: /^First/ });
      if (target === "same") fireEvent.click(screen.getByText("Second"));
      fireEvent.click(screen.getByRole("button", { name: "编辑项目" }));
      const name = screen.getByLabelText("名称");
      expect(name).toHaveValue(target === "same" ? second.name : first.name);
      fireEvent.change(name, { target: { value: "New draft" } });

      await act(async () => pending.resolve({ data: saved, etag: '"2"' }));
      await waitFor(() => expect(api.projectsPage).toHaveBeenCalledTimes(2));
      expect(name).toBeVisible();
      expect(name).toHaveValue("New draft");
      if (target === "same") {
        expect(await screen.findByText("项目已在别处更新")).toBeVisible();
        expect(screen.getByRole("button", { name: "保存并应用" })).toBeDisabled();
      } else {
        expect(screen.getByRole("button", { name: "保存并应用" })).toBeEnabled();
      }
    });
  });

  it("pulls the remaining pages before filtering so a match cannot hide behind a cursor", async () => {
    // /projects rejects every parameter except cursor and limit, so the filter runs in the
    // browser. Filtering only the first page would report "no matches" for a real project.
    vi.mocked(api.projectsPage)
      .mockResolvedValueOnce({ items: [project()], next_cursor: "prj_1" } as never)
      .mockResolvedValueOnce({ items: [project({ id: "prj_2", name: "Batch" })], next_cursor: "" } as never);

    renderPage();
    const list = () => screen.getByRole("region", { name: "项目列表" });
    await waitFor(() => expect(within(list()).getByText("Inference")).toBeVisible());
    fireEvent.change(screen.getByRole("searchbox", { name: /搜索/ }), { target: { value: "batch" } });

    await waitFor(() => expect(within(list()).getByText("Batch")).toBeVisible());
    expect(within(list()).queryByText("Inference")).not.toBeInTheDocument();
    expect(api.projectsPage).toHaveBeenCalledTimes(2);
  });

  it("filters by status and says so when nothing matches", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({
      items: [project(), project({ id: "prj_2", name: "Batch" })], next_cursor: "",
    } as never);

    renderPage();
    const list = () => screen.getByRole("region", { name: "项目列表" });
    await waitFor(() => expect(within(list()).getByText("Inference")).toBeVisible());
    fireEvent.change(screen.getByRole("combobox", { name: /状态/ }), { target: { value: "disabled" } });

    expect(await screen.findByText("没有匹配结果")).toBeVisible();
    expect(within(list()).queryByText("Batch")).not.toBeInTheDocument();
  });

  it("reports how much of the list is loaded", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);

    renderPage();

    expect(await screen.findByText("已加载全部 1 个项目")).toBeVisible();
  });
  it("keeps quotas folded away so gateway keys lead the panel", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);

    renderPage();

    const summary = await screen.findByText("项目配置");
    const block = summary.closest("details")!;
    expect(block.open).toBe(false);
    // The digest has to carry the headline numbers, or collapsing hides them entirely.
    expect(block).toHaveTextContent("60 RPM · 项目每日预算未设上限");

    // The affordance is the visible control, not the browser's default marker.
    expect(within(block).getByText("查看详情")).toBeInTheDocument();
    expect(within(block).getByText("重置词元防护状态")).not.toBeVisible();

    fireEvent.click(summary);
    expect(block.open).toBe(true);
    expect(within(block).getByText("词元防护策略")).toBeVisible();
    expect(within(block).getByRole("button", { name: "重置词元防护状态" })).toBeVisible();
  });

  it("keeps the draft on its original revision when a reconnect refreshes the project during step-up", async () => {
    const original = project({ daily_budget_micros_usd: 50_000_000 });
    const updated = project({
      revision: 2, daily_budget_micros_usd: 2_000_000, allowed_models: ["batch"], allowed_cidrs: ["192.0.2.0/24"],
      token_guard_policy_id: tokenGuardPolicy.id, redaction_policy_id: redactionPolicy.id, max_input_tokens: 2048,
    });
    vi.mocked(api.projectsPage)
      .mockResolvedValueOnce({ items: [original], next_cursor: "" })
      .mockResolvedValue({ items: [updated], next_cursor: "" });
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", deployment_id: "dep_1", enabled: true },
      { id: "rt_2", public_model: "batch", deployment_id: "dep_2", enabled: true },
    ] } as never);
    const update = vi.spyOn(api, "updateProject")
      .mockRejectedValueOnce(new ApiError(401, "recent re-authentication required", "recent_reauth_required"))
      .mockResolvedValue({ data: updated, etag: '"3"' });
    const reload = vi.spyOn(api, "project").mockResolvedValue({ data: updated, etag: '"2"' });

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Renamed" } });
    const save = screen.getByRole("button", { name: "保存并应用" });
    fireEvent.click(save);
    fireEvent.change(await screen.findByLabelText(/当前密码/), { target: { value: "test-only" } });
    await waitFor(() => expect(save).toBeEnabled());
    await act(async () => {
      onlineManager.setOnline(false);
      onlineManager.setOnline(true);
    });
    await waitFor(() => expect(api.projectsPage).toHaveBeenCalledTimes(2));
    expect(await screen.findByText("项目已在别处更新")).toBeVisible();
    expect(screen.getByLabelText("名称")).toHaveValue("Renamed");
    expect(screen.getByLabelText("每日预算（USD）")).toHaveValue(50);
    expect(save).toBeDisabled();
    await act(async () => { fireEvent.submit(save.closest("form")!); });
    expect(update).toHaveBeenCalledOnce();
    expect(update.mock.calls[0][2]).toBe('"1"');

    fireEvent.click(screen.getByRole("button", { name: "重新加载项目" }));
    const confirm = screen.getByRole("alertdialog");
    expect(reload).not.toHaveBeenCalled();
    fireEvent.click(within(confirm).getByRole("button", { name: "重新加载项目" }));
    await waitFor(() => expect(screen.getByLabelText("每日预算（USD）")).toHaveValue(2));
    expect(reload).toHaveBeenCalledWith(original.id);
    expect(screen.queryByLabelText(/当前密码/)).not.toBeInTheDocument();
    expect(screen.getByLabelText("名称")).toHaveValue("Inference");
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
    expect(update).toHaveBeenLastCalledWith(original.id, expect.objectContaining({
      name: "Renamed", daily_budget_micros_usd: 2_000_000, allowed_models: ["batch"], allowed_cidrs: ["192.0.2.0/24"],
      token_guard_policy_id: tokenGuardPolicy.id, redaction_policy_id: redactionPolicy.id, max_input_tokens: 2048,
    }), '"2"', { currentPassword: "", totpCode: "" });
  });

  it("preserves an authorization draft if the updated project drops out of the active filter", async () => {
    vi.mocked(api.projectsPage)
      .mockResolvedValueOnce({ items: [project({ allowed_models: [] })], next_cursor: "" })
      .mockResolvedValue({ items: [project({ name: "Remote", revision: 2 })], next_cursor: "" });
    renderPage();
    fireEvent.change(await screen.findByRole("searchbox", { name: /搜索/ }), { target: { value: "Inference" } });
    fireEvent.click(await screen.findByRole("button", { name: "授权模型" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Draft" } });
    await act(async () => {
      onlineManager.setOnline(false);
      onlineManager.setOnline(true);
    });
    expect(await screen.findByText("没有匹配结果")).toBeVisible();
    expect(screen.getByLabelText("名称")).toHaveValue("Draft");
    expect(screen.getByRole("button", { name: "保存并应用" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "重新加载项目" }));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "取消" }));
    expect(screen.getByLabelText("名称")).toHaveValue("Draft");
  });

  it("keeps a rejected draft after a 412 and a failed reload, then lets the operator retry", async () => {
    const original = project();
    const updated = project({ revision: 2, name: "Remote" });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [original], next_cursor: "" });
    const update = vi.spyOn(api, "updateProject").mockRejectedValue(new ApiError(412, "resource revision conflict"));
    const reload = vi.spyOn(api, "project")
      .mockRejectedValueOnce(new ApiError(503, "unavailable"))
      .mockResolvedValue({ data: updated, etag: '"2"' });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Draft" } });
    const save = screen.getByRole("button", { name: "保存并应用" });
    fireEvent.click(save);
    fireEvent.click(await screen.findByRole("button", { name: "重新加载项目" }));
    const confirm = within(screen.getByRole("alertdialog"));
    const retry = confirm.getByRole("button", { name: "重新加载项目" });
    fireEvent.click(retry);
    await confirm.findByRole("alert");
    expect(screen.getByLabelText("名称")).toHaveValue("Draft");
    expect(save).toBeDisabled();
    fireEvent.click(retry);
    await waitFor(() => expect(screen.getByLabelText("名称")).toHaveValue("Remote"));
    expect(screen.getByRole("button", { name: "保存并应用" })).toBeEnabled();
    expect(update).toHaveBeenCalledOnce();
  });

  // Regression for 261202-F-04: editing a project asks for step-up credentials
  // on demand when the server responds 401 recent_reauth_required, then retries
  // with the supplied password.
  it("prompts for step-up re-authentication when saving a project edit requires it", async () => {
    const current = project({ name: "Inference", allowed_models: ["chat"] });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", deployment_id: "dep_1", enabled: true, revision: 1 },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [deployment("dep_1")] } as never);
    const update = vi.spyOn(api, "updateProject")
      .mockRejectedValueOnce(new ApiError(401, "recent re-authentication required", "recent_reauth_required"))
      .mockResolvedValueOnce({ ...current, name: "Inference Renamed" } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));
    fireEvent.change(screen.getByLabelText("名称"), { target: { value: "Inference Renamed" } });
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));

    const passwordInput = await screen.findByLabelText(/当前密码/);
    expect(passwordInput).toBeVisible();
    fireEvent.change(passwordInput, { target: { value: "correct horse battery staple" } });
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));

    await waitFor(() => expect(update).toHaveBeenCalledTimes(2));
    expect(update).toHaveBeenLastCalledWith(
      "prj_1",
      expect.objectContaining({ name: "Inference Renamed" }),
      '"1"',
      { currentPassword: "correct horse battery staple", totpCode: "" },
    );
  });

  // Regression for 261202-F-14: opening Edit Project on a cold cache while
  // Token Guard and Redaction policy queries are still pending — and tabbing or
  // blurring through those selects to edit Allowed CIDRs — must never silently
  // clear live bound policies.
  it("preserves live bound policies across cold-cache async load and blur", async () => {
    const current = project({
      allowed_models: ["chat"],
      token_guard_policy_id: "tgp_1",
      redaction_policy_id: "rp_1",
    });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", deployment_id: "dep_1", enabled: true, revision: 1 },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [deployment("dep_1")] } as never);

    let resolveGuard!: (value: unknown) => void;
    let resolveRedaction!: (value: unknown) => void;
    vi.mocked(api.tokenGuardPolicies).mockImplementation(() => new Promise((resolve) => { resolveGuard = resolve; }) as never);
    vi.mocked(api.redactionPolicies).mockImplementation(() => new Promise((resolve) => { resolveRedaction = resolve; }) as never);
    const update = vi.spyOn(api, "updateProject").mockResolvedValue(current as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));

    const dialog = screen.getByRole("dialog");
    const guardSelect = within(dialog).getByLabelText("词元防护策略") as HTMLSelectElement;
    const redactionSelect = within(dialog).getByLabelText("脱敏策略") as HTMLSelectElement;

    // Even before queries resolve, controlled selects retain the bound IDs.
    expect(guardSelect.value).toBe("tgp_1");
    expect(redactionSelect.value).toBe("rp_1");

    // Simulate keyboard Tab-through (focus + blur) before queries settle.
    fireEvent.focus(guardSelect);
    fireEvent.blur(guardSelect);
    fireEvent.focus(redactionSelect);
    fireEvent.blur(redactionSelect);

    // Resolve policy lists after blur.
    await act(async () => {
      resolveGuard({ items: [tokenGuardPolicy], next_cursor: "" });
      resolveRedaction({ items: [redactionPolicy], next_cursor: "" });
    });
    expect(guardSelect.value).toBe("tgp_1");
    expect(redactionSelect.value).toBe("rp_1");

    fireEvent.change(within(dialog).getByLabelText(/允许的 CIDR/), { target: { value: "10.0.0.0/8" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "保存并应用" }));

    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0][1]).toMatchObject({
      token_guard_policy_id: "tgp_1",
      redaction_policy_id: "rp_1",
      allowed_cidrs: ["10.0.0.0/8"],
    });
  });

  // Regression for 261202-F-14: a bound policy that has been disabled must remain
  // visible and selected in the Edit Project form (labeled disabled) rather than
  // silently dropping to "No binding".
  it("retains a disabled bound policy as a visible selected option", async () => {
    const current = project({
      allowed_models: ["chat"],
      token_guard_policy_id: "tgp_disabled",
      redaction_policy_id: "rp_disabled",
    });
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [current], next_cursor: "" } as never);
    vi.mocked(api.routes).mockResolvedValue({ next_cursor: "", items: [
      { id: "rt_1", public_model: "chat", deployment_id: "dep_1", enabled: true, revision: 1 },
    ] } as never);
    vi.mocked(api.deployments).mockResolvedValue({ next_cursor: "", items: [deployment("dep_1")] } as never);
    vi.mocked(api.tokenGuardPolicies).mockResolvedValue({
      items: [{ ...tokenGuardPolicy, id: "tgp_disabled", name: "Legacy Guard", enabled: false }],
      next_cursor: "",
    } as never);
    vi.mocked(api.redactionPolicies).mockResolvedValue({
      items: [{ ...redactionPolicy, id: "rp_disabled", name: "Legacy DLP", enabled: false }],
      next_cursor: "",
    } as never);

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "编辑项目" }));

    const dialog = screen.getByRole("dialog");
    const guardSelect = within(dialog).getByLabelText("词元防护策略") as HTMLSelectElement;
    const redactionSelect = within(dialog).getByLabelText("脱敏策略") as HTMLSelectElement;

    await waitFor(() => {
      expect(guardSelect.value).toBe("tgp_disabled");
      expect(guardSelect.selectedOptions[0]?.textContent).toContain("Legacy Guard");
      expect(guardSelect.selectedOptions[0]?.textContent).toContain("已禁用");
      expect(redactionSelect.value).toBe("rp_disabled");
      expect(redactionSelect.selectedOptions[0]?.textContent).toContain("Legacy DLP");
      expect(redactionSelect.selectedOptions[0]?.textContent).toContain("已禁用");
    });
  });

  // Regression for 261202-F-17: while the one-time plaintext Gateway Key is
  // unacknowledged, SPA navigation and browser beforeunload must be guarded.
  it("blocks navigation and beforeunload until a newly minted one-time key is acknowledged", async () => {
    vi.mocked(api.projectsPage).mockResolvedValue({ items: [project()], next_cursor: "" } as never);
    let finish!: () => void;
    vi.spyOn(api, "createKey").mockImplementation(() => new Promise((resolve) => {
      finish = () => resolve({
        data: {
          key: "gw_once_plaintext_secret",
          metadata: gatewayKey({ id: "key_new", name: "deploy-key" }),
        },
        etag: '"1"',
      } as never);
    }));

    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "创建第一枚网关密钥" }));
    fireEvent.change(screen.getByLabelText(/密钥名称/), { target: { value: "deploy-key" } });
    fireEvent.change(screen.getByLabelText(/^当前密码/), { target: { value: "correct horse battery staple" } });
    await waitFor(() => expect(screen.getByRole("button", { name: "生成密钥" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "生成密钥" }));

    await waitFor(() => expect(api.createKey).toHaveBeenCalledOnce());
    const pendingLeave = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(pendingLeave);
    expect(pendingLeave.defaultPrevented).toBe(true);
    await act(async () => finish());
    expect(await screen.findByText("gw_once_plaintext_secret")).toBeVisible();

    const confirmSpy = vi.fn();
    window.addEventListener(navigationConfirmationEvent, confirmSpy, { once: true });
    navigate("/admin");
    expect(confirmSpy).toHaveBeenCalledOnce();

    const unloadEvent = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(unloadEvent);
    expect(unloadEvent.defaultPrevented).toBe(true);

    // Once acknowledged and closed, the guard clears.
    fireEvent.click(screen.getByRole("checkbox", { name: /我已将密钥保存到安全的密钥管理器/ }));
    fireEvent.click(screen.getByRole("button", { name: "完成并清除明文" }));
    const unloadAfter = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(unloadAfter);
    expect(unloadAfter.defaultPrevented).toBe(false);
  });
});
