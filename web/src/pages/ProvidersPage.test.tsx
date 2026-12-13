import { navigate } from "../navigation";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError } from "../api";
import { providerProfilesFixture, stepUpRequired } from "../test/fixtures";
import type { Credential, ProviderProfilesCatalog } from "../types";
import { NotificationProvider } from "../notifications";
import { ProvidersPage } from "./ProvidersPage";

const openAICredential: Credential = {
  id: "credential_openai",
  name: "OpenAI production",
  type: "openai",
  access_surface: "openai-api",
  offering_id: "openai.api-platform",
  region_id: "",
  scheme: "bearer.static",
  bound_base_url: "https://api.openai.com:443",
  secret_configured: true,
  key_version: 1,
  revision: 1,
};

describe("ProvidersPage profile and credential bindings", () => {
  // jsdom has no scrollIntoView, and several tests here assert the form brings a
  // rejection into view. Stubbed once and restored once: a stub left on the
  // prototype, or a pinned clock left running, leaks into every later test in
  // the file.
  const realScrollIntoView = Element.prototype.scrollIntoView;

  beforeEach(() => {
    vi.spyOn(api, "credentials").mockResolvedValue({ items: [openAICredential], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providerEgressProxies").mockResolvedValue({ runtime_id: "runtime_test", items: [] });
    vi.spyOn(api, "routeSuspensions").mockResolvedValue({ items: [] });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
    Element.prototype.scrollIntoView = realScrollIntoView;
    window.history.replaceState({}, "", "/admin/providers");
  });

  it("saves an Ark API key with the pay-as-you-go endpoint and product identity", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();
    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Ark" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "volcengine" } });
    expect(screen.getByRole("option", { name: "火山引擎 / 火山方舟" })).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "ark-test-key" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));
    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      type: "volcengine", access_surface: "volcengine-ark-api", scheme: "bearer.static",
      base_url: "https://ark.cn-beijing.volces.com/api/v3",
    });
  });

  it("follows same-page links and leaves browser and IME keys alone", async () => {
    window.history.replaceState({}, "", "/admin/providers?view=credentials");
    renderPage();
    const credentials = await screen.findByRole("tab", { name: /凭据库/ });
    fireEvent.keyDown(credentials, { key: "ArrowLeft", altKey: true });
    fireEvent.keyDown(credentials, { key: "ArrowLeft", isComposing: true });
    expect(credentials).toHaveAttribute("aria-selected", "true");
    act(() => navigate("/admin/providers"));
    expect(screen.getByRole("tab", { name: "服务商 0" })).toHaveAttribute("aria-selected", "true");
  });

  it("uses the tabs as the only repeated resource headings", async () => {
    renderPage();
    expect(await screen.findByRole("tab", { name: "服务商 0" })).toBeVisible();
    expect(screen.queryByRole("heading", { name: "服务商 0" })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: "凭据库 1" }));
    expect(screen.queryByRole("heading", { name: "凭据 1" })).not.toBeInTheDocument();
  });

  // The gate's own state, on the page where the remedy is. Re-saving the
  // credential advances its revision, which is what clears an indefinite
  // suspension — so this belongs beside the credential, not on a page of its
  // own that an operator has to think to open.
  it("shows what the upstream is refusing, above the resource tabs", async () => {
    vi.spyOn(api, "routeSuspensions").mockResolvedValue({
      items: [{
        scope_id: "credential.credential_openai", clearable: false,
        scope_kind: "credential", scope_key: "credential_openai",
        reason: "invalid_credential", provider_status: 401,
        observed_at: "2026-09-20T10:00:00Z", indefinite: true, credential_revision: 1,
      }],
    });
    renderPage();
    expect(await screen.findByRole("heading", { name: "正在被上游拒绝" })).toBeVisible();
    expect(screen.getByText("OpenAI production")).toBeVisible();
    expect(screen.getByText("需更换凭据")).toBeVisible();
    // The panel is above the tabs and an operator opening the vault reads the
    // rows, not the panel, so the tab says how many of them are refused.
    expect(screen.getByRole("tab", { name: /凭据库 1.*●1/ })).toBeVisible();
  });

  // The panel is an exception list: with no exception it takes no space at the
  // top of the page it shares with the connections themselves.
  it("renders nothing about refusals while nothing is refused", async () => {
    renderPage();
    expect(await screen.findByRole("tab", { name: "服务商 0" })).toBeVisible();
    expect(screen.queryByRole("heading", { name: "正在被上游拒绝" })).not.toBeInTheDocument();
    expect(screen.queryByText(/正在被上游拒绝/)).not.toBeInTheDocument();
  });

  // A page whose connection list waits on an unrelated read has turned a
  // diagnostic into a dependency of editing.
  it("still lists connections when the admission gate cannot be read", async () => {
    vi.spyOn(api, "routeSuspensions").mockRejectedValue(new Error("unreachable"));
    renderPage();
    expect(await screen.findByRole("tab", { name: /凭据库/ })).toBeVisible();
    expect(await screen.findByText("读不到准入状态，这不等于没有被拒绝的对象。")).toBeVisible();
  });

  // The panel names re-saving the credential as what ends an indefinite
  // suspension. Nothing invalidated the gate read, so an operator did exactly
  // that and the screen went on telling them to do it — until they navigated
  // away and back.
  it("re-reads the admission gate after the remedy it advertises", async () => {
    vi.spyOn(api, "rotateCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "轮换" }));
    const before = vi.mocked(api.routeSuspensions).mock.calls.length;
    fireEvent.change(screen.getByLabelText(/新密钥/), { target: { value: "sk-replacement-secret" } });
    fireEvent.click(screen.getByRole("button", { name: "安全轮换" }));

    await waitFor(() =>
      expect(vi.mocked(api.routeSuspensions).mock.calls.length).toBeGreaterThan(before));
  });

  it("wraps keyboard focus around all resource tabs", async () => {
    renderPage();
    const providers = await screen.findByRole("tab", { name: /服务商/ });
    const credentials = screen.getByRole("tab", { name: /凭据库/ });
    const proxies = screen.getByRole("tab", { name: /出站代理/ });

    providers.focus();
    fireEvent.keyDown(providers, { key: "ArrowLeft" });
    expect(proxies).toHaveFocus();
    expect(proxies).toHaveAttribute("aria-selected", "true");

    fireEvent.keyDown(proxies, { key: "ArrowRight" });
    expect(providers).toHaveFocus();
    expect(providers).toHaveAttribute("aria-selected", "true");

    fireEvent.keyDown(providers, { key: "ArrowRight" });
    expect(credentials).toHaveFocus();
    expect(credentials).toHaveAttribute("aria-selected", "true");
  });

  it("creates an Admin-managed outbound proxy and reports pending runtime activation honestly", async () => {
    const create = vi.spyOn(api, "createProviderEgressProxy").mockResolvedValue({ activation_pending: true } as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /出站代理/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 出站代理" }));
    fireEvent.change(screen.getByLabelText("代理名称"), { target: { value: "公司出口" } });
    fireEvent.change(screen.getByLabelText(/^代理地址/), { target: { value: "https://proxy.example.com:8443" } });
    expandDisclosure("代理认证（可选）");
    fireEvent.change(screen.getByLabelText("Basic Auth 用户名"), { target: { value: "halro" } });
    fireEvent.change(screen.getByLabelText(/^Basic Auth 密码/), { target: { value: "secret" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      name: "公司出口", kind: "http_connect", endpoint: "https://proxy.example.com:8443",
      username: "halro", password: "secret", allow_private_endpoint: false,
      allow_loopback_endpoint: false, allow_cleartext_basic_auth: false,
    });
    await waitFor(() => expect(api.providers).toHaveBeenCalledTimes(2));
    expect(await screen.findByText("出站代理已保存；运行时仍在重试应用，数据面保持拒绝流量")).toBeVisible();
  });

  it("opens invalid proxy authentication and focuses its error after submission", async () => {
    const create = vi.spyOn(api, "createProviderEgressProxy").mockResolvedValue({} as never);
    renderPage();
    fireEvent.click(await screen.findByRole("tab", { name: /出站代理/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 出站代理" }));
    fireEvent.change(screen.getByLabelText("代理名称"), { target: { value: "Corporate" } });
    fireEvent.change(screen.getByLabelText(/^代理地址/), { target: { value: "https://proxy.example:8443" } });
    expandDisclosure("代理认证（可选）");
    fireEvent.change(screen.getByLabelText("Basic Auth 用户名"), { target: { value: "halro" } });
    const disclosure = screen.getByText("代理认证（可选）", { selector: ".disclosure-title" }).closest("details")!;
    fireEvent.click(disclosure.querySelector("summary")!);
    expect(disclosure).not.toHaveAttribute("open");
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));
    expect(await screen.findByText("用户名和密码必须同时填写，或同时留空。")).toBeVisible();
    expect(disclosure).toHaveAttribute("open");
    await waitFor(() => expect(screen.getByLabelText(/^Basic Auth 密码/)).toHaveFocus());
    expect(create).not.toHaveBeenCalled();
  });

  it("edits the connection without exposing or replacing the stored proxy credentials", async () => {
    const proxy = {
      id: "proxy_1", name: "Office", kind: "http_connect" as const,
      endpoint: "https://proxy.example.com:8443", endpoint_scheme: "https" as const,
      endpoint_host: "proxy.example.com", endpoint_port: 8443,
      allow_private_endpoint: true, allow_loopback_endpoint: false,
      allow_cleartext_basic_auth: false, authenticated: true, revision: 3,
    };
    vi.mocked(api.providerEgressProxies).mockResolvedValue({ runtime_id: "runtime_1", items: [proxy] });
    const update = vi.spyOn(api, "updateProviderEgressProxy").mockResolvedValue(proxy);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /出站代理/ }));
    fireEvent.click(await screen.findByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog", { name: "编辑出站代理" });
    const name = within(dialog).getByLabelText("代理名称");
    expect(name).toHaveValue("Office");
    expect(within(dialog).getByLabelText(/^代理地址/)).toHaveValue(proxy.endpoint);
    expect(within(dialog).getByText("已开启 1 项例外")).toBeVisible();
    expect(within(dialog).getByText("已加密的 Basic Auth")).toBeVisible();

    fireEvent.change(name, { target: { value: "Office proxy" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "保存并应用" }));
    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0].slice(0, 3)).toEqual([proxy.id, {
      name: "Office proxy", kind: proxy.kind, endpoint: proxy.endpoint,
      allow_private_endpoint: true, allow_loopback_endpoint: false, allow_cleartext_basic_auth: false,
    }, proxy.revision]);
  });

  it("shows internal address access as an explicit least-privilege exception", async () => {
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /出站代理/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 出站代理" }));

    expandDisclosure("网络访问例外");
    const boundary = screen.getByRole("group", { name: "网络访问例外" });
    expect(boundary).toBeVisible();
    expect(screen.getByText("默认保护已开启")).toBeVisible();
    expect(screen.queryByText("私网与回环地址均保持阻止。")).not.toBeInTheDocument();
    expect(screen.queryByText("网络信任范围扩大")).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("checkbox", { name: /私有网络地址/ }));
    expect(screen.getByText("已开启 1 项例外")).toBeVisible();
    expect(screen.getByText("网络信任范围扩大")).toBeVisible();
    expect(screen.getByText(/最小权限/)).toBeVisible();
  });

  it("reports and focuses each locally invalid credential field", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();
    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));

    const name = screen.getByLabelText("凭据名称");
    const address = screen.getByLabelText(/^地址绑定/);
    const secret = screen.getByLabelText(/^服务商密钥/);
    const save = screen.getByRole("button", { name: "加密保存" });
    fireEvent.change(address, { target: { value: "" } });
    fireEvent.click(save);
    await waitFor(() => expect(name).toHaveFocus());
    expect(name).toHaveAttribute("aria-invalid", "true");
    expect(address).toHaveAttribute("aria-invalid", "true");
    expect(secret).toHaveAttribute("aria-invalid", "true");

    fireEvent.change(name, { target: { value: "Primary" } });
    fireEvent.change(address, { target: { value: "not a url" } });
    fireEvent.change(secret, { target: { value: "secret" } });
    fireEvent.click(save);
    await waitFor(() => expect(address).toHaveFocus());
    expect(address).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByText("请输入完整的 HTTP 或 HTTPS 地址。")).toBeVisible();
    expect(create).not.toHaveBeenCalled();
  });

  // The form submits an explicit anchor and one flat capability set. Which
  // companion profile serves each remaining capability is the server's answer.
  it("keeps required connection fields visible and configures capabilities only once on demand", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByLabelText("加密凭据")).toBeVisible();
    expect(within(dialog).getByRole("combobox", { name: "API 接口" })).toBeVisible();
    expect(within(dialog).getByRole("option", { name: "Responses" })).toBeInTheDocument();
    expect(within(dialog).queryByText(/服务商类型决定 API 家族/)).not.toBeInTheDocument();
    expect(within(dialog).queryByText("代理信任边界")).not.toBeInTheDocument();
    expect(within(dialog).queryByText(/所选凭据绑定的是/)).not.toBeInTheDocument();
    expect(screen.getByText("开放能力", { selector: ".disclosure-title" }).closest("details")).not.toHaveAttribute("open");
    expect(within(dialog).getByRole("checkbox", { name: "对话" })).not.toBeVisible();
    expect(dialog.querySelectorAll(".capability-summary")).toHaveLength(0);
    expandDisclosure("开放能力");
    expect(within(dialog).getAllByRole("checkbox", { name: "对话" })).toHaveLength(1);
    expect(within(dialog).getByRole("checkbox", { name: "对话" })).toBeChecked();
  });

  it("preserves configured connection options and exposes them in the collapsed summary", async () => {
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Limited" } });
    expandDisclosure("连接选项");
    fireEvent.change(screen.getByLabelText(/^服务商最大并发/), { target: { value: "7" } });
    const disclosure = screen.getByText("连接选项", { selector: ".disclosure-title" }).closest("details")!;
    fireEvent.click(disclosure.querySelector("summary")!);
    expect(disclosure).not.toHaveAttribute("open");
    expect(screen.getByText("直连 · 并发 7")).toBeVisible();
    fireEvent.change(screen.getByLabelText("API 接口"), { target: { value: "openai.responses.v1" } });
    expect(screen.getByText(/已按所选接口更新地址、凭据和开放能力/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));
    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({ max_concurrency: 7, profile_id: "openai.responses.v1" });
  });

  it("submits one flat capability set and no profile split", async () => {
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "OpenAI" } });
    // Offered and left off: the media capabilities belong to a profile this
    // credential can also reach, and turning one on is the operator's move.
    expandDisclosure("开放能力");
    expect(screen.getByRole("checkbox", { name: /图像/ })).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    const submitted = create.mock.calls[0][0] as Record<string, unknown>;
    expect(submitted).toMatchObject({ type: "openai", credential_id: openAICredential.id });
    expect(submitted.bindings).toBeUndefined();
    expect(submitted.profile_id).toBe("openai.chat-embeddings.v1");
    // A new connection starts with what the profile it lands on declares, not
    // with the union across the credential's profiles: the media capabilities
    // are offered and left off, so nothing is advertised to the router that the
    // operator did not choose.
    expect(submitted.capabilities).toMatchObject({ chat: true, embeddings: true, images: false });
    // The numeric bounds belong to the profile that serves the capability, so
    // the form neither shows nor sends them.
    expect(submitted.capabilities).toMatchObject({ max_context_tokens: 0, max_output_tokens: 0 });
  });

  it("tests every enabled capability binding as one persisted provider snapshot", async () => {
    vi.mocked(api.providers).mockResolvedValue({
      items: [{
        id: "provider_openai", name: "OpenAI", type: "openai", base_url: "https://api.openai.com",
        access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", capability_evidence: {},
        credential_id: openAICredential.id, capabilities: { chat: true },
        max_concurrency: 0, enabled: true, revision: 1,
        bindings: [
          { id: "binding_chat", profile_id: "openai.chat-embeddings.v1", enabled: true, capabilities: {} },
          { id: "binding_media", profile_id: "openai.media-resources.v1", enabled: true, capabilities: {} },
        ],
      } as never],
      next_cursor: "",
    });
    const testProvider = vi.spyOn(api, "testProvider").mockResolvedValue({
      status: "healthy", latency_ms: 12, tested_at: "2026-08-02T12:00:00Z", revision: 2,
      healthy_targets: 2, total_targets: 2,
    });
    renderPage();

    const boundCredential = await screen.findByRole("button", { name: "OpenAI production" });
    fireEvent.click(boundCredential);
    expect(window.location.search).toBe("?view=credentials");
    expect(screen.getByText("被 1 个服务商使用", { exact: false })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: /服务商/ }));
    fireEvent.click(await screen.findByRole("button", { name: "测试" }));

    await waitFor(() => expect(testProvider).toHaveBeenCalledOnce());
    expect(testProvider).toHaveBeenCalledWith("provider_openai");
    expect(await screen.findByText("已启用 · 通过 12ms")).toBeInTheDocument();
  });

  it("restores a persisted provider test result and marks an older revision stale", async () => {
    vi.mocked(api.providers).mockResolvedValue({
      items: [{
        id: "provider_openai", name: "OpenAI", type: "openai", base_url: "https://api.openai.com",
        access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", capability_evidence: {},
        credential_id: openAICredential.id, capabilities: { chat: true }, max_concurrency: 0, enabled: true,
        revision: 3, last_test_status: "healthy", last_test_revision: 2, last_test_latency_millis: 18,
        last_tested_at: "2026-08-02T12:00:00Z", last_test_healthy_targets: 1, last_test_total_targets: 1,
      } as never],
      next_cursor: "",
    });
    renderPage();

    const staleResult = await screen.findByText("已启用 · 需重测");
    expect(staleResult).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "测试" })).toHaveAttribute("title", "1/1 个接口正常 · 18ms");
  });

  // A failed test used to be a red word with nothing behind it: the console
  // showed "失败", the response carried the class and the upstream's own reply,
  // and neither reached the operator.
  it("says why a provider connection test failed", async () => {
    const failing = {
      id: "provider_openai", name: "OpenAI", type: "openai", base_url: "https://api.openai.com",
      access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", capability_evidence: {},
      credential_id: openAICredential.id, capabilities: { chat: true }, max_concurrency: 0, enabled: true,
      revision: 2,
    } as never;
    vi.mocked(api.providers).mockResolvedValue({ items: [failing], next_cursor: "" });
    vi.spyOn(api, "testProvider").mockRejectedValue(new ApiError(502, "request failed (502)", "", "", {
      status: "unhealthy", error_class: "authentication", provider_status: 403,
      provider_code: "AccessDeniedException", error_detail: "provider error (403): not authorized to call this project",
    }));
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "测试" }));

    const reason = await screen.findByText(/上游拒绝了这份凭据/);
    expect(reason).toHaveTextContent("HTTP 403 · AccessDeniedException · provider error (403): not authorized to call this project");
  });

  // A bad_request Halro produced itself carries no upstream status, and calling
  // it an upstream rejection sends the operator to audit a credential and a
  // network that were never involved.
  it("distinguishes a refusal Halro made from one the upstream made", async () => {
    const failing = {
      id: "provider_anthropic", name: "Anthropic", type: "anthropic", base_url: "https://api.anthropic.com",
      access_surface: "anthropic-api", profile_id: "anthropic.messages.2023-06-01", capability_evidence: {},
      credential_id: openAICredential.id, capabilities: { chat: true }, max_concurrency: 0, enabled: true,
      revision: 2,
    } as never;
    vi.mocked(api.providers).mockResolvedValue({ items: [failing], next_cursor: "" });
    vi.spyOn(api, "testProvider").mockRejectedValue(new ApiError(502, "request failed (502)", "", "", {
      status: "unhealthy", error_class: "bad_request",
      error_detail: "this profile has no model catalog to test against; bind an enabled deployment and test that",
    }));
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "测试" }));

    expect(await screen.findByText(/Halro 在发往上游之前拒绝了这次探测/)).toBeVisible();
    expect(screen.queryByText(/上游拒绝了这次探测请求/)).toBeNull();
  });

  // A refusal Halro made before probing answers 400 with a plain message and no
  // class. That message used to be dropped, and the stale class the store still
  // remembered from an earlier test was shown in its place — the operator read a
  // sentence about the upstream for a request that never left the process.
  it("shows the message behind a refusal that never reached the upstream", async () => {
    const failing = {
      id: "provider_anthropic", name: "Anthropic", type: "anthropic", base_url: "https://api.anthropic.com",
      access_surface: "anthropic-api", profile_id: "anthropic.messages.2023-06-01", capability_evidence: {},
      credential_id: openAICredential.id, capabilities: { chat: true }, max_concurrency: 0, enabled: true,
      revision: 4, last_test_status: "unhealthy", last_test_revision: 4, last_test_error_class: "authentication",
      last_tested_at: "2026-08-13T12:00:00Z",
    } as never;
    vi.mocked(api.providers).mockResolvedValue({ items: [failing], next_cursor: "" });
    vi.spyOn(api, "testProvider").mockRejectedValue(
      new ApiError(400, "request failed (400)", "", "", { error: "provider binding adapter is unavailable" }),
    );
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "测试" }));

    const reason = await screen.findByText(/provider binding adapter is unavailable/);
    expect(reason).toHaveTextContent("Halro 在发往上游之前拒绝了这次探测");
    expect(reason).not.toHaveTextContent("上游拒绝了这份凭据");
  });

  // The class is all the store keeps, so a reload still explains the failure
  // even though the upstream's sentence is long gone.
  it("keeps explaining a persisted test failure after a reload", async () => {
    vi.mocked(api.providers).mockResolvedValue({
      items: [{
        id: "provider_openai", name: "OpenAI", type: "openai", base_url: "https://api.openai.com",
        access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", capability_evidence: {},
        credential_id: openAICredential.id, capabilities: { chat: true }, max_concurrency: 0, enabled: true,
        revision: 3, last_test_status: "unhealthy", last_test_revision: 3, last_test_error_class: "connect",
        last_tested_at: "2026-08-02T12:00:00Z",
      } as never],
      next_cursor: "",
    });
    renderPage();

    expect(await screen.findByText(/无法建立到上游的连接/)).toBeVisible();
  });

  it("toggles a provider from the row while preserving its configuration", async () => {
    const provider = {
      id: "provider_toggle", name: "Toggle provider", type: "openai", base_url: "https://api.openai.com",
      access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", credential_scheme: "bearer.static",
      capability_evidence: {}, credential_id: openAICredential.id, capabilities: { chat: true },
      max_concurrency: 4, enabled: true, revision: 7, egress_proxy_id: "corp-egress",
      bindings: [{ id: "binding_chat", profile_id: "openai.chat-embeddings.v1", enabled: true, capabilities: { chat: true } }],
    } as never;
    vi.mocked(api.providers).mockResolvedValue({ items: [provider], next_cursor: "" });
    const update = vi.spyOn(api, "updateProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByLabelText("更多操作 — Toggle provider"));
    fireEvent.click(await screen.findByRole("button", { name: "禁用 — Toggle provider" }));
    const dialog = screen.getByRole("alertdialog", { name: "禁用服务商？" });
    expect(dialog).toHaveTextContent("确认禁用服务商“Toggle provider”？依赖该连接的模型部署将无法继续调用上游。");
    expect(update).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole("button", { name: "禁用" }));
    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update).toHaveBeenCalledWith("provider_toggle", expect.objectContaining({
      enabled: false,
      credential_id: openAICredential.id,
      profile_id: "openai.chat-embeddings.v1",
      capabilities: expect.objectContaining({ chat: true }),
    }), 7);
    // Nothing about the profile split travels back: the server refuses a
    // bindings array, so sending one would turn every row toggle into a 400.
    expect((update.mock.calls[0][1] as Record<string, unknown>).bindings).toBeUndefined();
    expect((update.mock.calls[0][1] as Record<string, unknown>).egress_proxy_id).toBeUndefined();
  });

  it("shows proxy state, stales an earlier runtime test, and locks switching while a deployment is enabled", async () => {
    vi.mocked(api.providerEgressProxies).mockResolvedValue({
      runtime_id: "runtime_new",
      items: [{ id: "corp-egress", name: "Corporate egress", kind: "http_connect", endpoint: "https://proxy.example:8443", endpoint_scheme: "https", endpoint_host: "proxy.example", endpoint_port: 8443, allow_private_endpoint: false, allow_loopback_endpoint: false, allow_cleartext_basic_auth: false, authenticated: true, revision: 1 }],
    });
    vi.mocked(api.providers).mockResolvedValue({ items: [{
      id: "provider_proxy", name: "Proxied provider", type: "openai", base_url: "https://api.openai.com",
      access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", credential_scheme: "bearer.static",
      capability_evidence: {}, credential_id: openAICredential.id, capabilities: { chat: true },
      max_concurrency: 0, enabled: true, revision: 3, egress_proxy_id: "corp-egress",
      last_test_status: "healthy", last_test_revision: 3, last_test_runtime_id: "runtime_old", last_tested_at: "2026-08-02T12:00:00Z",
      bindings: [{ id: "binding_chat", profile_id: "openai.chat-embeddings.v1", enabled: true, capabilities: { chat: true } }],
    } as never], next_cursor: "" });
    vi.mocked(api.deployments).mockResolvedValue({ items: [{ id: "deployment_1", provider_id: "provider_proxy", enabled: true } as never], next_cursor: "" });
    renderPage();

    expect(await screen.findByText("Corporate egress")).toBeVisible();
    expect(screen.getByText("已启用 · 需重测")).toBeVisible();
    fireEvent.click(screen.getByLabelText("更多操作 — Proxied provider"));
    fireEvent.click(screen.getByRole("button", { name: "编辑 — Proxied provider" }));
    expandDisclosure("连接选项");
    const egress = screen.getByRole("combobox", { name: /出站路径/ });
    expect(egress).toBeDisabled();
    expect(screen.getByText(/先停用或排空/)).toBeVisible();
    expect(screen.getByText(/代理可见目标 IP、端口和 TLS 服务器名/)).toBeVisible();
    fireEvent.click(screen.getByText("代理信任边界", { selector: "summary" }));
    expect(screen.getByText(/无证书固定，已受信的代理 CA 仍有效/)).toBeVisible();
  });

  it("requires a credential before a provider can be created", async () => {
    vi.mocked(api.credentials).mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    const addProvider = await screen.findByRole("button", { name: "＋ 服务商" });
    await waitFor(() => expect(addProvider).toBeDisabled());
    expect(screen.getByText("需要先创建凭据")).toBeVisible();
    expect(screen.getByRole("button", { name: "前往凭据库" })).toBeEnabled();
  });

  it("keeps credential creation modal and submission locked while the write is pending", async () => {
    let finish!: (value: never) => void;
    const create = vi.spyOn(api, "createCredential").mockImplementation(() => new Promise((resolve) => { finish = resolve; }));
    renderPage();
    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Pending key" } });
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "secret" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    const dialog = screen.getByRole("dialog", { name: "保存服务商凭据" });
    expect(within(dialog).getByRole("button", { name: "取消" })).toBeDisabled();
    expect(within(dialog).getByRole("button", { name: "关闭" })).toBeDisabled();
    fireEvent.keyDown(document, { key: "Escape" });
    fireEvent.mouseDown(dialog.parentElement!);
    expect(screen.getByRole("dialog", { name: "保存服务商凭据" })).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "加密保存" }));
    expect(create).toHaveBeenCalledOnce();

    finish({} as never);
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "保存服务商凭据" })).not.toBeInTheDocument());
  });

  it("keeps provider creation modal and submission locked while the write is pending", async () => {
    let finish!: (value: never) => void;
    const create = vi.spyOn(api, "createProvider").mockImplementation(() => new Promise((resolve) => { finish = resolve; }));
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Pending provider" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    const dialog = screen.getByRole("dialog", { name: "创建服务商" });
    expect(within(dialog).getByRole("button", { name: "取消" })).toBeDisabled();
    expect(within(dialog).getByRole("button", { name: "关闭" })).toBeDisabled();
    fireEvent.keyDown(document, { key: "Escape" });
    fireEvent.mouseDown(dialog.parentElement!);
    expect(screen.getByRole("dialog", { name: "创建服务商" })).toBeVisible();
    fireEvent.click(within(dialog).getByRole("button", { name: "创建并应用" }));
    expect(create).toHaveBeenCalledOnce();

    finish({} as never);
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "创建服务商" })).not.toBeInTheDocument());
  });

  it("waits for credentials before mounting the onboarding provider form", async () => {
    window.history.replaceState({}, "", "/admin/providers?intent=create&onboarding=first-request");
    let resolveCredentials!: (value: Awaited<ReturnType<typeof api.credentials>>) => void;
    vi.mocked(api.credentials).mockImplementation(() => new Promise((resolve) => { resolveCredentials = resolve; }));
    renderPage();

    expect(screen.queryByRole("dialog", { name: "创建服务商" })).not.toBeInTheDocument();
    await act(async () => resolveCredentials({ items: [openAICredential], next_cursor: "" }));

    const dialog = await screen.findByRole("dialog", { name: "创建服务商" });
    expect(within(dialog).getByLabelText("加密凭据")).toHaveValue(openAICredential.id);
    expect(within(dialog).getByRole("button", { name: "创建并应用" })).toBeEnabled();
  });

  // Whether deployments may use this upstream is the state the save commits, so
  // it belongs in the bar that commits it, saying what it will do. A stylesheet
  // regression that breaks this structure is invisible to a typecheck.
  it("states the upstream's availability in the save bar rather than as a bare checkbox", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));

    const toggle = await screen.findByLabelText("启用服务商");
    const bar = toggle.closest(".sticky-form-actions");
    expect(bar).not.toBeNull();
    expect(bar).toContainElement(screen.getByRole("button", { name: "创建并应用" }));
    expect(bar).toContainElement(screen.getByRole("button", { name: "取消" }));
    expect(within(bar as HTMLElement).getByText("启用服务商")).toBeVisible();
    expect(within(bar as HTMLElement).queryByText("启用后，模型部署可以使用这个上游连接。")).not.toBeInTheDocument();

    // Turning it off has to change what the bar says it will do, not just the box.
    fireEvent.click(toggle);
    expect(within(bar as HTMLElement).getByText("启用服务商")).toBeVisible();
    expect(toggle).not.toBeChecked();
    expect(within(bar as HTMLElement).getByText("模型部署无法使用这个上游连接")).toBeVisible();
  });

  it("restores the active resource tab from the URL and exposes its contextual action", async () => {
    window.history.replaceState({}, "", "/admin/providers?view=credentials");
    renderPage();

    expect(await screen.findByRole("tab", { name: /凭据库/ })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("button", { name: "＋ 凭据" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "＋ 服务商" })).not.toBeInTheDocument();
  });

  it("keeps provider and credential metadata compact, searchable, and expandable", async () => {
    vi.mocked(api.providers).mockResolvedValue({
      items: [{
        id: "provider_compact", name: "Compact upstream", type: "openai", base_url: "https://api.openai.com",
        access_surface: "openai-api", profile_id: "openai.chat-embeddings.v1", capability_evidence: {},
        credential_id: openAICredential.id, capabilities: { chat: true }, max_concurrency: 4, enabled: true, revision: 1,
      } as never], next_cursor: "",
    });
    renderPage();

    expect(await screen.findByText("显示 1 / 1 项")).toBeVisible();
    const providerRow = screen.getByText("Compact upstream").closest<HTMLElement>(".provider-row");
    expect(providerRow).not.toBeNull();
    expect(within(providerRow!).getByText("凭据与出站")).toBeVisible();
    expect(within(providerRow!).getByText("已启用 · 尚未测试")).toBeVisible();
    expect(screen.queryByText("能力接口")).not.toBeInTheDocument();
    fireEvent.click(within(providerRow!).getByRole("button", { name: "查看详情" }));
    expect(screen.getByText("能力接口")).toBeVisible();
    expect(within(providerRow!).getAllByText("https://api.openai.com")).toHaveLength(1);
    fireEvent.change(screen.getByPlaceholderText("搜索名称、类型或 API 地址"), { target: { value: "missing" } });
    expect(screen.getByText("没有匹配结果")).toBeVisible();

    fireEvent.click(screen.getByRole("tab", { name: /凭据库/ }));
    expect(screen.getAllByText("https://api.openai.com").some((element) => element.textContent === "https://api.openai.com")).toBe(true);
    expect(screen.queryByText("https://api.openai.com:443")).not.toBeInTheDocument();
    expect(screen.queryByText("凭据方案")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "查看详情" }));
    expect(screen.getByText("凭据方案")).toBeVisible();
    expect(screen.getByText("规范化绑定端点")).toBeVisible();
    expect(screen.getByText("https://api.openai.com:443")).toBeVisible();
  });

  it("keeps non-default ports visible in credential rows", async () => {
    vi.mocked(api.credentials).mockResolvedValue({
      items: [{ ...openAICredential, id: "credential_custom_port", bound_base_url: "https://gateway.example:8443" }],
      next_cursor: "",
    });
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    expect(screen.getAllByText("https://gateway.example:8443").length).toBeGreaterThan(0);
  });

  it("keeps dependent chat capabilities consistent in the provider form", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));

    expandDisclosure("开放能力");
    const chat = screen.getByRole("checkbox", { name: "对话" });
    const streaming = screen.getByRole("checkbox", { name: "流式" });
    expect(chat).toBeChecked();
    expect(streaming).toBeChecked();

    fireEvent.click(chat);
    expect(chat).not.toBeChecked();
    expect(streaming).not.toBeChecked();

    fireEvent.click(streaming);
    expect(streaming).toBeChecked();
    expect(chat).toBeChecked();
  });

  // Some upstream keys have a stated lifetime — a Bedrock API key, an STS
  // session, a provider rotation policy — and the first sign used to be a 401 in
  // production. The date is optional and advisory; what it buys is the rotation
  // being visible before it happens.
  it("records an optional credential expiry and counts down to it in the row", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "OpenAI" } });
    fireEvent.change(await screen.findByLabelText(/^服务商密钥/), { target: { value: "sk-test" } });
    // Optional: nothing typed in the expiry, and the save still goes through
    // with an explicit "no declared end" rather than a silent omission.
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({ expires_at: null });

    fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Bedrock API key" } });
    fireEvent.change(await screen.findByLabelText(/^服务商密钥/), { target: { value: "sk-test" } });
    fireEvent.change(screen.getByLabelText(/^到期时间/), { target: { value: "2027-03-01T12:00" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledTimes(2));
    // Read in the accounting zone (UTC by default here), not the browser's, so
    // the instant sent is the one the row renders back.
    const sent = create.mock.calls[1][0] as { expires_at: string };
    expect(sent.expires_at).toBe("2027-03-01T12:00:00.000Z");
  });

  it("says how long a credential has left, and when it is already gone", async () => {
    vi.setSystemTime(new Date("2026-08-12T00:00:00Z"));
    vi.mocked(api.credentials).mockResolvedValue({
      items: [
        { ...openAICredential, id: "credential_soon", name: "Expiring", expires_at: "2026-08-20T00:00:00Z" },
        { ...openAICredential, id: "credential_gone", name: "Gone", expires_at: "2026-07-01T00:00:00Z" },
        { ...openAICredential, id: "credential_open", name: "Open ended" },
      ],
      next_cursor: "",
    });
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    expect(screen.getByText(/^8 天后到期/)).toBeVisible();
    expect(screen.getByText(/^已于 .* 过期/)).toBeVisible();
    // A secret with no declared end says nothing in the row rather than
    // claiming something about a date that was never given.
    const rows = screen.getAllByText("Open ended")[0].closest(".credential-row");
    expect(rows?.querySelector(".credential-expiry")).toBeNull();
    // The full instant stays available where the rest of the technical detail is.
    fireEvent.click(within(rows as HTMLElement).getByRole("button", { name: "查看详情" }));
    expect(within(rows as HTMLElement).getByText("未设置到期时间")).toBeVisible();
  });

  // The form used to ask which Bedrock surface a credential was for. This build
  // offers Mantle alone, so the question is gone and the answer is taken from
  // the served matrix — a form that still asked would let an operator seal a
  // credential to a surface no connection can be created on.
  it("seals a Bedrock credential to Mantle without asking which surface", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Mantle credential" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "bedrock" } });
    expect(screen.queryByRole("combobox", { name: /^Bedrock 访问面/ })).not.toBeInTheDocument();
    expect(screen.getByLabelText(/^AWS 区域/)).toHaveValue("us-east-1");
    fireEvent.change(screen.getByLabelText(/^AWS 区域/), { target: { value: "ap-southeast-1" } });
    fireEvent.change(await screen.findByLabelText(/^服务商密钥/), { target: { value: "bedrock-api-key" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      type: "bedrock",
      access_surface: "bedrock-mantle",
      scheme: "aws.bedrock.api-key",
      base_url: "https://bedrock-mantle.ap-southeast-1.api.aws",
    });
  });

  // The defect this whole model exists to close, and the product axis it added.
  // The form used to send no product at all, and the server filled one in from
  // the provider type's default profile — so a key bound to api.z.ai was sealed
  // to the mainland surface and carried its embeddings claim.
  //
  // BigModel now sells two products in two account regions: a metered general
  // API and a Coding Plan subscription. None of the four identities can
  // be guessed from the type.
  it("asks which BigModel product a credential is for and sends it", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "bigmodel" } });

    const product = screen.getByLabelText(/^上游产品/) as HTMLSelectElement;
    expect(product.value).toBe("bigmodel-cn-general-api");
    expect((screen.getByLabelText(/^地址绑定/) as HTMLInputElement).value).toBe("https://open.bigmodel.cn");
    // Every product of the type is offered, subscription included, and each one
    // reads as what an operator bought rather than as a surface identifier.
    expect(Array.from(product.options).map((option) => option.text)).toEqual([
      "BigModel / Z.AI 通用 API · 中国大陆",
      "BigModel / Z.AI 通用 API · 海外",
      "GLM Coding Plan（订阅） · 中国大陆",
      "GLM Coding Plan（订阅） · 海外",
    ]);

    fireEvent.change(product, { target: { value: "bigmodel-global-general-api" } });
    // The endpoint belongs to the product and is rewritten with it: a mainland
    // key left pointing at the global host is the pairing this form exists to
    // stop.
    expect((screen.getByLabelText(/^地址绑定/) as HTMLInputElement).value).toBe("https://api.z.ai");

    fireEvent.change(screen.getByLabelText(/^地址绑定/), { target: { value: "https://open.bigmodel.cn:8443" } });
    expect(screen.getByText("该官方端点属于另一个账号地域。请选择对应的产品地域，或改回当前地域的正确端点。")).toBeVisible();
    expect(screen.getByRole("button", { name: "加密保存" })).toBeDisabled();

    fireEvent.change(screen.getByLabelText(/^地址绑定/), { target: { value: "https://zai.internal.example" } });
    expect(screen.getByText("正在使用自定义端点；产品账号地域保持不变，但无法从该端点验证地域。")).toBeVisible();
    fireEvent.change(screen.getByLabelText(/^地址绑定/), { target: { value: "https://api.z.ai" } });
    expect(screen.queryByText("正在使用自定义端点；产品账号地域保持不变，但无法从该端点验证地域。")).not.toBeInTheDocument();

    fireEvent.change(await screen.findByLabelText(/^服务商密钥/), { target: { value: "zai-key" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      type: "bigmodel",
      access_surface: "bigmodel-global-general-api",
      scheme: "bigmodel.api-key",
      base_url: "https://api.z.ai",
    });
  });

  // The subscription is a different key on the same host, so the scheme is what
  // separates it — and the form has to send that, not just the surface.
  it("offers both Coding Plan regions in a compact terms disclosure", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^上游产品/), { target: { value: "bigmodel-global-coding-api" } });
    fireEvent.change(await screen.findByLabelText(/^服务商密钥/), { target: { value: "coding-key" } });
    expect((screen.getByLabelText(/^地址绑定/) as HTMLInputElement).value).toBe("https://api.z.ai");
    const disclosure = screen.getByText("该订阅产品有专门使用条款").closest("details");
    expect(disclosure).not.toHaveAttribute("open");
    expect(within(disclosure!).getByText("创建前需要展开阅读并确认")).toBeVisible();
    // Native validation points at a required checkbox inside a closed details.
    // Open it before focusing so the operator can see what blocked the save.
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));
    expect(create).not.toHaveBeenCalled();
    expect(disclosure).toHaveAttribute("open");
    const terms = screen.getByRole("link", { name: "查看官方使用须知" });
    expect(terms).toHaveAttribute("href", "https://docs.z.ai/devpack/usage-policy");
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      type: "bigmodel",
      access_surface: "bigmodel-global-coding-api",
      scheme: "bigmodel.coding-plan-key",
      // Same host as the international general API. The path is what separates
      // the two products, and it belongs to the profile.
      base_url: "https://api.z.ai",
      acknowledged_policy_revision: "zai-coding-plan-global-2026-09-10",
    });
  });

  it("refreshes changed subscription terms before allowing a new acknowledgement", async () => {
    const oldCatalog = providerProfilesFixture as unknown as ProviderProfilesCatalog;
    const refreshedCatalog = structuredClone(oldCatalog);
    const document = refreshedCatalog.provider_types
      .find((entry) => entry.type === "bigmodel")?.offerings
      .find((entry) => entry.id === "bigmodel.coding-plan")?.documentation
      .find((entry) => entry.region === "global");
    if (!document) throw new Error("fixture has no global Coding Plan policy");
    document.policy_revision = "zai-coding-plan-global-2026-09-11";

    let finishRefresh!: (catalog: ProviderProfilesCatalog) => void;
    vi.mocked(api.providerProfiles)
      .mockResolvedValueOnce(oldCatalog)
      .mockImplementationOnce(() => new Promise((resolve) => { finishRefresh = resolve; }));
    vi.spyOn(api, "createCredential").mockRejectedValueOnce(
      new ApiError(409, "usage policy changed", "usage_policy_revision_mismatch"),
    );
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^上游产品/), { target: { value: "bigmodel-global-coding-api" } });
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "coding-key" } });
    const checkbox = screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ });
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(checkbox).toBeDisabled());
    expect(checkbox.closest("details")).toHaveAttribute("open");
    expect(screen.getByRole("button", { name: "加密保存" })).toBeDisabled();

    finishRefresh(refreshedCatalog);
    await waitFor(() => expect(checkbox).toBeEnabled());
    expect(checkbox).not.toBeChecked();
    await waitFor(() => expect(checkbox).toHaveFocus());
  });

  it("fails closed when changed subscription terms cannot be refreshed", async () => {
    const catalog = providerProfilesFixture as unknown as ProviderProfilesCatalog;
    vi.mocked(api.providerProfiles)
      .mockResolvedValueOnce(catalog)
      .mockRejectedValueOnce(new Error("catalog unavailable"));
    vi.spyOn(api, "createCredential").mockRejectedValueOnce(
      new ApiError(409, "usage policy changed", "usage_policy_revision_mismatch"),
    );
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^上游产品/), { target: { value: "bigmodel-global-coding-api" } });
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "coding-key" } });
    const checkbox = screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ });
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    expect(await screen.findByText("无法刷新当前使用条款。请关闭表单，并在服务商目录恢复后重试。")).toBeVisible();
    expect(checkbox).toBeDisabled();
    expect(screen.getByRole("button", { name: "加密保存" })).toBeDisabled();
  });

  // A Claude Code OAuth token and an Anthropic Console API key are both
  // `sk-ant-` secrets going into the same field, and Anthropic's terms allow
  // only one of them here. §7.2 keeps that recognition in the Admin handler —
  // the console never inspects key content — so all this has to prove is that
  // the named refusal comes back readable instead of as an English sentence.
  it("explains a refused Claude subscription token in the reader's language", async () => {
    vi.spyOn(api, "createCredential").mockRejectedValueOnce(
      new ApiError(
        400,
        "this is a Claude subscription OAuth token, not an Anthropic Console API key",
        "anthropic_subscription_token_refused",
      ),
    );
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Claude Max" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "anthropic" } });
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "sk-ant-oat01-pasted-from-claude-code" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    expect(await screen.findByText(/不是 Anthropic Console 的 API Key/)).toBeVisible();
    // The key the operator pasted is not echoed back onto the screen.
    expect(screen.queryByText(/sk-ant-oat01-pasted-from-claude-code/)).toBeNull();
  });

  it("lets a legacy restricted credential record the current terms during rotation", async () => {
    const credential: Credential = {
      id: "credential_legacy_coding", name: "Legacy Coding Plan", type: "bigmodel",
      access_surface: "bigmodel-cn-coding-api", offering_id: "bigmodel.coding-plan", region_id: "cn",
      scheme: "bigmodel.coding-plan-key", bound_base_url: "https://open.bigmodel.cn:443",
      secret_configured: true, key_version: 1, usage_policy_current: false, revision: 4,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [credential], next_cursor: "" });
    const rotate = vi.spyOn(api, "rotateCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "轮换" }));
    expect(screen.getByText("该订阅产品有专门使用条款")).toBeVisible();
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "安全轮换" }));

    await waitFor(() => expect(rotate).toHaveBeenCalledOnce());
    expect(rotate.mock.calls[0][1]).toMatchObject({
      acknowledged_policy_revision: "bigmodel-coding-plan-cn-2026-09-10",
    });
  });

  it("offers each subscription product the account evidence supports", async () => {
		renderPage();

		fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
		fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
		fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "minimax" } });
		let products = screen.getByLabelText(/^上游产品/) as HTMLSelectElement;
		const miniMaxLabels = Array.from(products.options).map((option) => option.text);
		expect(miniMaxLabels).toContain("MiniMax Subscription Access（订阅与 Credits） · 中国大陆");
		expect(miniMaxLabels).toContain("MiniMax Subscription Access（订阅与 Credits） · 海外");

		// Kimi Code is offered since its subscription key was driven, and it is
		// offered without a region: one Coding host, one measured account, and
		// nothing establishing a mainland/international balance boundary. A pair
		// of regional options here would be the console inventing one.
		fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "kimi" } });
		products = screen.getByLabelText(/^上游产品/) as HTMLSelectElement;
		const kimiLabels = Array.from(products.options).map((option) => option.text);
		expect(kimiLabels).toContain("Kimi 开放平台");
		expect(kimiLabels).toContain("Kimi Code（订阅）");
		expect(kimiLabels.some((label) => /Kimi Code.*(中国大陆|海外)/.test(label))).toBe(false);
	});

  it("requires endpoint-specific acknowledgement for unverified MiniMax global API credentials", async () => {
    const catalog = structuredClone(providerProfilesFixture) as unknown as ProviderProfilesCatalog;
    const offering = catalog.provider_types.find((entry) => entry.type === "minimax")?.offerings
      .find((entry) => entry.id === "minimax.api-platform");
    if (!offering) throw new Error("fixture has no MiniMax API offering");
    expect(offering.requires_usage_warning).toBe(true);
    vi.mocked(api.providerProfiles).mockResolvedValueOnce(catalog);
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "MiniMax global" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "minimax" } });
    fireEvent.change(screen.getByLabelText(/^上游产品/), { target: { value: "minimax-api" } });
    expect(screen.getByLabelText(/^账号地域/)).toHaveValue("global");
    expect(screen.getByText(/产品身份待人工确认/)).toBeVisible();
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "minimax-key" } });
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      access_surface: "minimax-api",
      base_url: "https://api.minimax.io",
      acknowledged_policy_revision: "minimax-subscription-global-2026-09-10",
    });
  });

  it("keeps the sole conservative MiniMax policy on an unknown proxy endpoint", async () => {
    const catalog = structuredClone(providerProfilesFixture) as unknown as ProviderProfilesCatalog;
    const offering = catalog.provider_types.find((entry) => entry.type === "minimax")?.offerings
      .find((entry) => entry.id === "minimax.api-platform");
    if (!offering) throw new Error("fixture has no MiniMax API offering");
    expect(offering.requires_usage_warning).toBe(true);
    vi.mocked(api.providerProfiles).mockResolvedValueOnce(catalog);
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(screen.getByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "MiniMax proxy" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "minimax" } });
    fireEvent.change(screen.getByLabelText(/^上游产品/), { target: { value: "minimax-api" } });
    fireEvent.change(screen.getByLabelText(/^地址绑定/), { target: { value: "https://minimax-proxy.example" } });

    expect(screen.getByLabelText(/^账号地域/)).toHaveValue("");
    expect(screen.getByText(/产品身份待人工确认/)).toBeVisible();
    fireEvent.change(screen.getByLabelText(/^服务商密钥/), { target: { value: "minimax-key" } });
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      base_url: "https://minimax-proxy.example",
      acknowledged_policy_revision: "minimax-subscription-global-2026-09-10",
    });
  });

  it("requires the same MiniMax global acknowledgement when binding a provider", async () => {
    const catalog = structuredClone(providerProfilesFixture) as unknown as ProviderProfilesCatalog;
    const offering = catalog.provider_types.find((entry) => entry.type === "minimax")?.offerings
      .find((entry) => entry.id === "minimax.api-platform");
    if (!offering) throw new Error("fixture has no MiniMax API offering");
    expect(offering.requires_usage_warning).toBe(true);
    vi.mocked(api.providerProfiles).mockResolvedValueOnce(catalog);
    const credential: Credential = {
      id: "credential_minimax", name: "MiniMax global", type: "minimax", access_surface: "minimax-api",
      offering_id: "minimax.api-platform", region_id: "", scheme: "bearer.static",
      bound_base_url: "https://api.minimax.io:443", secret_configured: true, key_version: 1, revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [credential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "MiniMax global" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "minimax" } });
    expect(screen.getByText(/产品身份待人工确认/)).toBeVisible();
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      acknowledged_policy_revision: "minimax-subscription-global-2026-09-10",
    });
  });

  it("requires a fresh usage acknowledgement when a subscription credential is bound to a connection", async () => {
    const codingCredential: Credential = {
      id: "credential_coding", name: "Coding Plan", type: "bigmodel",
      access_surface: "bigmodel-cn-coding-api", offering_id: "bigmodel.coding-plan", region_id: "cn",
      scheme: "bigmodel.coding-plan-key", bound_base_url: "https://open.bigmodel.cn:443",
      secret_configured: true, key_version: 1, revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [codingCredential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^API 接口/), { target: { value: "bigmodel.cn.coding.chat.v1" } });

    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));
    expect(create).not.toHaveBeenCalled();
    const disclosure = screen.getByText("该订阅产品有专门使用条款").closest("details");
    expect(disclosure).toHaveAttribute("open");
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      profile_id: "bigmodel.cn.coding.chat.v1",
      credential_id: codingCredential.id,
      acknowledged_policy_revision: "bigmodel-coding-plan-cn-2026-09-10",
    });
  });

  it("refreshes changed subscription terms before retrying a provider connection", async () => {
    const codingCredential: Credential = {
      id: "credential_coding", name: "Coding Plan", type: "bigmodel",
      access_surface: "bigmodel-cn-coding-api", offering_id: "bigmodel.coding-plan", region_id: "cn",
      scheme: "bigmodel.coding-plan-key", bound_base_url: "https://open.bigmodel.cn:443",
      secret_configured: true, key_version: 1, revision: 1,
    };
    const oldCatalog = providerProfilesFixture as unknown as ProviderProfilesCatalog;
    const refreshedCatalog = structuredClone(oldCatalog);
    const document = refreshedCatalog.provider_types
      .find((entry) => entry.type === "bigmodel")?.offerings
      .find((entry) => entry.id === "bigmodel.coding-plan")?.documentation
      .find((entry) => entry.region === "cn");
    if (!document) throw new Error("fixture has no mainland Coding Plan policy");
    document.policy_revision = "bigmodel-coding-plan-cn-2026-09-11";
    let finishRefresh!: (catalog: ProviderProfilesCatalog) => void;
    vi.mocked(api.providerProfiles)
      .mockResolvedValueOnce(oldCatalog)
      .mockImplementationOnce(() => new Promise((resolve) => { finishRefresh = resolve; }));
    vi.mocked(api.credentials).mockResolvedValue({ items: [codingCredential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider")
      .mockRejectedValueOnce(new ApiError(409, "usage policy changed", "usage_policy_revision_mismatch"))
      .mockResolvedValueOnce({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^API 接口/), { target: { value: "bigmodel.cn.coding.chat.v1" } });
    const checkbox = screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ });
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(checkbox).toBeDisabled());
    expect(checkbox.closest("details")).toHaveAttribute("open");
    finishRefresh(refreshedCatalog);
    await waitFor(() => expect(checkbox).toBeEnabled());
    await waitFor(() => expect(checkbox).toHaveFocus());
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledTimes(2));
    expect(create.mock.calls[1][0]).toMatchObject({
      profile_id: "bigmodel.cn.coding.chat.v1",
      acknowledged_policy_revision: "bigmodel-coding-plan-cn-2026-09-11",
    });
  });

  it("keeps provider connection creation disabled when changed terms cannot be refreshed", async () => {
    const codingCredential: Credential = {
      id: "credential_coding", name: "Coding Plan", type: "bigmodel",
      access_surface: "bigmodel-cn-coding-api", offering_id: "bigmodel.coding-plan", region_id: "cn",
      scheme: "bigmodel.coding-plan-key", bound_base_url: "https://open.bigmodel.cn:443",
      secret_configured: true, key_version: 1, revision: 1,
    };
    vi.mocked(api.providerProfiles)
      .mockResolvedValueOnce(providerProfilesFixture as unknown as ProviderProfilesCatalog)
      .mockRejectedValueOnce(new Error("catalog unavailable"));
    vi.mocked(api.credentials).mockResolvedValue({ items: [codingCredential], next_cursor: "" });
    vi.spyOn(api, "createProvider").mockRejectedValueOnce(
      new ApiError(409, "usage policy changed", "usage_policy_revision_mismatch"),
    );
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Coding Plan" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^API 接口/), { target: { value: "bigmodel.cn.coding.chat.v1" } });
    const checkbox = screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ });
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    expect(await screen.findByText("无法刷新当前使用条款。请关闭表单，并在服务商目录恢复后重试。")).toBeVisible();
    expect(checkbox).toBeDisabled();
    expect(screen.getByRole("button", { name: "创建并应用" })).toBeDisabled();
  });

  it("lets a provider with a stale acknowledgement confirm the current revision in place", async () => {
    const credential: Credential = {
      id: "credential_coding", name: "Coding Plan", type: "bigmodel",
      access_surface: "bigmodel-cn-coding-api", offering_id: "bigmodel.coding-plan", region_id: "cn",
      scheme: "bigmodel.coding-plan-key", bound_base_url: "https://open.bigmodel.cn:443",
      secret_configured: true, key_version: 1, usage_policy_current: true, revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [credential], next_cursor: "" });
    vi.mocked(api.providers).mockResolvedValue({ items: [{
      id: "provider_coding", name: "Coding Plan", type: "bigmodel", base_url: "https://open.bigmodel.cn",
      access_surface: "bigmodel-cn-coding-api", profile_id: "bigmodel.cn.coding.chat.v1",
      credential_scheme: "bigmodel.coding-plan-key", credential_id: credential.id,
      capabilities: { chat: true }, capability_evidence: {}, max_concurrency: 0, enabled: true, revision: 7,
      usage_policy_acknowledgement: {
        offering_id: "bigmodel.coding-plan", access_surface: "bigmodel-cn-coding-api", account_region_id: "cn",
        policy_revision: "bigmodel-coding-plan-cn-2026-01-01", product_identity_assurance: "mechanically_verified",
      },
    } as never], next_cursor: "" });
    const update = vi.spyOn(api, "updateProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByLabelText("更多操作 — Coding Plan"));
    fireEvent.click(await screen.findByRole("button", { name: "编辑 — Coding Plan" }));
    expect(screen.getByText("该订阅产品有专门使用条款")).toBeVisible();
    fireEvent.click(screen.getByRole("checkbox", { name: /我已阅读当前地域的官方说明/ }));
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));

    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0][1]).toMatchObject({
      acknowledged_policy_revision: "bigmodel-coding-plan-cn-2026-09-10",
    });
  });

  // One product, two account hosts, keys that are not interchangeable. The
  // region is the endpoint here, so choosing it writes the endpoint — and an
  // address the upstream does not publish is unknown rather than refused,
  // because an operator may front any upstream with a proxy.
  it("writes the endpoint from the account region, and tolerates a fronted one", async () => {
    const create = vi.spyOn(api, "createCredential").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "＋ 凭据" }));
    fireEvent.change(screen.getByLabelText("凭据名称"), { target: { value: "Kimi" } });
    fireEvent.change(screen.getByLabelText("服务商类型"), { target: { value: "kimi" } });

    const region = screen.getByLabelText(/^账号地域/) as HTMLSelectElement;
    expect(region.value).toBe("global");
    fireEvent.change(region, { target: { value: "cn" } });
    expect((screen.getByLabelText(/^地址绑定/) as HTMLInputElement).value).toBe("https://api.moonshot.cn");

    fireEvent.change(screen.getByLabelText(/^地址绑定/), { target: { value: "https://kimi.internal.example" } });
    expect((screen.getByLabelText(/^账号地域/) as HTMLSelectElement).value).toBe("");
    expect(screen.getByRole("option", { name: "自定义端点（地域未知）" })).toBeInTheDocument();

    fireEvent.change(await screen.findByLabelText(/^服务商密钥/), { target: { value: "kimi-key" } });
    fireEvent.click(screen.getByRole("button", { name: "加密保存" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      type: "kimi",
      access_surface: "kimi-api",
      base_url: "https://kimi.internal.example",
    });
  });

  // A connection picks an implementation only where there is one to pick. This
  // used to be a `type === "bedrock"` branch, so BigModel's two regional
  // profiles were unreachable and every connection took the type default.
  it("saves the exact BigModel profile the connection selected", async () => {
    const globalCredential: Credential = {
      id: "credential_zai",
      name: "Z.AI",
      type: "bigmodel",
      access_surface: "bigmodel-global-general-api",
      offering_id: "bigmodel.general-api",
      region_id: "global",
      scheme: "bigmodel.api-key",
      bound_base_url: "https://api.z.ai:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [globalCredential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Z.AI" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bigmodel" } });
    fireEvent.change(screen.getByLabelText(/^API 接口/), { target: { value: "bigmodel.global.chat.v1" } });
    const address = screen.getByLabelText(/^基础地址/);
    fireEvent.change(address, { target: { value: "https://open.bigmodel.cn" } });
    const mismatch = screen.getByText("该官方端点属于另一个账号地域。请选择对应的产品地域，或改回当前地域的正确端点。");
    expect(mismatch).toBeVisible();
    expect(address).toHaveAttribute("aria-invalid", "true");
    expect(address.getAttribute("aria-describedby")).toContain(mismatch.id);
    expect(screen.getByRole("button", { name: "创建并应用" })).toBeDisabled();
    fireEvent.change(screen.getByLabelText(/^基础地址/), { target: { value: "https://zai.internal.example" } });
    expect(screen.getByText("正在使用自定义端点；产品账号地域保持不变，但无法从该端点验证地域。")).toBeVisible();
    fireEvent.change(screen.getByLabelText(/^基础地址/), { target: { value: "https://api.z.ai" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      type: "bigmodel",
      profile_id: "bigmodel.global.chat.v1",
      access_surface: "bigmodel-global-general-api",
      credential_scheme: "bigmodel.api-key",
    });
  });

  it("shows endpoint-derived account region in provider rows", async () => {
    const kimiCredential: Credential = {
      id: "credential_kimi", name: "Kimi global", type: "kimi", access_surface: "kimi-api",
      offering_id: "kimi.open-platform", region_id: "", scheme: "bearer.static",
      bound_base_url: "https://api.moonshot.ai:443", secret_configured: true, key_version: 1, revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [kimiCredential], next_cursor: "" });
    vi.mocked(api.providers).mockResolvedValue({ items: [{
      id: "provider_kimi", name: "Kimi global", type: "kimi", base_url: "https://api.moonshot.ai",
      access_surface: "kimi-api", profile_id: "kimi.chat.v1", credential_scheme: "kimi.api-key",
      capability_evidence: {}, credential_id: kimiCredential.id, capabilities: { chat: true },
      max_concurrency: 0, enabled: true, revision: 1,
    } as never], next_cursor: "" });
    renderPage();

    const row = (await screen.findAllByText("Kimi global")).map((item) => item.closest<HTMLElement>(".provider-row")).find(Boolean);
    expect(row).not.toBeNull();
    // The product is named alongside the region because Kimi now sells two: the
    // Open Platform account this connection is on, and the Code subscription.
    // While it sold one, naming it said nothing and the row showed the region
    // alone.
    expect(within(row!).getByText("Kimi 开放平台 · 海外")).toBeVisible();
  });

  it("lets an OpenAI connection select Responses while retaining the credential", async () => {
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "OpenAI" } });
    const implementation = screen.getByRole("combobox", { name: /^API 接口/ });
    expect(implementation).toHaveValue("openai.chat-embeddings.v1");
    expect(within(implementation).getAllByRole("option")).toHaveLength(2);
    fireEvent.change(implementation, { target: { value: "openai.responses.v1" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      profile_id: "openai.responses.v1", access_surface: "openai-api",
      credential_scheme: "bearer.static", base_url: "https://api.openai.com",
    });
  });

  it.each(["openai.chat-embeddings.v1", "openai.responses.v1"])("creates a media-only connection from %s", async (implementationID) => {
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Images only" } });
    fireEvent.change(screen.getByRole("combobox", { name: /^API 接口/ }), { target: { value: implementationID } });
    // Clear the protocol defaults, including capabilities depending on Chat.
    expandDisclosure("开放能力");
    const grid = screen.getByRole("checkbox", { name: /图像/ }).closest(".capability-grid")!;
    for (const input of within(grid as HTMLElement).getAllByRole("checkbox")) {
      if ((input as HTMLInputElement).checked) fireEvent.click(input);
    }
    fireEvent.click(screen.getByRole("checkbox", { name: /图像/ }));
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));
    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({
      profile_id: "openai.media-resources.v1", access_surface: "openai-api",
      credential_id: openAICredential.id, capabilities: { images: true, chat: false, embeddings: false },
    });
  });

  it("keeps the Media anchor when editing an existing media-only connection", async () => {
    vi.mocked(api.providers).mockResolvedValue({ items: [{
      id: "media_only", name: "Images only", type: "openai", base_url: "https://api.openai.com",
      access_surface: "openai-api", profile_id: "openai.media-resources.v1", credential_scheme: "bearer.static",
      credential_id: openAICredential.id, capability_evidence: {}, capabilities: { images: true },
      max_concurrency: 0, enabled: true, revision: 1,
      bindings: [{ id: "binding_media", profile_id: "openai.media-resources.v1", enabled: true, capabilities: { images: true } }],
    } as never], next_cursor: "" });
    const update = vi.spyOn(api, "updateProvider").mockResolvedValue({} as never);
    renderPage();
    fireEvent.click(await screen.findByLabelText("更多操作 — Images only"));
    fireEvent.click(await screen.findByRole("button", { name: "编辑 — Images only" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Renamed images" } });
    fireEvent.click(screen.getByRole("button", { name: "保存并应用" }));
    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0][1]).toMatchObject({
      name: "Renamed images", profile_id: "openai.media-resources.v1", capabilities: { images: true },
    });
  });

  // Regression for 261202-F-16: toggling a provider's enabled state must carry
  // allowed_anthropic_betas through the full PUT instead of silently clearing it.
  it("preserves allowed_anthropic_betas when disabling a provider", async () => {
    vi.mocked(api.providers).mockResolvedValue({ items: [{
      id: "prv_anthropic", name: "Claude Prod", type: "anthropic", base_url: "https://api.anthropic.com",
      access_surface: "anthropic-api", profile_id: "anthropic.messages.2023-06-01", credential_scheme: "x-api-key.static",
      credential_id: openAICredential.id, capability_evidence: {}, capabilities: { chat: true, streaming: true },
      allowed_anthropic_betas: ["prompt-caching-2024-07-31"],
      max_concurrency: 0, enabled: true, revision: 2,
    } as never], next_cursor: "" });
    const update = vi.spyOn(api, "updateProvider").mockResolvedValue({} as never);

    renderPage();
    fireEvent.click(await screen.findByLabelText("更多操作 — Claude Prod"));
    fireEvent.click(await screen.findByRole("button", { name: "禁用 — Claude Prod" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "禁用" }));

    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(update.mock.calls[0][1]).toMatchObject({
      enabled: false,
      allowed_anthropic_betas: ["prompt-caching-2024-07-31"],
    });
  });

  it.each([
    {
      name: "Mantle",
      surface: "bedrock-mantle" as const,
      scheme: "aws.bedrock.api-key" as const,
      boundBaseURL: "https://bedrock-mantle.ap-southeast-1.api.aws:443",
    },
  ])("hides the default port while rotating a Bedrock $name credential", async ({ name, surface, scheme, boundBaseURL }) => {
    void surface;
    void scheme;
    const credential: Credential = {
      id: `credential_${name}`,
      name,
      type: "bedrock",
      access_surface: surface,
      scheme,
      offering_id: surface === "bedrock-mantle" ? "aws.bedrock-mantle" : "aws.bedrock-runtime",
      region_id: "",
      bound_base_url: boundBaseURL,
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [credential], next_cursor: "" });
    const rotate = vi.spyOn(api, "rotateCredential")
      .mockRejectedValueOnce(stepUpRequired())
      .mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    fireEvent.click(await screen.findByRole("button", { name: "轮换" }));
    expect(screen.getByLabelText("服务商类型")).toBeDisabled();
    const displayBaseURL = boundBaseURL.replace(/:443$/, "");
    expect(screen.getByLabelText(/^地址绑定/)).toHaveValue(displayBaseURL);
    fireEvent.change(screen.getByLabelText(/^新密钥/), { target: { value: "rotated-secret" } });
    // Replacing credential material asks who is doing it, like deleting it does
    // — once the re-authentication window has closed, which the first attempt
    // finds out.
    fireEvent.click(screen.getByRole("button", { name: "安全轮换" }));
    fireEvent.change(await screen.findByLabelText(/^当前密码/), { target: { value: "a passphrase" } });
    fireEvent.click(screen.getByRole("button", { name: "安全轮换" }));

    await waitFor(() => expect(rotate).toHaveBeenCalledTimes(2));
    expect(rotate.mock.calls[1]).toEqual([
      credential.id,
      expect.objectContaining({
        type: "bedrock",
        base_url: displayBaseURL,
        secret: "rotated-secret",
      }),
      credential.revision,
      expect.objectContaining({ currentPassword: "a passphrase" }),
    ]);
    // The pair is left out of a rotation so the server keeps what the credential
    // was sealed to. Sending the form's own answer would re-point a credential
    // stored on a surface this build no longer offers at the one it does.
    expect(rotate.mock.calls[1][1]).not.toHaveProperty("access_surface");
    expect(rotate.mock.calls[1][1]).not.toHaveProperty("scheme");
  });

  it("keeps a credential for a withdrawn product readable and deletable but not rotatable", async () => {
    const credential: Credential = {
      id: "credential_agent_runtime",
      name: "Agent Runtime",
      type: "bedrock",
      access_surface: "bedrock-agent-runtime",
      scheme: "aws.sigv4.explicit-session",
      offering_id: "aws.bedrock-runtime",
      region_id: "",
      bound_base_url: "https://bedrock-agent-runtime.eu-west-1.amazonaws.com:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [credential], next_cursor: "" });
    renderPage();

    fireEvent.click(await screen.findByRole("tab", { name: /凭据库/ }));
    expect(await screen.findByText("该产品接口已撤回")).toBeVisible();
    expect(screen.getByRole("button", { name: "轮换" })).toBeDisabled();
    expect(screen.getByRole("button", { name: /查看详情/ })).toBeEnabled();
    expect(screen.getByLabelText("更多操作")).toBeVisible();
  });

  // The Bedrock Mantle profiles are Beta and their capability set is fixed by
  // the build. The form used to offer the capability checkboxes for them, so an
  // operator could tick embeddings or reasoning on a profile that cannot serve
  // them and have the request accepted. The backend now refuses that; the form
  // must not present it as a choice in the first place.
  it.each([
    "bedrock.mantle.chat.v1",
    "bedrock.mantle.openai.chat.v1",
    "bedrock.mantle.responses.v1",
    "bedrock.mantle.openai.responses.v1",
    "bedrock.mantle.anthropic.messages.v1",
  ])("presents %s capabilities as fixed rather than selectable", async (profile) => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "Mantle",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    fireEvent.change(await screen.findByRole("combobox", { name: /^API 接口/ }), { target: { value: profile } });

    expect(screen.getByRole("heading", { name: "开放能力" })).toBeVisible();
    expect(screen.queryByRole("checkbox", { name: "对话" })).not.toBeInTheDocument();
    expect(screen.queryByRole("checkbox", { name: "向量嵌入" })).not.toBeInTheDocument();
  });

  // The field shipped with its Chinese label set to the English string, so it
  // rendered in a Latin face beside every other label in the form and read as a
  // different component. Pinned by the label the operator actually sees.
  it("labels the Bedrock project field in the active locale", async () => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "Mantle",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    fireEvent.change(await screen.findByRole("combobox", { name: /^API 接口/ }), { target: { value: "bedrock.mantle.openai.chat.v1" } });

    // The hint lives inside the same label element, so the accessible name is
    // label plus hint; anchor on the label itself.
    const project = screen.getByLabelText(/^Bedrock 项目（Project ID）/);
    expect(project).toBeVisible();
    expect(project).toHaveAttribute("placeholder", "默认项目");
    // Same wrapper and class as every other field in this form, so the label,
    // input and hint inherit one set of rules.
    expect(project.closest("label")).toHaveClass("field");
    expect(project.closest("label")?.parentElement).toBe(
      screen.getByLabelText(/基础地址/).closest("label")?.parentElement,
    );
  });

  // A rejected save used to look like a dead button: the notice rendered at the
  // bottom of a form that scrolls behind a sticky footer, so the operator saw
  // nothing happen and clicked again. The failure now comes to them, carries
  // the reason in their own language, and takes focus so it is announced.
  it("brings a rejected provider save into view and explains it", async () => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "Mantle",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    // A value the form itself accepts, so what is under test is the server's
    // refusal travelling back to the operator rather than the local check.
    vi.spyOn(api, "createProvider").mockRejectedValue(
      new ApiError(400, "bedrock project id must be `proj_` followed by alphanumerics", "bedrock_project_id_invalid"),
    );
    const scrolled: unknown[] = [];
    Element.prototype.scrollIntoView = function scrollIntoView(this: Element, options?: unknown) {
      scrolled.push(this);
      void options;
    };
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "AwsBedrockMantle" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    fireEvent.change(await screen.findByRole("combobox", { name: /^API 接口/ }), { target: { value: "bedrock.mantle.openai.chat.v1" } });
    fireEvent.change(screen.getByLabelText(/^Bedrock 项目/), { target: { value: "proj_wahool1" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("这里要填 AWS 项目的 id（proj_ 开头），不是项目名称");
    const container = alert.closest(".form-submit-error");
    expect(container).not.toBeNull();
    await waitFor(() => expect(scrolled).toContain(container));
    await waitFor(() => expect(document.activeElement).toBe(container));
  });

  // A missing name and a malformed project ID both used to end at a submit
  // handler that returned without doing anything: no request, no message, and a
  // button that looked broken. Both now name the field that stopped the save.
  it("names the fields that stop a provider save instead of doing nothing", async () => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "Mantle",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    fireEvent.change(await screen.findByRole("combobox", { name: /^API 接口/ }), { target: { value: "bedrock.mantle.openai.chat.v1" } });
    fireEvent.change(screen.getByLabelText(/^Bedrock 项目/), { target: { value: "5amaxg" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    expect(create).not.toHaveBeenCalled();
    expect(await screen.findByText("请输入服务商名称。")).toBeVisible();
    expect(screen.getByText(/必须是 AWS 签发的 proj_ 开头加字母数字的 ID/)).toBeVisible();
    expect(screen.getByLabelText(/^服务商名称/)).toHaveAttribute("aria-invalid", "true");
    // The reason sits on the field, so the field is what the form scrolls to
    // and focuses; no second summary line repeats it near the footer.
    await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText(/^服务商名称/)));
    expect(document.querySelector(".form-submit-error")).toBeNull();

    // A workspace identifier from the neighbouring product is the likeliest
    // paste, so it is refused by name rather than as a generic format error.
    fireEvent.change(screen.getByLabelText(/^Bedrock 项目/), { target: { value: "wrkspc_abc123" } });
    fireEvent.change(screen.getByLabelText(/^服务商名称/), { target: { value: "AwsBedrockMantle" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    expect(create).not.toHaveBeenCalled();
    expect(await screen.findByText(/Claude Platform on AWS 的工作区标识/)).toBeVisible();

    // `default` is AWS's name for the account default project, which is what an
    // empty value already means, so it is normalised away rather than sent.
    fireEvent.change(screen.getByLabelText(/^Bedrock 项目/), { target: { value: " default " } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    await waitFor(() => expect(create).toHaveBeenCalledOnce());
    expect(create.mock.calls[0][0]).toMatchObject({ name: "AwsBedrockMantle", bedrock_project_id: "" });
    // The save closed its own modal, so its confirmation has no anchor left on
    // the page and belongs in the notification column.
    expect(await screen.findByText("服务商已创建并应用")).toBeVisible();
  });

  // Every field that failed keeps its message, and the first one takes focus.
  // Clearing one of them is a keystroke in that field: re-running the focus move
  // on it sent the caret to the next still-invalid control, so the rest of what
  // was being typed landed in the wrong field.
  it("does not move focus out of the field being corrected", async () => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "Mantle",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    Element.prototype.scrollIntoView = function scrollIntoView() {};
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    fireEvent.change(await screen.findByRole("combobox", { name: /^API 接口/ }), { target: { value: "bedrock.mantle.openai.chat.v1" } });
    // Two refusals at once: an empty name and a malformed project id.
    fireEvent.change(screen.getByLabelText(/^Bedrock 项目/), { target: { value: "5amaxg" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    // The move is scheduled on an animation frame, so each step waits one out —
    // otherwise the assertion reads the caret before anything could move it.
    const frame = () => act(async () => { await new Promise((resolve) => requestAnimationFrame(() => resolve(null))); });
    const nameField = screen.getByLabelText(/^服务商名称/);
    await frame();
    expect(document.activeElement).toBe(nameField);

    fireEvent.change(nameField, { target: { value: "A" } });
    await waitFor(() => expect(screen.queryByText(/必填；模型部署选择上游连接时看到的就是这个名称/)).toBeNull());
    await frame();
    expect(document.activeElement).toBe(nameField);
    // The other field keeps its own message; it just did not steal the caret.
    expect(screen.getByText(/必须是 AWS 签发的 proj_ 开头加字母数字的 ID/)).toBeVisible();
  });

  // A provider with no capability can carry no deployment. The save button used
  // to be disabled, which said nothing about why; the refusal now has to say it,
  // and it is the one refusal with no field of its own to carry it.
  it("refuses a provider with every capability switched off and says so", async () => {
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    const scrolled: unknown[] = [];
    Element.prototype.scrollIntoView = function scrollIntoView(this: Element) {
      scrolled.push(this);
    };
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "OpenAI" } });
    expandDisclosure("开放能力");
    for (const capability of screen.getAllByRole("checkbox")) {
      if ((capability as HTMLInputElement).checked && capability.getAttribute("aria-label") !== "启用") {
        fireEvent.click(capability);
      }
    }
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    expect(create).not.toHaveBeenCalled();
    const alert = await screen.findByText("至少开放一项能力。");
    const container = alert.closest(".form-submit-error");
    expect(container).not.toBeNull();
    await waitFor(() => expect(scrolled).toContain(container));
    await waitFor(() => expect(document.activeElement).toBe(container));
  });

  // errors.anthropicBetas was a dead key: nothing set it, so an illegal token
  // reached the operator as a generic banner with no field highlighted.
  it("names the anthropic-beta field when a token is malformed", async () => {
    const anthropicCredential: Credential = {
      id: "credential_anthropic",
      name: "Anthropic production",
      type: "anthropic",
      access_surface: "anthropic-api",
      offering_id: "anthropic.console-api",
      region_id: "",
      scheme: "anthropic.x-api-key",
      bound_base_url: "https://api.anthropic.com:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [anthropicCredential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "Anthropic" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "anthropic" } });
    const betas = await screen.findByLabelText(/^Anthropic Beta 允许列表/);
    fireEvent.change(betas, { target: { value: "Context-Management-2025-06-27" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    expect(create).not.toHaveBeenCalled();
    expect(await screen.findByText(/只能包含小写字母/)).toBeVisible();
    expect(betas).toHaveAttribute("aria-invalid", "true");
  });

  // Upstream egress is a decision the operator makes per connection, so the
  // capability has to be offered — and offered switched off.
  it("offers provider-executed tools on an Anthropic connection without enabling it", async () => {
    const anthropicCredential: Credential = {
      id: "credential_anthropic",
      name: "Anthropic production",
      type: "anthropic",
      access_surface: "anthropic-api",
      offering_id: "anthropic.console-api",
      region_id: "",
      scheme: "anthropic.x-api-key",
      bound_base_url: "https://api.anthropic.com:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [anthropicCredential], next_cursor: "" });
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "anthropic" } });
    expandDisclosure("开放能力");
    const egress = await screen.findByRole("checkbox", { name: /服务商侧执行工具/ });
    expect(egress).not.toBeChecked();
    expect(egress).not.toBeDisabled();
  });

  // Every other capability decides what Halro relays; this one decides who else
  // gets to make requests, and the traffic it admits never passes through
  // Halro's transport. A checkbox row conveys none of that, so the consequence
  // is stated where it is accepted — in what it means, not what it is called.
  it("states what provider-executed tools admits, at the moment it is turned on", async () => {
    const anthropicCredential: Credential = {
      id: "credential_anthropic",
      name: "Anthropic production",
      type: "anthropic",
      access_surface: "anthropic-api",
      offering_id: "anthropic.console-api",
      region_id: "",
      scheme: "anthropic.x-api-key",
      bound_base_url: "https://api.anthropic.com:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [anthropicCredential], next_cursor: "" });
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "anthropic" } });
    expandDisclosure("开放能力");
    const egress = await screen.findByRole("checkbox", { name: /服务商侧执行工具/ });
    expect(screen.queryByText(/流量不经过 Halro/)).not.toBeInTheDocument();

    fireEvent.click(egress);

    expect(await screen.findByText(/流量不经过 Halro/)).toBeVisible();
    const disclosure = screen.getByText("开放能力", { selector: ".disclosure-title" }).closest("details")!;
    fireEvent.click(disclosure.querySelector("summary")!);
    expect(disclosure).not.toHaveAttribute("open");
    expect(screen.getByText(/流量不经过 Halro/)).toBeVisible();
    // Named in the reader's language, not as the implementation spells it.
    expect(screen.queryByText(/provider_executed_tools/)).not.toBeInTheDocument();
  });

  // Without the matrix the forms cannot open at all, which makes a failed fetch
  // the difference between editing connections and not. Reloading the page is
  // not an answer an operator should have to find on their own.
  it("offers a retry when the capability matrix cannot be read", async () => {
    vi.mocked(api.providerProfiles).mockRejectedValueOnce(new ApiError(503, "request failed (503)"));
    renderPage();

    const retry = await screen.findByRole("button", { name: "重试" });
    vi.mocked(api.providerProfiles).mockClear();
    fireEvent.click(retry);

    await waitFor(() => expect(api.providerProfiles).toHaveBeenCalled());
    await waitFor(() => expect(screen.queryByRole("button", { name: "重试" })).not.toBeInTheDocument());
    // And the connection form opens again once it arrives.
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    expect(await screen.findByLabelText("服务商名称")).toBeVisible();
  });

  // A credential is encrypted against the endpoint it was saved for, so a base
  // URL edited afterwards invalidates the pairing. The refusal used to reach the
  // operator as "credential type or audience does not match provider", which
  // names neither URL and does not say which of the two to change.
  it("refuses a credential sealed to a different base URL and names both endpoints", async () => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "AWS-EAST2-365",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    const create = vi.spyOn(api, "createProvider").mockResolvedValue({} as never);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "AwsBedrockMantle" } });
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    fireEvent.change(await screen.findByRole("combobox", { name: /^API 接口/ }), { target: { value: "bedrock.mantle.openai.chat.v1" } });
    // The endpoint the credential is sealed to is in the option itself, so the
    // choice can be made without leaving the form.
    expect(screen.getByRole("option", { name: "AWS-EAST2-365 · https://bedrock-mantle.us-east-1.api.aws" })).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(/^基础地址/), { target: { value: "https://bedrock-mantle.us-east-2.api.aws" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    expect(create).not.toHaveBeenCalled();
    // Short on the field that is wrong, with the endpoint to reconcile stated
    // on the field that has to change.
    expect(await screen.findByText("地址绑定不匹配")).toBeVisible();
    expect(screen.getByLabelText(/^加密凭据/)).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByText("所选凭据绑定的是 https://bedrock-mantle.us-east-1.api.aws。")).toBeVisible();

    // A default port on one side and none on the other is the same endpoint,
    // which is how the server compares them too.
    fireEvent.change(screen.getByLabelText(/^基础地址/), { target: { value: "https://bedrock-mantle.us-east-1.api.aws:443" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));
    await waitFor(() => expect(create).toHaveBeenCalledOnce());
  });

  // The same refusal made server-side — a base URL changed in another tab, say —
  // arrives with both endpoints as data, so it is explained rather than reduced
  // to "the request is invalid" over an English sentinel.
  it("explains a server-side credential endpoint mismatch in the reader's language", async () => {
    vi.spyOn(api, "createProvider").mockRejectedValue(
      Object.assign(
        new ApiError(
          400,
          "credential is bound to https://api.openai.com:443, this provider's base URL is https://gateway.example:8443",
          "credential_base_url_mismatch",
          "",
          {
            code: "credential_base_url_mismatch",
            credential_base_url: "https://api.openai.com:443",
            provider_base_url: "https://gateway.example:8443",
          },
        ),
      ),
    );
    Element.prototype.scrollIntoView = function scrollIntoView() {};
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "OpenAI" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("这份凭据加密时绑定的是 https://api.openai.com:443");
    expect(alert).toHaveTextContent("当前连接的基础地址是 https://gateway.example:8443");
    expect(alert).not.toHaveTextContent("credential is bound to");
  });

  // The localized sentence names both endpoints, so it is only usable when both
  // arrived. A refusal built while the provider's own base URL could not be
  // parsed carries an empty one, and rendering that would leave a sentence with
  // a blank in it instead of the generic message and the server's own line.
  it("falls back to the generic refusal when an endpoint is missing from the payload", async () => {
    vi.spyOn(api, "createProvider").mockRejectedValue(
      new ApiError(
        400,
        "credential is bound to https://api.openai.com:443, this provider's base URL is ",
        "credential_base_url_mismatch",
        "",
        { code: "credential_base_url_mismatch", credential_base_url: "https://api.openai.com:443", provider_base_url: "" },
      ),
    );
    Element.prototype.scrollIntoView = function scrollIntoView() {};
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("服务商名称"), { target: { value: "OpenAI" } });
    fireEvent.click(screen.getByRole("button", { name: "创建并应用" }));

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("请求内容无效，请检查后重试。");
    expect(alert).not.toHaveTextContent("这份凭据加密时绑定的是");
    // The server's own sentence stays visible, because nothing localized replaced it.
    expect(alert).toHaveTextContent("credential is bound to https://api.openai.com:443");
  });

  // Testing an Anthropic Messages provider issues a real inference call, while
  // the other two Mantle implementations read model metadata. An operator
  // cannot tell those apart from the button, so the form says so.
  it("warns that connection tests are billable only on the Messages implementation", async () => {
    const mantleCredential: Credential = {
      id: "credential_mantle",
      name: "Mantle",
      type: "bedrock",
      access_surface: "bedrock-mantle",
      offering_id: "aws.bedrock-mantle",
      region_id: "",
      scheme: "aws.bedrock.api-key",
      bound_base_url: "https://bedrock-mantle.us-east-1.api.aws:443",
      secret_configured: true,
      key_version: 1,
      revision: 1,
    };
    vi.mocked(api.credentials).mockResolvedValue({ items: [mantleCredential], next_cursor: "" });
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });
    const implementation = await screen.findByRole("combobox", { name: /^API 接口/ });

    fireEvent.change(implementation, { target: { value: "bedrock.mantle.anthropic.messages.v1" } });
    expect(screen.getByText("该实现的连接测试会产生费用")).toBeVisible();

    fireEvent.change(implementation, { target: { value: "bedrock.mantle.openai.chat.v1" } });
    expect(screen.queryByText("该实现的连接测试会产生费用")).not.toBeInTheDocument();
  });

  // Converse text stays operator-declared. If the fixed list grew to cover it,
  // the check above would still pass while silently removing a real choice.
  // Bedrock leads with Mantle Chat now, whose capability set is fixed by the
  // build, so choosing the type lands on the fixed-protocol notice rather than
  // on a grid of checkboxes. The Runtime profiles that were selectable are not
  // offered at all, which this pins from the operator's side.
  it("offers Bedrock only through its Mantle implementations", async () => {
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 服务商" }));
    fireEvent.change(screen.getByLabelText("类型"), { target: { value: "bedrock" } });

    const implementations = await screen.findByRole("combobox", { name: /^API 接口/ });
    const offered = within(implementations).getAllByRole("option").map((option) => option.getAttribute("value"));
    expect(offered).toEqual([
      "bedrock.mantle.chat.v1",
      "bedrock.mantle.openai.chat.v1",
      "bedrock.mantle.responses.v1",
      "bedrock.mantle.openai.responses.v1",
      "bedrock.mantle.anthropic.messages.v1",
    ]);
    expect(screen.getByRole("heading", { name: "开放能力" })).toBeVisible();
    expect(screen.queryByRole("checkbox", { name: "对话" })).not.toBeInTheDocument();
  });
});

function expandDisclosure(title: string) {
  const disclosure = screen.getByText(title, { selector: ".disclosure-title" }).closest("details")!;
  if (!disclosure.open) fireEvent.click(disclosure.querySelector("summary")!);
}

function renderPage() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(
    <QueryClientProvider client={client}>
      <NotificationProvider>
        <ProvidersPage />
      </NotificationProvider>
    </QueryClientProvider>,
  );
}
