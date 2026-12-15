import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, api } from "../api";
import type { Deployment, Project, Provider, Route } from "../types";
import { RoutesPage } from "./RoutesPage";

describe("RoutesPage", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    // The alias test navigates; without this every later test in the file runs
    // against whatever URL it left behind.
    window.history.replaceState({}, "", "/admin/routes");
  });

  it("shows a route test result inside the route that was tested", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({
      items: [{ id: "deployment_gpt", name: "GPT", provider_id: "provider_openai", provider_model: "gpt-5.1" } as Deployment],
      next_cursor: "",
    });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [{ id: "provider_openai", name: "OpenAI" } as Provider], next_cursor: "" });
    vi.spyOn(api, "testRoute").mockResolvedValue({
      status: "healthy", latency_ms: 42, tested_at: "2026-08-02T12:00:00Z", revision: 2,
    });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr");
    expect(row).not.toBeNull();
    fireEvent.click(within(row!).getByRole("button", { name: "测试" }));

    await waitFor(() => expect(within(row!).getByRole("status")).toHaveTextContent("通过 · 42ms"));
    expect(screen.queryByText("通过 · 42ms")?.closest(".notice")).toBeNull();
  });

  // The status column read `enabled`, which is what the operator asked for
  // rather than what the gateway is doing. A route the registry refused was
  // shown as Enabled while it served nothing.
  it("shows a withheld route as withheld rather than enabled, and says why", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
      withheld: { kind: "reference", reason: "deployment_unavailable" },
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr")!;
    expect(within(row).getByText("已扣留")).toBeVisible();
    expect(within(row).getByText("该路由指向的模型部署已停用或已删除。")).toBeVisible();
    expect(within(row).queryByText("已启用")).not.toBeInTheDocument();
  });

  // A reason class this console has no copy for must still say the route is not
  // routing; falling back to the raw class would be better than the old lie, and
  // saying nothing would put the lie back.
  it("still marks a route withheld for a reason it cannot name", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
      withheld: { kind: "reference", reason: "something_this_build_predates" },
    } as unknown as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr")!;
    expect(within(row).getByText("已扣留")).toBeVisible();
    expect(within(row).getByText(/原因未知/)).toBeVisible();
  });

  // The list is stored sorted by route ID, so two routes on one alias landed
  // wherever their random IDs put them — with an unrelated alias in between and
  // nothing saying the two rows were one failover chain.
  it("groups the rows by alias and orders them the way the engine tries them", async () => {
    const routes = [
      { id: "rte_aaa", public_model: "chat", deployment_id: "deployment_gpt", priority: 20, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_bbb", public_model: "zeta", deployment_id: "deployment_gpt", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_ccc", public_model: "chat", deployment_id: "deployment_azure", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[];
    vi.spyOn(api, "routes").mockResolvedValue({ items: routes, next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "m", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "m", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    await screen.findByText("rte_aaa");
    // Alias order, and within the alias the engine's own order: priority
    // ascending, so the store's route-ID order (aaa, bbb, ccc) is not it.
    const ids = Array.from(document.querySelectorAll("tr[id^='route-']"), (row) => row.id);
    expect(ids).toEqual(["route-rte_ccc", "route-rte_aaa", "route-rte_bbb"]);
    // And the two chat rows are under one heading, with zeta's own heading after.
    const headings = Array.from(document.querySelectorAll(".route-group-heading strong"), (cell) => cell.textContent);
    expect(headings).toEqual(["chat", "zeta"]);
    // Two targets is structure no row states, so the band says it. The alias
    // with one working target says nothing at all: silence is the healthy
    // state, and the row under it already names the target.
    expect(screen.getByText("2 个目标 · 顺序回退")).toBeVisible();
    // The single-target alias says nothing at all — asserted on the band's own
    // element, because `queryByText` of a word that is no longer anywhere is
    // satisfied by any copy, including the one this replaced.
    const zeta = Array.from(document.querySelectorAll(".route-group-heading"))
      .find((row) => row.querySelector(".route-group-alias")?.textContent === "zeta")!;
    expect(zeta.querySelector(".route-alias-state")).toBeNull();
    // The band spans the table. It is a div inside the cell because a th laid
    // out as flex stops being a table cell, and the browser then ignores its
    // colSpan and squeezes the heading into the first column.
    const heading = document.querySelector(".route-group-heading th") as HTMLTableCellElement;
    expect(heading.colSpan).toBe(4);
    expect(heading.classList.contains("route-group-band")).toBe(false);
    expect(heading.querySelector(":scope > .route-group-band")).not.toBeNull();
  });

  // Priority decides which target is tried first, and nothing on the page said
  // which one that was — an operator who typed 8 instead of 20 silently made
  // the new route primary.
  it("marks the primary target under ordered failover and not under round robin", async () => {
    const ordered = [
      { id: "rte_first", public_model: "chat", deployment_id: "deployment_gpt", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_second", public_model: "chat", deployment_id: "deployment_azure", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[];
    vi.spyOn(api, "routes").mockResolvedValue({ items: ordered, next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "m", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "m", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    const page = renderPage();

    await screen.findByText("rte_first");
    expect(within(document.getElementById("route-rte_first")!).getByText("主")).toBeVisible();
    expect(within(document.getElementById("route-rte_second")!).queryByText("主")).toBeNull();

    // Round robin rotates the starting point every request, so no row is the
    // one tried first and saying otherwise would name a precedence that is not
    // there.
    page.unmount();
    vi.mocked(api.routes).mockResolvedValue({
      items: ordered.map((route) => ({ ...route, strategy: "round_robin" })) as Route[], next_cursor: "",
    });
    renderPage();

    await screen.findByText("rte_first");
    expect(screen.queryByText("主")).toBeNull();
  });

  // The alias is the only string on this page that leaves the console and
  // lands in someone's code, and the page used to neither say so nor hand it
  // over — while "which projects may send it" was visible only as a refusal
  // when deleting the last route.
  it("hands over the alias and says which projects may send it", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_first", public_model: "chat", deployment_id: "deployment_gpt", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [{ id: "p", name: "OpenAI" } as Provider], next_cursor: "" });
    vi.spyOn(api, "projects").mockResolvedValue({ items: [
      { id: "prj_a", name: "A", enabled: true, allowed_models: ["chat"] },
      { id: "prj_b", name: "B", enabled: true, allowed_models: ["other"] },
      // Disabled projects authorize nothing today, so counting them would
      // report an alias as reachable when it is not.
      { id: "prj_c", name: "C", enabled: false, allowed_models: ["chat"] },
    ] as Project[], next_cursor: "" });
    const copy = vi.fn().mockResolvedValue(undefined);
    Object.assign(navigator, { clipboard: { writeText: copy } });
    renderPage();

    expect(await screen.findByText("应用在 model 字段里写它")).toBeVisible();
    expect(await screen.findByText("1 个项目已授权")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "复制别名“chat”" }));
    await waitFor(() => expect(copy).toHaveBeenCalledWith("chat"));

    // Publishing an alias is finished when a request has gone through it, so
    // the way there is a control, not a sentence at the end of a grey run.
    // A link, so it also survives a middle click and names its destination.
    const debug = screen.getByRole("link", { name: "去调试" });
    expect(debug).toHaveAttribute("href", "/admin/developer?model=chat");
    fireEvent.click(debug);
    expect(window.location.pathname).toBe("/admin/developer");
    expect(new URLSearchParams(window.location.search).get("model")).toBe("chat");
  });

  // The engine reads only the highest-priority target's strategy. The others
  // are stored, editable, and have no effect — which the page has to say, or
  // an operator changes one and waits for a behaviour that never arrives.
  it("warns when the effective candidates disagree on strategy", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_first", public_model: "chat", deployment_id: "deployment_gpt", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_second", public_model: "chat", deployment_id: "deployment_azure", priority: 10, strategy: "round_robin", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "m", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "m", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    expect(await screen.findByText("策略不一致")).toBeVisible();
    // The heading states the one in force, which is the first target's.
    expect(screen.getByText("2 个目标 · 顺序回退")).toBeVisible();
  });

  it("warns when fallback crosses direct and proxied Provider trust boundaries", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_proxy", public_model: "chat", deployment_id: "deployment_proxy", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_direct", public_model: "chat", deployment_id: "deployment_direct", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_proxy", name: "Proxied", provider_id: "provider_proxy", provider_model: "m", enabled: true },
      { id: "deployment_direct", name: "Direct", provider_id: "provider_direct", provider_model: "m", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [
      { id: "provider_proxy", name: "Proxy Provider", egress_proxy_id: "corp-egress" },
      { id: "provider_direct", name: "Direct Provider" },
    ] as Provider[], next_cursor: "" });
    renderPage();

    const warning = await screen.findByText("混合出站信任边界");
	expect(warning).toHaveAttribute("title", expect.stringContaining("不同出站信任边界"));
  });

	it("warns when fallback crosses two distinct outbound proxies", async () => {
		vi.spyOn(api, "routes").mockResolvedValue({ items: [
			{ id: "rte_a", public_model: "chat", deployment_id: "deployment_a", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
			{ id: "rte_b", public_model: "chat", deployment_id: "deployment_b", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
		] as Route[], next_cursor: "" });
		vi.spyOn(api, "deployments").mockResolvedValue({ items: [
			{ id: "deployment_a", name: "A", provider_id: "provider_a", provider_model: "m", enabled: true },
			{ id: "deployment_b", name: "B", provider_id: "provider_b", provider_model: "m", enabled: true },
		] as Deployment[], next_cursor: "" });
		vi.spyOn(api, "providers").mockResolvedValue({ items: [
			{ id: "provider_a", name: "Provider A", egress_proxy_id: "proxy-a" },
			{ id: "provider_b", name: "Provider B", egress_proxy_id: "proxy-b" },
		] as Provider[], next_cursor: "" });
		renderPage();

		expect(await screen.findByText("混合出站信任边界")).toBeVisible();
	});

  // The group summary derives from the deployments read, so a failed one must
  // not be reported as "no usable target" — the same rule the project form got.
  it("does not report a failed deployments read as a group with no target", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockRejectedValue(new ApiError(500, "request failed (500)", "", ""));
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    expect(await screen.findByText("无法确认这个别名现在是否可用")).toBeVisible();
    expect(screen.queryByText("不可用 · 应用请求这个名字会被拒绝")).toBeNull();
  });

  // Four columns carried one fact between them, and three repeated what the
  // fourth implied — the deployment name is usually the model, and the model
  // came from the deployment. They are one cell now.
  it("states a target once, and repeats the strategy only where it differs", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_first", public_model: "chat", deployment_id: "deployment_gpt", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_odd", public_model: "chat", deployment_id: "deployment_azure", priority: 10, strategy: "round_robin", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT 生产", provider_id: "provider_openai", provider_model: "gpt-5.1", enabled: true },
      { id: "deployment_azure", name: "Azure 备用", provider_id: "provider_azure", provider_model: "gpt-5.1", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [
      { id: "provider_openai", name: "OpenAI" }, { id: "provider_azure", name: "Azure" },
    ] as Provider[], next_cursor: "" });
    renderPage();

    await screen.findByText("rte_first");
    const first = document.getElementById("route-rte_first")!;
    // Where it goes, then which records say so.
    expect(within(first).getByText("OpenAI · gpt-5.1")).toBeVisible();
    expect(within(first).getByText(/GPT 生产/)).toBeVisible();
    // The heading already states the strategy in force, so the row that agrees
    // with it says nothing.
    expect(within(first).queryByText("顺序回退")).toBeNull();

    // The one that disagrees does, because editing it changes nothing.
    expect(within(document.getElementById("route-rte_odd")!).getByText("轮询")).toBeVisible();
  });

  // The alias is the grouping key, and a bare text box made "join chat" and
  // "create a new alias" look like the same act. A typo produced a second alias
  // with one target, no error, and no way for the project that authorized the
  // first one to reach it.
  it("offers the existing aliases to join, and still accepts a new name", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_a", public_model: "chat", deployment_id: "deployment_gpt", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_b", public_model: "zeta", deployment_id: "deployment_gpt", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 新建模型路由" }));

    // The console's own combobox, not a native datalist — the browser draws
    // that popup itself and no stylesheet can reach it.
    const alias = screen.getByRole("combobox", { name: "公共模型别名" });
    fireEvent.focus(alias);
    // Scoped to the popup: the deployment and strategy selects carry option
    // elements of their own.
    expect(Array.from(
      within(screen.getByRole("listbox")).getAllByRole("option"),
      (option) => option.textContent,
    )).toEqual(["chat1 个已启用目标", "zeta1 个已启用目标"]);

    // The list is a suggestion, not a constraint: the first route on a new
    // alias has nothing to pick from.
    fireEvent.change(alias, { target: { value: "brand-new" } });
    expect(screen.queryByText(/加入别名/)).toBeNull();
    expect(screen.getByText(/没有匹配的已有别名/)).toBeVisible();
  });

  // Typing an existing alias joins its group, and the priority typed above only
  // means something against the ones already there.
  it("shows what an existing alias already holds, in the engine's order", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_slow", public_model: "chat", deployment_id: "deployment_azure", priority: 20, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
      { id: "rte_fast", public_model: "chat", deployment_id: "deployment_gpt", priority: 8, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
      { id: "deployment_claude", name: "Claude", provider_id: "p", provider_model: "sonnet", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 新建模型路由" }));
    fireEvent.change(screen.getByRole("combobox", { name: "公共模型别名" }), { target: { value: "chat" } });

    expect(await screen.findByText(/加入别名“chat”，它已有 2 个目标/)).toBeVisible();
    const priorities = Array.from(document.querySelectorAll(".route-join-priority"), (cell) => cell.textContent);
    expect(priorities).toEqual(["8", "20"]);
  });

  // Both of these are refusals the Admin API already makes. Saying so in the
  // form turns a 400 after the fact into something visible before the save.
  it("says before the save that a duplicate deployment will be refused", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_a", public_model: "chat", deployment_id: "deployment_gpt", priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 新建模型路由" }));
    fireEvent.change(screen.getByRole("combobox", { name: "公共模型别名" }), { target: { value: "chat" } });

    // The deployment select defaults to the first enabled one, which is the one
    // the existing route already uses.
    expect(await screen.findByText(/此部署已是该别名的目标/)).toBeVisible();

    fireEvent.change(screen.getByLabelText(/模型部署/), { target: { value: "deployment_azure" } });
    expect(screen.queryByText(/此部署已是该别名的目标/)).toBeNull();
  });

  it("says before the save that a mixed strategy will be refused", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [
      { id: "rte_a", public_model: "chat", deployment_id: "deployment_gpt", priority: 10, strategy: "round_robin", enabled: true, revision: 1, created_at: "", updated_at: "" },
    ] as Route[], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [
      { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
      { id: "deployment_azure", name: "Azure", provider_id: "p", provider_model: "gpt-5.1", enabled: true },
    ] as Deployment[], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "＋ 新建模型路由" }));
    fireEvent.change(screen.getByRole("combobox", { name: "公共模型别名" }), { target: { value: "chat" } });
    fireEvent.change(screen.getByLabelText(/模型部署/), { target: { value: "deployment_azure" } });

    // The form defaults to ordered, and the alias is on round robin.
    expect(await screen.findByText(/当前选择与已有目标不一致/)).toBeVisible();
  });

  // The confirmation counted enabled rows, and a withheld row is enabled and
  // serving nothing. It therefore told the operator another route would keep
  // answering while this same page showed that route as withheld, and the alias
  // went dark on the next request.
  it("does not count a withheld sibling as one that keeps serving", async () => {
    const serving = {
      id: "route_serving", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
    } as Route;
    const withheld = {
      id: "route_withheld", public_model: "chat", deployment_id: "deployment_azure",
      priority: 20, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
      withheld: { kind: "capability_drift", reason: "profile_narrowed" },
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [serving, withheld], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    await screen.findAllByText("chat");
    const row = document.getElementById("route-route_serving")!;
    fireEvent.click(within(row).getByRole("button", { name: "禁用" }));

    expect(await screen.findByText(
      "确认禁用模型路由“chat”？这是该别名最后一条已启用路由，应用请求“chat”会被拒绝。",
    )).toBeVisible();
  });

  // And the arithmetic still has to be right from the withheld row's own side:
  // disabling a route that was never serving does not take the alias down when
  // a healthy sibling is still answering.
  it("does not claim the alias goes dark when the withheld route is the one being disabled", async () => {
    const serving = {
      id: "route_serving", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
    } as Route;
    const withheld = {
      id: "route_withheld", public_model: "chat", deployment_id: "deployment_azure",
      priority: 20, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
      withheld: { kind: "reference", reason: "binding_unavailable" },
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [serving, withheld], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    await screen.findAllByText("chat");
    const row = document.getElementById("route-route_withheld")!;
    fireEvent.click(within(row).getByRole("button", { name: "禁用" }));

    expect(await screen.findByText(
      "确认禁用模型路由“chat”？该别名还有 1 条路由继续承接请求。",
    )).toBeVisible();
  });

  it("restores a persisted route test result after loading the list", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 2,
      last_test_status: "healthy", last_test_revision: 2, last_test_latency_millis: 37,
      last_tested_at: "2026-08-02T12:00:00Z", created_at: "", updated_at: "",
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    const result = await screen.findByText("通过 · 37ms");
    const row = result.closest("tr")!;
    const cells = within(row).getAllByRole("cell");
    expect(cells[2]).toContainElement(result);
    expect(within(cells[3]).getByRole("button", { name: "测试" })).toHaveAccessibleDescription("通过 · 37ms");
  });

  // Whether the alias answers requests is the state the save commits, so it
  // belongs in the bar that commits it, saying what it will do. A stylesheet
  // regression that breaks this structure is invisible to a typecheck.
  // A failed route test showed a red word and dropped the class and upstream
  // reply the response carried, leaving the operator with nothing to act on.
  it("says why a route test failed", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "testRoute").mockRejectedValue(new ApiError(502, "request failed (502)", "", "", {
      status: "unhealthy", error_class: "rate_limit", provider_status: 429,
      provider_code: "rate_limit_exceeded", error_detail: "provider error (429): too many requests",
    }));
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr")!;
    fireEvent.click(within(row).getByRole("button", { name: "测试" }));

    const reason = await within(row).findByText(/上游限流/);
    expect(reason).toHaveTextContent("HTTP 429");
    expect(reason).toHaveTextContent("too many requests");
  });

  it("explains a route failure the record remembers, without a test in this session", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 2,
      last_test_status: "unhealthy", last_test_revision: 2, last_test_error_class: "timeout",
      created_at: "", updated_at: "",
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    expect(await screen.findByText(/等待上游响应超时/)).toBeVisible();
  });

  it("states the routing state in the save bar rather than as a bare checkbox", async () => {
    const route = {
      id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
      priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
    } as Route;
    vi.spyOn(api, "routes").mockResolvedValue({ items: [route], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({
      items: [{ id: "deployment_gpt", name: "GPT", provider_id: "provider_openai", provider_model: "gpt-5.1", enabled: true } as Deployment],
      next_cursor: "",
    });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [{ id: "provider_openai", name: "OpenAI", enabled: true } as Provider], next_cursor: "" });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr");
    fireEvent.click(within(row!).getByRole("button", { name: "编辑" }));

    const toggle = await screen.findByLabelText("启用模型路由");
    const bar = toggle.closest(".sticky-form-actions");
    expect(bar).not.toBeNull();
    expect(bar).toContainElement(screen.getByRole("button", { name: "保存并应用" }));
    expect(bar).toContainElement(screen.getByRole("button", { name: "取消" }));
    expect(within(bar as HTMLElement).getByText("启用模型路由")).toBeVisible();
    expect(within(bar as HTMLElement).queryByText("应用可以用“chat”请求这个部署")).not.toBeInTheDocument();
    expect(toggle).toBeChecked();
    fireEvent.click(toggle);
    expect(within(bar as HTMLElement).getByText("此路由不再参与新请求；别名没有其他可用目标时，调用将被拒绝。")).toBeVisible();

    // Turning it back on removes the exceptional consequence.
    fireEvent.click(toggle);
    expect(toggle).toBeChecked();
    expect(within(bar as HTMLElement).queryByText("此路由不再参与新请求；别名没有其他可用目标时，调用将被拒绝。")).not.toBeInTheDocument();
  });

  // The route update is a full replacement. A toggle that sent only `enabled`
  // would blank the deployment the alias routes to, which the row cannot show.
  it("switches a route off from the list without dropping the rest of the route", async () => {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [enabledRoute()], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    const update = vi.spyOn(api, "updateRoute").mockResolvedValue({ data: enabledRoute(), etag: "\"2\"" });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr");
    expect(within(row!).getByText("已启用")).toHaveClass("resource-state", "enabled");
    fireEvent.click(within(row!).getByRole("button", { name: "禁用" }));

    // The last enabled route for an alias is the one whose removal stops the
    // alias answering, so the dialog has to say that rather than "are you sure".
    const consequence = await screen.findByText("确认禁用模型路由“chat”？这是该别名最后一条已启用路由，应用请求“chat”会被拒绝。");
    expect(consequence).toBeVisible();
    fireEvent.click(within(consequence.closest(".confirmation-dialog")!).getByRole("button", { name: "禁用" }));

    await waitFor(() => expect(update).toHaveBeenCalledWith(
      "route_chat",
      { public_model: "chat", deployment_id: "deployment_gpt", priority: 10, strategy: "ordered", enabled: false },
      1,
    ));
  });

  // Disabling one of several routes on an alias is a capacity change, not an
  // outage, and the dialog has to distinguish the two.
  it("counts the routes still serving the alias before switching one off", async () => {
    const sibling = { ...enabledRoute(), id: "route_chat_backup", deployment_id: "deployment_claude", priority: 20 };
    vi.spyOn(api, "routes").mockResolvedValue({ items: [enabledRoute(), sibling], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: [], next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: [], next_cursor: "" });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr");
    fireEvent.click(within(row!).getByRole("button", { name: "禁用" }));

    expect(await screen.findByText("确认禁用模型路由“chat”？该别名还有 1 条路由继续承接请求。")).toBeVisible();
  });

  function mockDisabledRoute(deployments: Deployment[], providers = [activeProvider]) {
    vi.spyOn(api, "routes").mockResolvedValue({ items: [{ ...enabledRoute(), enabled: false }], next_cursor: "" });
    vi.spyOn(api, "deployments").mockResolvedValue({ items: deployments, next_cursor: "" });
    vi.spyOn(api, "providers").mockResolvedValue({ items: providers, next_cursor: "" });
  }
  const activeProvider = { id: "p", name: "OpenAI", enabled: true } as Provider;
  const activeTarget = { id: "deployment_gpt", name: "GPT", provider_id: "p", provider_model: "gpt-5.1", enabled: true } as Deployment;
  const otherTarget = { ...activeTarget, id: "other", name: "Backup" };

  it("guides the blocked row and editor to the exact deployment even when the alias still serves", async () => {
    mockDisabledRoute([{ ...activeTarget, enabled: false }, otherTarget]);
    vi.mocked(api.routes).mockResolvedValue({ items: [
      { ...enabledRoute(), enabled: false },
      { ...enabledRoute(), id: "sibling", deployment_id: "other" },
    ], next_cursor: "" });
    const update = vi.spyOn(api, "updateRoute");
    renderPage();
    const row = within((await screen.findByText("route_chat")).closest("tr")!);
    const enable = row.getByRole("button", { name: "启用" });
    expect(enable).toBeDisabled();
    expect(enable).toHaveAccessibleDescription(/模型部署未启用.*价格.*测试/);
    expect(row.getByRole("link", { name: /前往模型部署/ })).toHaveAttribute("href", "/admin/deployments?q=deployment_gpt");
    fireEvent.click(enable);
    expect(update).not.toHaveBeenCalled();
    fireEvent.click(row.getByRole("button", { name: "编辑" }));
    const dialog = within(screen.getByRole("dialog"));
    const toggle = dialog.getByLabelText("启用模型路由");
    expect(toggle).toBeDisabled();
    expect(dialog.getByRole("link", { name: /前往模型部署/ })).toHaveAttribute("href", "/admin/deployments?q=deployment_gpt");
    expect(dialog.getByRole("button", { name: "保存并应用" })).toBeEnabled();
    fireEvent.change(dialog.getByLabelText("模型部署"), { target: { value: "other" } });
    expect(toggle).toBeEnabled();
    expect(dialog.queryByText(/模型部署未启用/)).toBeNull();
    fireEvent.click(toggle);
    fireEvent.change(dialog.getByLabelText("模型部署"), { target: { value: activeTarget.id } });
    expect(dialog.getByRole("button", { name: "保存并应用" })).toBeDisabled();
    fireEvent.submit(toggle.closest("form")!);
    expect(update).not.toHaveBeenCalled();
    fireEvent.click(toggle);
    expect(dialog.getByRole("button", { name: "保存并应用" })).toBeEnabled();
  });

  it("points to the disabled provider instead of a deployment test", async () => {
    mockDisabledRoute([activeTarget], [{ ...activeProvider, enabled: false }]);
    renderPage();
    const row = within((await screen.findByText("route_chat")).closest("tr")!);
    expect(row.getByRole("button", { name: "启用" })).toBeDisabled();
    expect(row.getByText(/服务商连接已停用/)).toBeVisible();
    expect(row.getByRole("link", { name: /前往服务商配置/ })).toHaveAttribute("href", "/admin/providers#provider-p");
  });

  it("distinguishes a failed provider lookup from a deleted provider", async () => {
    mockDisabledRoute([activeTarget]);
    vi.mocked(api.providers).mockRejectedValue(new ApiError(503, "metadata unavailable"));
    renderPage();
    const row = within((await screen.findByText("route_chat")).closest("tr")!);
    expect(row.getByText(/无法确认部署或服务商状态/)).toBeVisible();
    expect(row.queryByText(/已删除/)).toBeNull();
    expect(row.getByRole("button", { name: "启用" })).toBeDisabled();
  });

  it("requires a different target when the provider is gone", async () => {
    mockDisabledRoute([activeTarget], []);
    renderPage();
    const row = within((await screen.findByText("route_chat")).closest("tr")!);
    expect(row.getByText(/原服务商连接已删除/)).toBeVisible();
    fireEvent.click(row.getByRole("button", { name: "编辑" }));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByLabelText("启用模型路由")).toBeDisabled();
    expect(dialog.getByRole("button", { name: "保存并应用" })).toBeDisabled();
  });

  it("requires an explicit replacement when the original deployment is missing", async () => {
    mockDisabledRoute([otherTarget]);
    renderPage();
    const row = within((await screen.findByText("route_chat")).closest("tr")!);
    expect(row.getByText(/原模型部署已删除/)).toBeVisible();
    fireEvent.click(row.getByRole("button", { name: "编辑" }));
    const dialog = within(screen.getByRole("dialog"));
    const select = dialog.getByLabelText("模型部署");
    expect(select).toHaveValue(activeTarget.id);
    const save = dialog.getByRole("button", { name: "保存并应用" });
    expect(save).toBeDisabled();
    fireEvent.change(select, { target: { value: "other" } });
    expect(save).toBeEnabled();
    expect(dialog.getByLabelText("启用模型路由")).toBeEnabled();
  });

  it("refreshes stale dependencies after the API rejects activation and translates the reason", async () => {
    mockDisabledRoute([activeTarget]);
    vi.spyOn(api, "updateRoute").mockRejectedValue(new ApiError(400, "deployment is disabled", "route_deployment_disabled"));
    renderPage();
    const row = within((await screen.findByText("route_chat")).closest("tr")!);
    vi.mocked(api.deployments).mockResolvedValue({ items: [{ ...activeTarget, enabled: false }], next_cursor: "" });
    fireEvent.click(row.getByRole("button", { name: "启用" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/模型部署未启用/);
    expect(screen.queryByText("deployment is disabled")).toBeNull();
    expect(await row.findByRole("link", { name: /前往模型部署/ })).toBeVisible();
    expect(row.getByRole("button", { name: "启用" })).toBeDisabled();
  });

  it("offers a disabled route the way back on", async () => {
    mockDisabledRoute([activeTarget]);
    const update = vi.spyOn(api, "updateRoute").mockResolvedValue({ data: enabledRoute(), etag: "\"2\"" });
    renderPage();

    const row = (await screen.findByText("route_chat")).closest("tr");
    expect(within(row!).getByText("已禁用")).toHaveClass("resource-state");
    expect(within(row!).getByText("已禁用")).not.toHaveClass("enabled");
    fireEvent.click(within(row!).getByRole("button", { name: "启用" }));

    await waitFor(() => expect(update).toHaveBeenCalledWith(
      "route_chat",
      expect.objectContaining({ enabled: true, deployment_id: "deployment_gpt" }),
      1,
    ));
  });
});

function enabledRoute(): Route {
  return {
    id: "route_chat", public_model: "chat", deployment_id: "deployment_gpt",
    priority: 10, strategy: "ordered", enabled: true, revision: 1, created_at: "", updated_at: "",
  } as Route;
}

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(<QueryClientProvider client={client}><RoutesPage /></QueryClientProvider>);
}
