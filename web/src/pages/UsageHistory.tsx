import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { LoadMore } from "../components";
import { useListQuery } from "../ListControls";
import { isoToZonedInput, useAccountingTimeZone, zonedInputToISO } from "../timezone";

function useDebouncedValue(value: string) {
  const [debounced, setDebounced] = useState(value);
  useEffect(() => {
    if (debounced === value) return;
    const timer = window.setTimeout(() => setDebounced(value), 300);
    return () => window.clearTimeout(timer);
  }, [debounced, value]);
  return debounced;
}

// Display wall time, but keep the link's actual instant (including a repeated
// DST hour and sub-millisecond precision) until that field is edited.
function boundary(raw: string | null, zone: string) {
  const display = isoToZonedInput(raw ?? undefined, zone);
  if (!raw || !display) return { display: "", instant: "" };
  const precise = /\.\d{4,9}(Z|[+-]\d\d:\d\d)$/.test(raw);
  return { display, instant: precise ? raw : new Date(raw).toISOString() };
}

export function useUsageFilters(tab: "attempts" | "failures") {
  const { params, update: setParams } = useListQuery();
  // A drill-down without an explicit tab must not jump to Summary when
  // its last filter is cleared.
  const update = (values: Record<string, string>, replace = true) => setParams({ tab, ...values }, replace);
  const timeZone = useAccountingTimeZone();
  const field = (key: string): [string, (value: string) => void] =>
    [params.get(key) ?? "", (value) => update({ [key]: value })];
  const [requestID, setRequestID] = field("request_id");
  const [projectID, setProjectID] = field("project_id");
  const [deploymentID, setDeploymentID] = field("deployment_id");
  const [offeringID, setOfferingID] = field("offering_id");
  const [providerID, setProviderID] = field("provider_id");
  const [model, setModel] = field("model");
  const [providerModel, setProviderModel] = field("provider_model");
  const { display: start, instant: startInstant } = boundary(params.get("start"), timeZone);
  const { display: end, instant: endInstant } = boundary(params.get("end"), timeZone);
  const setStart = (value: string) => update({ start: zonedInputToISO(value, timeZone), time_range: "custom" });
  const setEnd = (value: string) => update({ end: zonedInputToISO(value, timeZone), time_range: "custom" });
  const debouncedRequestID = useDebouncedValue(requestID);
  const debouncedProviderModel = useDebouncedValue(providerModel);
  const editing = requestID !== debouncedRequestID || providerModel !== debouncedProviderModel;
  const query = new URLSearchParams({ limit: "100" });
  for (const [name, value] of Object.entries({
    request_id: requestID, project_id: projectID, deployment_id: deploymentID,
    offering_id: offeringID, provider_id: providerID, model, provider_model: providerModel,
    start: startInstant, end: endInstant,
  })) {
    if (value) query.set(name, value);
  }
  return {
    params, update, field, timeZone, query, editing,
    requestID, setRequestID, projectID, setProjectID, deploymentID, setDeploymentID,
    providerID, setProviderID, offeringID, setOfferingID, model, setModel,
    providerModel, setProviderModel, start, setStart, end, setEnd,
  };
}

export function historyPage(query: string, cursor: string) {
  return `?${query}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`;
}

// A scan-budget stop may leave zero matches AND a cursor. Do not report
// exhaustion or automatically walk an arbitrarily long sparse history.
export function UsageContinuation({ sparse, busy, load }: {
  sparse: boolean; busy: boolean; load: () => void;
}) {
  const { t } = useTranslation();
  if (!sparse) return <LoadMore label={t("common.loadMore")} busy={busy} onLoad={load} />;
  return (
    <div className="notice info has-action">
      <span role="status">{t(busy ? "usage.scanning" : "usage.moreHistory")}</span>
      <button type="button" className="button secondary" disabled={busy} onClick={load}>{t("usage.continueSearch")}</button>
    </div>
  );
}
