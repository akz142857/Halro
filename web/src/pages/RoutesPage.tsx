import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useId, useMemo, useRef, useState, type FormEvent, type ReactNode } from "react";
import { ApiError, api } from "../api";
import {
  ConfirmButton,
  EmptyState,
  ErrorState,
  Combobox,
  Field,
  InlineTestResult,
  isStepUpPrompt,
  Loading,
  Modal,
  PageHeader,
  StatusDot,
  useDirty,
  useTestFailureReason,
  type ReauthValues,
} from "../components";
import type { InlineTestState } from "../components";
import type { Deployment, Project, Provider, Route } from "../types";
import { useTranslation } from "react-i18next";
import { useNotify } from "../notifications";
import { useIsReadOnly } from "../session";
import { Link } from "../navigation";
import { hasOnboardingCreateIntent, OnboardingContextBanner } from "../OnboardingContext";

// The route update is a full replacement, so a state toggle has to resend
// everything the route already holds — sending only `enabled` would blank the
// deployment and strategy it routes on.
function routeUpdateBody(route: Route, enabled: boolean) {
  return {
    public_model: route.public_model,
    deployment_id: route.deployment_id,
    priority: route.priority,
    strategy: route.strategy,
    enabled,
  };
}

type TargetIssue = {
  message: string;
  requiresReplacement?: boolean;
  action?: { href: string; label: string };
};

function TargetHelp({ issue, id, dirty }: { issue: TargetIssue; id: string; dirty?: boolean }) {
  const { message, action } = issue;
  return (
    <div className="route-target-help" id={id}>
      <span>{message}</span>
      {action && (dirty
        ? <a className="route-target-link" href={action.href} target="_blank" rel="noopener noreferrer">{action.label}</a>
        : <Link className="route-target-link" href={action.href}>{action.label}</Link>)}
    </div>
  );
}

// A target can change after the page loads. Refresh both dependency lists
// when the server refuses a write, including requests from the edit dialog.
function useRefreshRouteTargets() {
  const queryClient = useQueryClient();
  return (error: unknown) => {
    if (!(error instanceof ApiError) || !/^route_(deployment|provider)_/.test(error.code)) return;
    void queryClient.invalidateQueries({ queryKey: ["deployments"] });
    void queryClient.invalidateQueries({ queryKey: ["providers"] });
  };
}

export function RoutesPage() {
  const { t } = useTranslation();
  const readOnly = useIsReadOnly();
  const [creating, setCreating] = useState(() => !readOnly && hasOnboardingCreateIntent());
  const [editing, setEditing] = useState<Route>();
  const routes = useQuery({ queryKey: ["routes"], queryFn: api.routes });
  const deployments = useQuery({ queryKey: ["deployments"], queryFn: api.deployments });
  const providers = useQuery({ queryKey: ["providers"], queryFn: api.providers });
  const queryClient = useQueryClient();
  const { notify } = useNotify();
  const remove = useMutation({
    mutationFn: ({ route, reauth }: { route: Route; reauth: ReauthValues }) => api.deleteRoute(route.id, route.revision, reauth),
    onSuccess: (_result, variables) => {
      queryClient.invalidateQueries({ queryKey: ["routes"] });
      notify({ tone: "success", title: t("routes.notifyDeleted"), description: variables.route.public_model });
    },
  });
  // Switching a route off is the same write the edit form makes, so it goes
  // through the same full-body update rather than a second, partial one.
  const setEnabled = useMutation({
    mutationFn: (route: Route) => api.updateRoute(route.id, routeUpdateBody(route, !route.enabled), route.revision),
    onError: useRefreshRouteTargets(),
    onSuccess: (_result, route) => {
      queryClient.invalidateQueries({ queryKey: ["routes"] });
      notify({ tone: "success", title: t(route.enabled ? "routes.notifyDisabled" : "routes.notifyEnabled"), description: route.public_model });
    },
  });
  // Whether an alias keeps answering after this route is switched off depends
  // on what else still serves it, so the confirmation has to count — and a
  // withheld sibling does not serve it. Counting `enabled` alone told the
  // operator "1 enabled route keeps answering" about a route this very page was
  // showing as withheld, and the alias went dark on the next request.
  const siblingServingCount = useMemo(() => {
    const counts = new Map<string, number>();
    routes.data?.items.forEach((route) => {
      if (route.enabled && !route.withheld) counts.set(route.public_model, (counts.get(route.public_model) ?? 0) + 1);
    });
    return counts;
  }, [routes.data]);
  const deploymentByID = useMemo(
    () => new Map(deployments.data?.items.map((item) => [item.id, item]) ?? []),
    [deployments.data],
  );
  const providerNames = useMemo(
    () => new Map(providers.data?.items.map((item) => [item.id, item.name]) ?? []),
    [providers.data],
  );
  const providerByID = useMemo(
    () => new Map(providers.data?.items.map((item) => [item.id, item]) ?? []),
    [providers.data],
  );
  function targetIssue(id: string): TargetIssue | undefined {
    if (deployments.isPending || providers.isPending) return { message: t("common.loading") };
    if (deployments.isError || providers.isError) return { message: t("routes.targetReadFailed") };
    const deployment = deploymentByID.get(id);
    if (!deployment) return { message: t("errors.routeDeploymentMissing"), requiresReplacement: true };
    const provider = providerByID.get(deployment.provider_id);
    if (!provider) return { message: t("errors.routeProviderMissing"), requiresReplacement: true };
    if (!provider.enabled) return {
      message: t("errors.routeProviderDisabled"),
      action: { href: `/admin/providers#provider-${encodeURIComponent(provider.id)}`, label: t("deployments.openProviders") },
    };
    if (!deployment.enabled) return {
      message: t("errors.routeDeploymentDisabled"),
      action: { href: `/admin/deployments?q=${encodeURIComponent(id)}`, label: t("routes.openDeployments") },
    };
  }
  // Which projects let an application ask for an alias. It is the fact that
  // decides whether publishing one finished anything, and until now the console
  // only revealed it by refusing a delete. A failed read leaves the count
  // unsaid rather than reporting zero, and never blocks the list.
  const projects = useQuery({ queryKey: ["projects"], queryFn: api.projects });
  const authorizingProjects = useMemo(() => {
    if (!projects.data) return undefined;
    const counts = new Map<string, number>();
    projects.data.items.forEach((project: Project) => {
      if (!project.enabled) return;
      new Set(project.allowed_models ?? []).forEach((alias) => counts.set(alias, (counts.get(alias) ?? 0) + 1));
    });
    return counts;
  }, [projects.data]);
  // Where a route actually sends the request. The group band and the row both
  // name it, and they must not name it differently.
  const targetLabel = (route: Route) => {
    const deployment = deploymentByID.get(route.deployment_id);
    const providerID = deployment?.provider_id || "";
    // Joined rather than concatenated, so a provider the list has not loaded
    // does not leave a dangling separator in front of the model.
    return [providerNames.get(providerID) || providerID, deployment?.provider_model]
      .filter(Boolean).join(" · ") || route.deployment_id;
  };
  // A failed deployments read cannot be reported as "no usable target": that is
  // a claim about the configuration, and this is a claim about one request.
  const targetStateUnknown = deployments.isError;
  // One alias is one group, because that is what the engine resolves against —
  // `public_model` is the key its target map is built on. The list is stored
  // sorted by route ID, so before this the members of an alias landed wherever
  // their random IDs put them, with another alias in between and nothing
  // saying the two rows were one failover chain.
  const aliasGroups = useMemo(() => {
    const byAlias = new Map<string, Route[]>();
    routes.data?.items.forEach((route) => {
      byAlias.set(route.public_model, [...(byAlias.get(route.public_model) ?? []), route]);
    });
    return Array.from(byAlias, ([alias, items]) => {
      // Priority ascending, route ID as the tie-break: the registry's own
      // ordering (`slices.SortFunc` in provider.go), so row order is the order
      // the engine tries them in rather than the order they were created.
      const ordered = [...items].sort((left, right) =>
        left.priority - right.priority || left.id.localeCompare(right.id));
      const candidates = targetStateUnknown ? [] : ordered.filter((route) => {
        if (!route.enabled || route.withheld) return false;
        const deployment = deploymentByID.get(route.deployment_id);
        return !!deployment?.enabled && deployment.probe?.state !== "unhealthy";
      });
      // The engine reads `targets[0].Strategy` and ignores the rest, so the
      // group states the one in force rather than requiring unanimity — and
      // says so when the others disagree, since editing them changes nothing.
      const strategy = candidates[0]?.strategy || "ordered";
      const mixed = candidates.some((route) => (route.strategy || "ordered") !== strategy);
      const egressModes = new Set(candidates.map((route) => {
        const providerID = deploymentByID.get(route.deployment_id)?.provider_id;
		const proxyID = providerID ? providerByID.get(providerID)?.egress_proxy_id : undefined;
		return proxyID ? `proxy:${proxyID}` : "direct";
      }));
      return { alias, ordered, candidates, strategy, mixed, mixedEgress: egressModes.size > 1 };
    }).sort((left, right) => left.alias.localeCompare(right.alias));
  }, [routes.data, deploymentByID, providerByID, targetStateUnknown]);
  const pending = routes.isPending || deployments.isPending || providers.isPending;
  const error = routes.error || deployments.error || providers.error;
  return (
    <>
      <PageHeader
        title={t("routes.title")}
        action={<button className="button primary" disabled={readOnly} onClick={() => setCreating(true)}>{t("routes.create")}</button>}
      />
      <OnboardingContextBanner />
      {pending && <Loading />}
      {error && <ErrorState error={error} />}
      {/* Every other resource page surfaces its delete failure here. This one
          did not, so a refused deletion left the route in the list with nothing
          to explain why. */}
      {remove.isError && !isStepUpPrompt(remove.error) && <ErrorState error={remove.error} />}
      {setEnabled.isError && <ErrorState error={setEnabled.error} />}
      {routes.data?.items.length === 0 && (
        <EmptyState title={t("routes.emptyTitle")}>{t("routes.emptyDescription")}</EmptyState>
      )}
      {!!routes.data?.items.length && (
        <div className="table-shell">
          <table className="route-table" role="table">
            <caption className="visually-hidden">{t("routes.list")}</caption>
            {/* The columns are declared rather than measured. Under the default
                auto layout a test failure's sentence — which only some rows
                have, and only after a click — widened the actions column and
                moved every other column with it, so testing one route shifted
                the whole table under the reader's cursor. */}
            <colgroup>
              {/* No width: the target column takes whatever the three sized
                  ones leave, and its contents already ellipsize. */}
              <col />
              <col className="route-col-priority" />
              <col className="route-col-status" />
              <col className="route-col-actions" />
            </colgroup>
            <thead role="rowgroup">
              <tr role="row">
                {/* Four columns used to carry one fact between them — the
                    route, its deployment, that deployment's provider and that
                    provider's model — and three of the four repeated what the
                    fourth already implied. They are one target cell now: where
                    the request goes on the first line, which records say so on
                    the second. */}
                <th scope="col" role="columnheader">{t("routes.targetColumn")}</th>
                <th scope="col" role="columnheader">{t("routes.priority")}</th>
                <th scope="col" role="columnheader">{t("routes.status")}</th>
                <th scope="col" role="columnheader">{t("common.actions")}</th>
              </tr>
            </thead>
            {aliasGroups.map((group) => {
              // Whether an application can send this name, which is the one
              // question the rows below cannot answer: a row says its own route
              // is enabled, not whether the alias resolves. Where the request
              // lands is the rows' business — naming the target here reprinted
              // the row underneath word for word whenever there was only one.
              const aliasState = targetStateUnknown ? "unknown" : group.candidates.length === 0 ? "dark" : "serving";
              // Silence is the healthy state. An alias with one working target
              // has nothing to report that the row under it does not already
              // show, so the band speaks only when something is off — or when
              // there is more than one target, which is structure no row states.
              const summary = aliasState === "unknown"
                ? t("routes.aliasStateUnknown")
                : aliasState === "dark"
                  ? t("routes.aliasDark")
                  : group.candidates.length > 1
                    ? t("routes.aliasBandTargets", {
                      count: group.candidates.length,
                      strategy: group.strategy === "round_robin" ? t("routes.roundRobin") : t("routes.ordered"),
                    })
                    : "";
              const authorized = authorizingProjects?.get(group.alias);
              // Only ordered failover has a first target. Round robin rotates
              // the starting point on every request, so marking one row primary
              // there would name a precedence that does not exist.
              const primaryID = !targetStateUnknown && group.candidates.length > 1 && group.strategy === "ordered"
                ? group.candidates[0].id
                : "";
              return (
            <tbody key={group.alias} role="rowgroup">
              <tr className="route-group-heading" role="row">
                {/* The alias is the heading of the rows under it, so it sits
                    where a heading sits — at the left edge, above the target
                    column it governs, in type large enough to be read as the
                    name of the group rather than as one more annotation. The
                    group's own facts ride the far end of the same band: they
                    describe the set, not any one row. */}
                <th colSpan={4} scope="colgroup" role="columnheader" aria-colspan={4}>
                  {/* The band is a div inside the cell rather than the cell
                      itself: a th laid out as flex is no longer a table cell,
                      so its colSpan stops applying and the heading shrinks to
                      the first column. */}
                  <div className="route-group-band">
                    {/* The alias is the string a caller puts in its `model`
                        field — the one thing on this page that leaves the
                        console and lands in someone's code. It is therefore
                        copyable, and says out loud what it is for. */}
                    <div className="route-alias-identity">
                      <strong className="route-group-alias">{group.alias}</strong>
                      <CopyAlias alias={group.alias} />
                      <span className="route-alias-usage">{t("routes.aliasUsage")}</span>
                    </div>
                    <span className="route-group-meta">
                      {summary && <span className={`route-alias-state ${aliasState}`}>{summary}</span>}
                      {group.mixed && <span className="badge warning" title={t("routes.mixedStrategyTitle")}>{t("routes.mixedStrategy")}</span>}
                      {group.mixedEgress && <span className="badge warning" title={t("routes.mixedEgressTitle")}>{t("routes.mixedEgress")}</span>}
                      {authorized !== undefined && (
                        <span className="route-alias-projects">
                          {authorized === 0 ? t("routes.aliasNoProjects") : t("routes.aliasProjects", { count: authorized })}
                        </span>
                      )}
                      {/* Publishing an alias is only finished once a real
                          request has gone through it, and the page that sends
                          one is two clicks away with the name retyped. Drawn as
                          a button rather than as link text: at the end of a run
                          of grey facts it read as one more fact. */}
                      {/* An anchor, not a button: this is navigation, so a
                          middle click opens it in a tab, the status bar names
                          the destination, and a screen reader calls it a link. */}
                      <Link
                        className="button secondary route-alias-try"
                        href={`/admin/developer?model=${encodeURIComponent(group.alias)}`}
                      >
                        {/* The console's own developer-workbench mark, so the
                            control names its destination before its label is
                            read. */}
                        <svg className="route-alias-try-icon" viewBox="0 0 24 24" aria-hidden="true">
                          <path d="M8 8 4 12l4 4M16 8l4 4-4 4M14 5l-4 14" />
                        </svg>
                        {t("routes.tryInWorkbench")}
                      </Link>
                    </span>
                  </div>
                </th>
              </tr>
              {group.ordered.map((route) => {
                const deployment = deploymentByID.get(route.deployment_id);
                const issue = !route.enabled ? targetIssue(route.deployment_id) : undefined;
                const helpID = `route-target-help-${route.id}`;
                // What still serves the alias once THIS row is off: the row
                // itself is only subtracted when it was serving, so disabling a
                // withheld route does not report the alias as going dark when a
                // healthy sibling is still answering.
                const serving = siblingServingCount.get(route.public_model) ?? 0;
                const remainingAfterDisable = serving - (route.enabled && !route.withheld ? 1 : 0);
                return (
                  <RouteRow
                    key={route.id}
                    route={route}
                    target={
                      <div className="route-target">
                        <div className="route-target-head">
                          <StatusDot ok={route.enabled && !route.withheld} />
                          {/* What the request actually reaches. The deployment
                              and route names below are how to go change it. */}
                          <span className="route-target-name">{targetLabel(route)}</span>
                          {/* Not a badge: the pill's radius turns one CJK
                              character into a circle. A bracketed tag reads as
                              the annotation it is, and the brackets are drawn
                              rather than written so the text stays one word. */}
                          {route.id === primaryID && <span className="route-primary-tag" title={t("routes.primaryTargetTitle")}>{t("routes.primaryTarget")}</span>}
                          {/* The group heading states the strategy in force, so
                              a row only speaks up when its own disagrees —
                              which is the case where editing it does nothing,
                              or where enabling it would be refused. */}
                          {(route.strategy || "ordered") !== group.strategy && (
                            <span className="badge warning" title={t("routes.mixedStrategyTitle")}>
                              {(route.strategy || "ordered") === "round_robin" ? t("routes.roundRobin") : t("routes.ordered")}
                            </span>
                          )}
                        </div>
                        {/* The route ID is an internal handle no caller ever
                            types; it was set in the mono face the console gives
                            identifiers a reader is meant to use, which put it
                            visually above the alias. */}
                        <small className="route-target-meta">
                          {deployment?.name || route.deployment_id} · <span className="route-id">{route.id}</span>
                        </small>
                        {issue && <TargetHelp issue={issue} id={helpID} />}
                      </div>
                    }
                    actions={
                        <>
                          <button className="button ghost" disabled={readOnly} onClick={() => setEditing(route)}>{t("common.edit")}</button>
                          {route.enabled ? (
                            <ConfirmButton
                              className="button ghost"
                              label={t("common.disable")}
                              title={t("routes.disableTitle")}
                              confirmLabel={remainingAfterDisable > 0
                                ? t("routes.disableConfirm", { name: route.public_model, count: remainingAfterDisable })
                                : t("routes.disableConfirmLast", { name: route.public_model })}
                              disabled={setEnabled.isPending}
                              onConfirm={() => setEnabled.mutateAsync(route)}
                            />
                          ) : (
                            <button className="button ghost" disabled={readOnly || setEnabled.isPending || !!issue}
                              aria-describedby={issue ? helpID : undefined} onClick={() => setEnabled.mutate(route)}>{t("common.enable")}</button>
                          )}
                          <ConfirmButton
                            label={t("common.delete")}
                            confirmLabel={t("routes.deleteConfirm", { name: route.public_model })}
                            requireStepUp
                            onConfirm={(reauth) => remove.mutateAsync({ route, reauth })}
                            disabled={remove.isPending}
                          />
                        </>
                    }
                  />
                );
              })}
            </tbody>
              );
            })}
          </table>
        </div>
      )}
      {creating && !deployments.isPending && (
        <RouteForm routes={routes.data?.items ?? []} deployments={deployments.data?.items ?? []} targetIssue={targetIssue} onClose={() => setCreating(false)} />
      )}
      {editing && (
        <RouteForm current={editing} routes={routes.data?.items ?? []} deployments={deployments.data?.items ?? []} targetIssue={targetIssue} onClose={() => setEditing(undefined)} />
      )}
    </>
  );
}

// The alias is meant to be pasted into an application, so the console hands it
// over rather than asking the reader to select it by hand.
function CopyAlias({ alias }: { alias: string }) {
  const { t } = useTranslation();
  const [status, setStatus] = useState<"idle" | "copied" | "failed">("idle");
  const timer = useRef<number>(undefined);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(alias);
      setStatus("copied");
    } catch {
      setStatus("failed");
    }
    window.clearTimeout(timer.current);
    timer.current = window.setTimeout(() => setStatus("idle"), 2000);
  };
  useEffect(() => () => window.clearTimeout(timer.current), []);
  return (
    <span className="route-alias-copy">
      <button type="button" className="icon-button" aria-label={t("routes.copyAlias", { alias })} onClick={copy}>
        {status === "copied" ? "✓" : status === "failed" ? "!" : "⧉"}
      </button>
      <span className="visually-hidden" role="status" aria-live="polite">
        {status === "copied" ? t("routes.aliasCopied", { alias }) : status === "failed" ? t("routes.aliasCopyFailed") : ""}
      </span>
    </span>
  );
}

function RouteRow({ route, target, actions }: { route: Route; target: ReactNode; actions: ReactNode }) {
  const { t } = useTranslation();
  const readOnly = useIsReadOnly();
  const testStatusID = useId();
  const queryClient = useQueryClient();
  const test = useMutation({ mutationFn: () => api.testRoute(route.id), onSettled: () => queryClient.invalidateQueries({ queryKey: ["routes"] }) });
  const persistedTestIsCurrent = route.last_test_current ?? route.last_test_revision === route.revision;
  const state: InlineTestState = test.isPending
    ? "running"
    : test.isError
      ? "failure"
      : test.isSuccess || persistedTestIsCurrent && route.last_test_status === "healthy"
        ? "success"
        : persistedTestIsCurrent && route.last_test_status === "unhealthy"
          ? "failure"
          : route.last_test_status
            ? "stale"
            : "idle";
  const failureReason = useTestFailureReason(test.error, persistedTestIsCurrent ? route.last_test_error_class : undefined);
  return (
    <tr id={`route-${route.id}`} role="row">
      <td role="cell">{target}</td>
      <td role="cell"><span className="compact-table-label" aria-hidden="true">{t("routes.priority")}</span>{route.priority}</td>
      <td role="cell">
        <span className="compact-table-label" aria-hidden="true">{t("routes.status")}</span>
        {route.enabled && route.withheld ? (
          <div className="route-withheld-cell">
            <span className="badge warning">{t("routes.withheld")}</span>
            {/* The reason is shown rather than hidden in a
                tooltip: which of them it is decides whether the
                repair is on the deployment, the connection or
                this route. */}
            <small className="resource-state">{t(
              `routes.withheldReasons.${route.withheld.kind === "capability_drift" ? "capability_drift" : route.withheld.reason}`,
              { defaultValue: t("routes.withheldReasons.unknown") },
            )}</small>
          </div>
        ) : (
          <span className={`resource-state ${route.enabled ? "enabled" : ""}`}>
            {route.enabled ? t("common.enabled") : t("common.disabled")}
          </span>
        )}
        <div className="route-test-status">
          <InlineTestResult id={testStatusID} state={state} latency={test.data?.latency_ms ?? route.last_test_latency_millis} />
          {state === "failure" && failureReason && <p className="row-test-failure" role="status">{failureReason}</p>}
        </div>
      </td>
      <td role="cell">
        <div className="row-actions route-row-actions">
          <button type="button" className="button secondary" disabled={readOnly || !route.enabled || test.isPending}
            title={readOnly ? t("navigation.readOnlyAction") : undefined}
            aria-describedby={testStatusID} onClick={() => test.mutate()}>{t("common.test")}</button>
          {actions}
        </div>
      </td>
    </tr>
  );
}

function RouteForm({ current, routes, deployments, targetIssue, onClose }: {
  current?: Route;
  routes: Route[];
  deployments: Deployment[];
  targetIssue: (id: string) => TargetIssue | undefined;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const enabled = deployments.filter((item) => item.enabled || item.id === current?.deployment_id);
  // Empty rather than a guessed "chat": the field is a combobox now, and a
  // prefilled value is also a filter — it would hide every alias that does not
  // contain it, which is the opposite of offering what exists.
  const [publicModel, setPublicModel] = useState(current?.public_model ?? "");
  // Preserve the chosen ID across refreshes, even if the target disappears.
  // Falling back to the first option would silently reroute traffic.
  const [deploymentID, setDeploymentID] = useState(current?.deployment_id ?? enabled[0]?.id ?? "");
  const [priority, setPriority] = useState(current?.priority ?? 10);
  const [strategy, setStrategy] = useState<"ordered" | "round_robin">(current?.strategy || "ordered");
  const [routeEnabled, setRouteEnabled] = useState(current?.enabled ?? true);
  const issue = targetIssue(deploymentID);
  const helpID = useId();
  const saveBlocked = !deploymentID || issue?.requiresReplacement || (routeEnabled && !!issue);
  const queryClient = useQueryClient();
  const { notify } = useNotify();
  // One key per open form: a retry after a lost response reaches the same
  // record instead of creating a second one, while a deliberate second create
  // opens the form again and gets a new key.
  const idempotencyKey = useRef(crypto.randomUUID());
  const mutation = useMutation({
    onError: useRefreshRouteTargets(),
    mutationFn: () => {
      const value = {
      public_model: publicModel,
      deployment_id: deploymentID,
      priority,
      strategy,
      enabled: routeEnabled,
      };
      return current
        ? api.updateRoute(current.id, value, current.revision)
        : api.createRoute(value, idempotencyKey.current);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["routes"] });
      notify({ tone: "success", title: t(current ? "routes.notifyUpdated" : "routes.notifyCreated"), description: publicModel });
      onClose();
    },
  });
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (publicModel.trim() && !saveBlocked && !mutation.isPending) mutation.mutate();
  };
  const dirty = useDirty({ publicModel, deploymentID, priority, strategy, routeEnabled });
  const deploymentNames = useMemo(
    () => new Map(deployments.map((item) => [item.id, `${item.name} · ${item.provider_model}`])),
    [deployments],
  );
  // The alias is the grouping key, so typing one that already exists joins that
  // group rather than creating something new. It was a bare text box, which
  // made the two outcomes look identical and a typo silently produce a second
  // alias with one target — no error, and the project that authorized the first
  // one cannot reach it.
  const aliasOptions = useMemo(() => {
    const targets = new Map<string, number>();
    routes.forEach((route) => {
      if (route.enabled) targets.set(route.public_model, (targets.get(route.public_model) ?? 0) + 1);
    });
    return Array.from(new Set(routes.map((route) => route.public_model)))
      .sort((left, right) => left.localeCompare(right))
      .map((alias) => ({
        value: alias,
        // How many enabled routes the alias already has, so picking one is not
        // a blind choice between names that look alike.
        secondary: t("routes.aliasTargetCount", { count: targets.get(alias) ?? 0 }),
      }));
  }, [routes, t]);
  // What the operator is about to join. Facts only: which targets the alias
  // already has, in the order the engine tries them. What joining it *costs*
  // — the Phase 2 endpoints it gives up, the projects whose reach it widens —
  // is C2's other half and waits on D1 and D5.
  const joining = useMemo(() => {
    const alias = publicModel.trim();
    const siblings = routes
      .filter((route) => route.public_model === alias && route.id !== current?.id)
      .sort((left, right) => left.priority - right.priority || left.id.localeCompare(right.id));
    if (siblings.length === 0) return undefined;
    const enabledSiblings = siblings.filter((route) => route.enabled);
    return {
      alias,
      siblings,
      // Both are refusals the Admin API already makes. Saying so here turns a
      // 400 after the fact into something visible before the save.
      duplicateDeployment: routeEnabled
        && enabledSiblings.some((route) => route.deployment_id === deploymentID),
      strategyConflict: routeEnabled
        && enabledSiblings.some((route) => (route.strategy || "ordered") !== strategy),
    };
  }, [routes, publicModel, current?.id, deploymentID, strategy, routeEnabled]);
  return (
    <Modal title={current ? t("routes.edit") : t("routes.createTitle")} dirty={dirty} onClose={onClose}>
      {!deploymentID && issue && !issue.requiresReplacement ? (
        <TargetHelp issue={issue} id={helpID} />
      ) : !deploymentID ? (
        <div className="notice warning"><strong>{t("routes.deploymentRequired")}</strong><span>{t("routes.deploymentRequiredDescription")}</span><Link className="notice-link" href="/admin/deployments">{t("routes.openDeployments")}</Link></div>
      ) : (
        <form className="route-form" onSubmit={submit}>
          <div className="configuration-layout">
          <div className="route-form-body form-grid">
          {/* Pick an existing alias to join its group, or type a new name to
              start one. Both outcomes stay reachable — the list is a
              suggestion, not a constraint, because the first route on a new
              alias has nothing to pick from. This is the console's own
              combobox rather than a native <datalist>, whose popup the browser
              draws itself and no stylesheet can reach. */}
          <Combobox
            label={t("routes.publicAlias")}
            value={publicModel}
            onChange={setPublicModel}
            options={aliasOptions}
            listLabel={t("routes.aliasListLabel")}
            emptyText={t("routes.aliasNoMatches")}
            note={t("routes.publicAliasHint")}
            required
            autoFocus={!current}
          />
          <Field label={t("routes.deployment")}>
            <select required autoFocus={!!current} value={deploymentID} aria-describedby={issue ? helpID : undefined} disabled={mutation.isPending}
              onChange={(event) => { setDeploymentID(event.target.value); mutation.reset(); }}>
              {!enabled.some((item) => item.id === deploymentID) && (
                <option value={deploymentID} disabled>{deploymentID}</option>
              )}
              {enabled.map((deployment) => (
                <option value={deployment.id} key={deployment.id}>{deployment.name} · {deployment.provider_model}{!deployment.enabled && ` · ${t("common.disabled")}`}</option>
              ))}
            </select>
          </Field>
          {issue && <TargetHelp issue={issue} id={helpID} dirty={dirty} />}
          <Field label={t("routes.routeStrategy")}>
            <select value={strategy} onChange={(event) => setStrategy(event.target.value as typeof strategy)}>
              <option value="ordered">{t("routes.ordered")}</option>
              <option value="round_robin">{t("routes.roundRobin")}</option>
            </select>
          </Field>
          <Field label={t("routes.priority")} hint={t("routes.priorityHint")}><input autoComplete="off" type="number" value={priority} onChange={(event) => setPriority(Number(event.target.value))} /></Field>
          {joining && (
            <section className="route-join" aria-label={t("routes.joiningAliasLabel", { alias: joining.alias })}>
              <p className="route-join-lede">{t("routes.joiningAlias", { alias: joining.alias, count: joining.siblings.length })}</p>
              {/* In the engine's order, so the priority being typed above can be
                  placed against the ones already there rather than guessed. The
                  priority sits in its own column, right-aligned and tabular, so
                  the numbers line up as a column of numbers rather than as the
                  first word of each row. */}
              <ul className="route-join-targets">
                {joining.siblings.map((sibling) => (
                  <li key={sibling.id}>
                    <span className="route-join-priority">{sibling.priority}</span>
                    <span className="route-join-target">{deploymentNames.get(sibling.deployment_id) || sibling.deployment_id}</span>
                    <span className="route-join-meta">
                      {(sibling.strategy || "ordered") === "round_robin" ? t("routes.roundRobin") : t("routes.ordered")}
                      {sibling.enabled ? "" : ` · ${t("common.disabled")}`}
                    </span>
                  </li>
                ))}
              </ul>
              {joining.duplicateDeployment && <p className="route-join-refusal">{t("routes.joinDuplicateDeployment")}</p>}
              {joining.strategyConflict && <p className="route-join-refusal">{t("routes.joinStrategyConflict")}</p>}
            </section>
          )}
          {mutation.isError && <ErrorState error={mutation.error} />}
          </div>
          <aside className="configuration-summary" aria-label={t("listControls.summary")}>
            <h3>{t("listControls.summary")}</h3><p>{t("listControls.summaryHint")}</p>
            <dl>
              <div><dt>{t("routes.publicAlias")}</dt><dd>{publicModel.trim() || t("listControls.unnamed")}</dd></div>
              <div><dt>{t("routes.deployment")}</dt><dd>{deploymentNames.get(deploymentID) || deploymentID || "—"}</dd></div>
              <div><dt>{t("routes.routeStrategy")}</dt><dd>{t(strategy === "ordered" ? "routes.ordered" : "routes.roundRobin")}</dd></div>
              <div><dt>{t("routes.priority")}</dt><dd>{priority}</dd></div>
              <div><dt>{t("common.status")}</dt><dd>{t(routeEnabled ? "common.enabled" : "common.disabled")}</dd></div>
            </dl>
          </aside>
          </div>
          {/* Whether this alias will answer requests is the state the save
              commits, so it belongs in the bar that commits it. */}
          <div className="form-actions sticky-form-actions">
            <div className="form-footer-state">
              <label className="form-footer-enable">
                <input type="checkbox" aria-label={t("routes.enable")} checked={routeEnabled}
                  disabled={!!issue && !routeEnabled} aria-describedby={issue ? helpID : undefined}
                  onChange={(event) => setRouteEnabled(event.target.checked)} />
                <span>
                  <strong>{t("routes.enable")}</strong>
                  {!routeEnabled && <small>{t("routes.disabledImpact")}</small>}
                </span>
              </label>
            </div>
            <button type="button" className="button ghost" data-modal-close>{t("common.cancel")}</button>
            <button className="button primary" disabled={mutation.isPending || saveBlocked}>{current ? t("routes.save") : t("routes.createAndLoad")}</button>
          </div>
        </form>
      )}
    </Modal>
  );
}
