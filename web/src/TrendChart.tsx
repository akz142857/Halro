import { useEffect, useRef } from "react";
import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import { buildTrendSeries, summarizeTrend, type TrendMetric, type TrendPoint } from "./trend";
import { compactNumber, trendTimeFormatters } from "./format";
import { useTranslation } from "react-i18next";
import { useAppearance } from "./theme";
import { useAccountingTimeZone } from "./timezone";

function readChartTokens(host: HTMLElement) {
  const style = getComputedStyle(host);
  const read = (name: string, fallback: string) => style.getPropertyValue(name).trim() || fallback;
  return {
    primary: read("--color-chart-series-1", "currentColor"),
    secondary: read("--color-chart-series-2", "currentColor"),
    fill: read("--color-chart-series-1-fill", "transparent"),
    grid: read("--color-chart-grid", "currentColor"),
    axis: read("--color-chart-axis", "currentColor"),
    font: `${style.fontSize || "12px"} ${style.fontFamily || "ui-monospace"}`,
  };
}

function formatValue(metric: TrendMetric, value: number | null) {
  if (value == null) return "—";
  if (metric === "cost") return `$${value.toFixed(value < 10 ? 3 : 2)}`;
  if (metric === "success_rate") return `${value.toFixed(1)}%`;
  if (metric === "latency_p95") return `${Math.round(value)} ms`;
  return compactNumber(value);
}

// uPlot gives a y axis a fixed 50px gutter and never measures what it draws
// there, so a label wider than that is clipped rather than making room for
// itself — "100.0%" on the success-rate view lost its leading digit, which
// reads as 00.0% at a glance. The gutter is sized from the widest label the
// axis is about to draw, at the axis font's own character width.
const AXIS_CHARACTER_WIDTH = 7;
const AXIS_TICK_GUTTER = 18;

export function axisGutter(values: string[] | null): number {
  const widest = (values ?? []).reduce((max, value) => Math.max(max, value.length), 0);
  return Math.max(50, widest * AXIS_CHARACTER_WIDTH + AXIS_TICK_GUTTER);
}

function seriesKeys(metric: TrendMetric) {
  if (metric === "requests") return ["successful", "failed"];
  if (metric === "tokens" || metric === "cost") return ["confirmed", "estimated"];
  return [metric];
}

export default function TrendChart({ points, metric }: { points: TrendPoint[]; metric: TrendMetric }) {
  const { t } = useTranslation();
  const appearance = useAppearance();
  const timeZone = useAccountingTimeZone();
  const host = useRef<HTMLDivElement>(null);
  const chartRef = useRef<uPlot | null>(null);
  const summary = summarizeTrend(points, metric);
  const accessibleLabel = t("dashboard.trendAria", {
    metric: t(`dashboard.trendMetrics.${metric}`),
    value: formatValue(metric, summary.value),
  });

  useEffect(() => {
    if (!host.current) return;
    const chartData = buildTrendSeries(points, metric);
    const tokens = readChartTokens(host.current);
    const keys = seriesKeys(metric);
    const { legend, ticks } = trendTimeFormatters(timeZone);
    const chart = new uPlot(
      {
        width: Math.max(Math.floor(host.current.clientWidth), 1),
        height: 280,
        cursor: { drag: { x: false, y: false } },
        legend: { show: true, live: true },
        tzDate: (timestamp) => uPlot.tzDate(new Date(timestamp * 1000), timeZone),
        scales: {
          x: { time: true, range: chartData.range },
          y: metric === "success_rate" ? { range: [0, 100] } : {},
        },
        axes: [
          {
            stroke: tokens.axis, grid: { stroke: tokens.grid }, ticks: { stroke: tokens.grid }, font: tokens.font,
            space: 72,
            values: (_chart, splits, _axis, _space, increment) => ticks(splits, increment),
          },
          {
            stroke: tokens.axis, grid: { stroke: tokens.grid }, ticks: { stroke: tokens.grid }, font: tokens.font,
            values: (_chart, values) => values.map((value) => formatValue(metric, value)),
            size: (_chart, values) => axisGutter(values),
          },
        ],
        series: [
          {
            label: t("dashboard.trendTime"),
            value: (_chart, timestamp) => timestamp == null ? "—" : legend.format(timestamp * 1000),
          },
          ...keys.map((key, index) => ({
            label: t(`dashboard.trendSeries.${key}`),
            stroke: index === 0 ? tokens.primary : tokens.secondary,
            width: 2,
            fill: keys.length === 1 ? tokens.fill : undefined,
            spanGaps: false,
            value: (_chart: uPlot, raw: number | null) => formatValue(metric, raw),
          })),
        ],
      },
      chartData.data,
      host.current,
    );
    chartRef.current = chart;
    const resize = new ResizeObserver(([entry]) => {
      chart.setSize({ width: Math.max(Math.floor(entry.contentRect.width), 1), height: 280 });
    });
    resize.observe(host.current);
    return () => {
      chartRef.current = null;
      resize.disconnect();
      chart.destroy();
    };
  }, [t, metric, appearance, timeZone]);

  useEffect(() => {
    const chart = chartRef.current;
    if (!chart) return;
    const series = buildTrendSeries(points, metric);
    chart.setData(series.data);
    chart.setScale("x", { min: series.range[0], max: series.range[1] });
  }, [points, metric]);

  return <div className="trend-chart" ref={host} role="img" aria-label={accessibleLabel} />;
}
