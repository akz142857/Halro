import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "../api";
import { csvCell, UsageSummaryPanel } from "./UsageSummaryPanel";
import type { SummaryGroup, SummaryMetrics, UsageSummary } from "../types";

vi.mock("../TrendChart", () => ({ default: () => <div role="img" aria-label="趋势图" /> }));

function metrics(overrides: Partial<SummaryMetrics> = {}): SummaryMetrics {
  return {
    attempts: 0, errors: 0, input_tokens: 0, output_tokens: 0,
    estimated_input_tokens: 0, estimated_output_tokens: 0,
    provider_cached_input_tokens: 0, provider_cache_write_input_tokens: 0, provider_cache_write_long_input_tokens: 0, provider_reasoning_tokens: 0,
    cost_micros_usd: 0, estimated_cost_micros_usd: 0, unknown_attempts: 0, latency_millis: 0,
    attempt_latency_samples: 0, attempt_latency_p95_millis: 0, latency_approximate: true,
    ...overrides,
  };
}

function summary(overrides: Partial<UsageSummary> = {}): UsageSummary {
  return {
    granularity: "day",
    start: "2026-08-01",
    end: "2026-08-31",
    totals: metrics({ requests: 10, request_errors: 1, attempts: 12, cost_micros_usd: 4_500_000 }),
    buckets: [{
      period: "2026-08",
      start: "2026-08-01T00:00:00Z",
      end: "2026-09-01T00:00:00Z",
      ...metrics({ requests: 10, request_errors: 1, attempts: 12, cost_micros_usd: 4_500_000 }),
    }],
    timezone_changes: [],
    watermark_sequence: 42,
    ...overrides,
  };
}

function renderPanel() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={client}><UsageSummaryPanel /></QueryClientProvider>);
}

describe("UsageSummaryPanel", () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("keeps date controls editable on failure and never exports stale groups", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValueOnce(summary()).mockRejectedValueOnce(new Error("offline")).mockResolvedValue(summary());
    renderPanel();
    const button = screen.getByRole("button", { name: "导出 CSV" });
    await waitFor(() => expect(button).toBeEnabled());
    fireEvent.change(screen.getByLabelText("开始日期"), { target: { value: "2026-08-03" } });
    expect(button).toBeDisabled();
    await screen.findByRole("alert");
    expect(screen.getByLabelText("开始日期")).toHaveValue("2026/08/03");
    fireEvent.click(screen.getByRole("button", { name: "重试" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "导出 CSV" })).toBeEnabled());
  });

  it("does not export a previous range while an invalid date is visible", async () => {
    const read = vi.spyOn(api, "usageSummary").mockResolvedValue(summary());
    renderPanel();
    const button = screen.getByRole("button", { name: "导出 CSV" });
    await waitFor(() => expect(button).toBeEnabled());
    const input = screen.getByLabelText("开始日期");
    fireEvent.change(input, { target: { value: "2026/02/29" } });
    fireEvent.blur(input);
    expect(button).toBeDisabled();
    expect(screen.getByRole("alert")).toHaveTextContent("年/月/日");
    expect(read).toHaveBeenCalledTimes(1);
    fireEvent.change(input, { target: { value: "2026/02/28" } });
    await waitFor(() => expect(button).toBeEnabled());
    expect(read).toHaveBeenLastCalledWith(expect.stringContaining("start=2026-02-28"));
  });

  it("exports group names as text with intact CSV boundaries", () => {
    expect(csvCell("普通模型")).toBe("普通模型");
    for (const prefix of ["=", " +", "-", "@", "＝", "＋", "－", "＠"]) {
      expect(csvCell(prefix + "text")).toBe("'" + prefix + "text");
    }
    expect(csvCell('a,"b"')).toBe('"a,""b"""');
    expect(csvCell("a\rb")).toBe('"a\rb"');
    expect(csvCell("a;b")).toBe('"a;b"');
  });

  it("reports the range totals with the cost qualified, not rounded into one number", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({
      totals: metrics({
        requests: 10, request_errors: 1, attempts: 12,
        cost_micros_usd: 4_500_000, estimated_cost_micros_usd: 500_000, unknown_attempts: 2,
      }),
    }));
    renderPanel();

    expect(await screen.findByText(/4\.50/)).toBeVisible();
    expect(screen.getByText("90.0%")).toBeVisible();
    // The estimated share and the unpriced attempts stay visible beside the
    // figure: a cost that hides them reads as exact when it is not.
    expect(screen.getByTitle(/估算/)).toBeVisible();
    expect(screen.getByTitle(/未知/)).toBeVisible();
  });

  // "1 条最终失败" is where an investigation starts, and it was a dead end: the
  // number sat on the card with no way to reach the calls behind it. The link
  // opens the failed-request list, not the attempt list — the two count
  // different things, and a link to the wrong one lands on a page whose row
  // count contradicts the number just clicked.
  it("links the failure count to the failed requests in the same interval", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary());
    renderPanel();

    const link = await screen.findByRole("link", { name: /查看最终失败/ });
    const url = new URL(link.getAttribute("href") ?? "", "https://console.test");
    expect(url.pathname).toBe("/admin/usage");
    expect(url.searchParams.get("tab")).toBe("failures");
    // Not the attempt list's status filter: that view answers a different
    // question and would not agree with the count.
    expect(url.searchParams.get("status")).toBeNull();
    expect(url.searchParams.get("start")).toBe("2026-08-01T00:00:00Z");
    expect(url.searchParams.get("end")).toBe("2026-09-01T00:00:00Z");
  });

  // A range the ledger has nothing for has no interval to carry, and a link
  // without one would open the whole history under a heading naming one month.
  it("offers no failure link when the range has no buckets", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({ buckets: [] }));
    renderPanel();

    await screen.findByText("该区间没有调用");
    expect(screen.queryByRole("link", { name: /查看最终失败/ })).not.toBeInTheDocument();
  });

  // A drill-down has to carry the interval the row covered. A date label cannot
  // be turned back into one, so the link uses the instants the server stamped.
  it("links a group to the attempts it covers, with absolute boundaries", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({
      group_by: "project",
      groups: [{ key: "prj_a", ...metrics({ requests: 10, attempts: 12, cost_micros_usd: 4_500_000 }) } as SummaryGroup],
      resource_labels: { prj_a: "结算服务" },
    }));
    renderPanel();

    const link = await screen.findByRole("link", { name: /查看明细/ });
    const href = new URL(link.getAttribute("href") ?? "", "http://localhost");
    expect(href.pathname).toBe("/admin/usage");
    expect(href.searchParams.get("tab")).toBe("attempts");
    expect(href.searchParams.get("project_id")).toBe("prj_a");
    expect(href.searchParams.get("start")).toBe("2026-08-01T00:00:00Z");
    expect(href.searchParams.get("end")).toBe("2026-09-01T00:00:00Z");
  });

  // The folded row is many keys at once, so there is nothing single to filter
  // by. Offering the link would send the operator to a different question.
  it("does not offer a drill-down for the folded tail", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({
      group_by: "provider",
      groups: [
        { key: "prov_a", ...metrics({ attempts: 9, cost_micros_usd: 3_000_000 }) } as SummaryGroup,
        { key: "__other__", ...metrics({ attempts: 3, cost_micros_usd: 1_500_000 }) } as SummaryGroup,
      ],
      groups_truncated: true,
      groups_other_count: 4,
    }));
    renderPanel();

    const table = within(await screen.findByRole("table"));
    expect(table.getByText("其余合计")).toBeVisible();
    expect(table.getAllByRole("link")).toHaveLength(1);
    expect(screen.getByText("另有 4 项已合并")).toBeVisible();
  });

  // A provider row has no request identity to report, so the column it shows is
  // the attempt rate. Labelling attempts as requests would overstate what the
  // number means.
  it("names the attempt rate on a dimension with no request identity", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({
      group_by: "provider",
      groups: [{ key: "prov_a", ...metrics({ attempts: 10, errors: 2, cost_micros_usd: 1_000_000 }) } as SummaryGroup],
    }));
    renderPanel();

    const table = within(await screen.findByRole("table"));
    expect(table.getByRole("columnheader", { name: "尝试成功率" })).toBeVisible();
    expect(table.getByText("80.0%")).toBeVisible();
  });

  // A row's token figure is the accounting total minus the part that came from
  // a conservative upper bound, and a row that did not say so read as the whole
  // total — which is how a row sits visibly below a provider's own figure with
  // nothing on screen explaining the difference. Reconciling against an upstream
  // console is exactly what this table is for.
  it("says how many of a row's tokens were estimated rather than reported", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({
      group_by: "provider_model",
      groups: [
        {
          key: "openai.gpt-5.6-sol",
          ...metrics({
            attempts: 2418, errors: 19,
            input_tokens: 3_500_000, output_tokens: 343_000,
            estimated_input_tokens: 640_000, estimated_output_tokens: 20_000,
            cost_micros_usd: 35_180_000,
          }),
        } as SummaryGroup,
        {
          key: "openai.gpt-5.6-luna",
          ...metrics({ attempts: 13_000, input_tokens: 18_700_000, output_tokens: 1_200_000 }),
        } as SummaryGroup,
      ],
    }));
    renderPanel();

    const table = within(await screen.findByRole("table"));
    const estimatedRow = table.getByRole("row", { name: /gpt-5\.6-sol/ });
    // 3,843,000 accounted minus 660,000 estimated. Both forms are allowed
    // because the figure is locale-compacted and the suite's locale is not the
    // subject here.
    expect(within(estimatedRow).getByText(/318\.3万|3\.18M/)).toBeVisible();
    expect(within(estimatedRow).getByText(/66万|660(\.0)?K/)).toBeVisible();
    // A row with nothing estimated says nothing, rather than carrying a zero
    // that reads as a qualification.
    const reportedRow = table.getByRole("row", { name: /gpt-5\.6-luna/ });
    expect(within(reportedRow).queryByText(/保守估算/)).toBeNull();
  });

  // Two generations of the accounting timezone give the same date label two
  // different intervals. Summing them without saying so produces a month
  // nobody can reconcile against the ledger.
  it("says when the range straddles an accounting timezone change", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({
      timezone_changes: [{ period_id: "2026-08-15", from_version: 1, to_version: 2 }],
    }));
    renderPanel();

    expect(await screen.findByText(/2026-08-15/)).toBeVisible();
  });

  // The granularity shows and hides nothing — it changes what the panel asks
  // the server for. Marked up as tabs it put a second tab strip on a page that
  // already has real ones, and promised panels that do not exist.
  it("offers the granularity as one labelled group of choices, not a second tab strip", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary());
    renderPanel();

    const group = await screen.findByRole("radiogroup", { name: "粒度" });
    const choices = within(group).getAllByRole("radio");
    expect(choices).toHaveLength(3);
    expect(within(group).getByRole("radio", { name: "按天" })).toBeChecked();
    expect(screen.queryByRole("tablist", { name: "粒度" })).toBeNull();
  });

  it("re-asks the server when the granularity changes", async () => {
    const request = vi.spyOn(api, "usageSummary").mockResolvedValue(summary());
    renderPanel();

    fireEvent.click(await screen.findByRole("radio", { name: "按月" }));
    await waitFor(() => expect(request).toHaveBeenCalledTimes(2));
    const query = new URLSearchParams((request.mock.calls[1][0] ?? "").slice(1));
    expect(query.get("granularity")).toBe("month");
  });

  // The tail is folded on the server, so the ranking has to be decided there
  // too. A page selected by cost and re-sorted in the browser would head a list
  // whose true leader is sitting inside __other__.
  it("sends the ranking to the server and reflects the one it answered with", async () => {
    const request = vi.spyOn(api, "usageSummary").mockImplementation(async (query = "") => {
      const params = new URLSearchParams(query.slice(1));
      return summary({
        group_by: "project",
        groups: [{ key: "prj_a", ...metrics({ requests: 10, attempts: 12, cost_micros_usd: 1 }) } as SummaryGroup],
        sort: params.get("sort") ?? "cost",
        order: params.get("order") ?? "desc",
      });
    });
    renderPanel();

    await screen.findByRole("table");
    // The header is looked up again before each click: re-rendering replaces
    // the node, and a click on the detached one does nothing at all.
    fireEvent.click(screen.getByRole("button", { name: /已报告词元/ }));
    await waitFor(() => expect(request).toHaveBeenCalledTimes(2));
    let params = new URLSearchParams((request.mock.calls[1][0] ?? "").slice(1));
    expect(params.get("sort")).toBe("tokens");
    expect(params.get("order")).toBe("desc");

    // Clicking the column it is already sorted by turns it around.
    fireEvent.click(screen.getByRole("button", { name: /已报告词元/ }));
    await waitFor(() => expect(request).toHaveBeenCalledTimes(3));
    params = new URLSearchParams((request.mock.calls[2][0] ?? "").slice(1));
    expect(params.get("order")).toBe("asc");

    // A rate is asked as "what is worst", so it opens ascending.
    fireEvent.click(screen.getByRole("button", { name: /请求成功率/ }));
    await waitFor(() => expect(request).toHaveBeenCalledTimes(4));
    params = new URLSearchParams((request.mock.calls[3][0] ?? "").slice(1));
    expect(params.get("sort")).toBe("success_rate");
    expect(params.get("order")).toBe("asc");

    // And the header shows the ranking the server reported, not the one the
    // control happens to hold while a query is in flight.
    await waitFor(() => {
      const heading = screen.getByRole("button", { name: /请求成功率/ }).closest("th");
      expect(heading).toHaveAttribute("aria-sort", "ascending");
    });
  });

  // An empty table still names the questions this view answers. Replacing it
  // with a panel says only that something is missing.
  it("keeps the table and its headings when a range has no rows", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({ group_by: "project", groups: [] }));
    renderPanel();

    const table = within(await screen.findByRole("table"));
    expect(table.getByRole("button", { name: /已知成本/ })).toBeVisible();
    expect(table.getAllByRole("columnheader")).toHaveLength(6);
    expect(table.getByText(/调整时间范围/)).toBeVisible();
  });

  it("asks the server for the selected granularity and dimension", async () => {
    const request = vi.spyOn(api, "usageSummary").mockResolvedValue(summary());
    renderPanel();

    await waitFor(() => expect(request).toHaveBeenCalled());
    const query = new URLSearchParams((request.mock.calls[0][0] ?? "").slice(1));
    expect(query.get("granularity")).toBe("day");
    expect(query.get("group_by")).toBe("project");
  });

  // Three tabs, one filter shell: the summary was on the console's older
  // .filter-bar, which is a different height, so arriving here from either of
  // the other tabs shifted the page.
  it("builds its filter bar on the shell the other usage tabs use", async () => {
    vi.spyOn(api, "usageSummary").mockResolvedValue(summary({ totals: metrics({ requests: 1, attempts: 1 }) }));
    renderPanel();
    await screen.findByRole("button", { name: "导出 CSV" });

    const panel = document.querySelector(".usage-filter-panel");
    expect(panel).not.toBeNull();
    expect(panel!.querySelector(".usage-filter-content > .usage-filter-row > .usage-filter-fields")).not.toBeNull();
    expect(panel!.querySelector(".usage-filter-grid.usage-filter-summary")).not.toBeNull();
    expect(document.querySelector(".filter-bar")).toBeNull();
  });
});
