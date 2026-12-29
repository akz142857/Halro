import { zodResolver } from "@hookform/resolvers/zod";
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import { Controller, useForm } from "react-hook-form";
import { z } from "zod";
import { ApiError, api } from "../api";
import {
  ConfirmButton,
  DisclosureSection,
  EmptyState,
  ErrorState,
  Field,
  isStepUpPrompt,
  Loading,
  LoadMore,
  Modal,
  OverflowMenu,
  PageHeader,
  ReauthFields,
  ResourceToolbar,
  StatusDot,
  useReauthReadiness,
  useStepUpPrompt,
  type ResourceStatusFilter,
  type ReauthValues,
} from "../components";
import { compactNumber, money, useInstantFormatter } from "../format";
import { useAccountingTimeZone, zonedInputToISO } from "../timezone";
import type { CreatedGatewayKey, Deployment, GatewayKey, GatewayScope, Project, Route } from "../types";
import { useTranslation } from "react-i18next";
import { GatewayKeyScopes } from "./GatewayKeyScopes";
import { useNotify } from "../notifications";
import { useIsReadOnly } from "../session";
import type { TFunction } from "i18next";
import { Link, setNavigationBlocked } from "../navigation";
import { useListQuery } from "../ListControls";
import { hasOnboardingCreateIntent, OnboardingContextBanner } from "../OnboardingContext";
import { ProjectAIIntegration } from "./ProjectAIIntegration";

const PAGE_SIZE = "50";

// Mirrors domain.MaxProjectNameLength so the browser and the store agree on the limit.
const MAX_PROJECT_NAME = 128;
// Mirrors domain.MaxDeferredQueueCeiling. Every queued submission holds a sealed
// copy of the caller's request on disk until it runs, so the ceiling is what
// stops one form field turning a slow upstream into an unbounded local store.
const MAX_DEFERRED_QUEUE = 10_000;

const projectSchema = (t: TFunction) => z.object({
  name: z.string().trim().min(1, t("projects.nameRequired")).max(MAX_PROJECT_NAME, t("projects.nameTooLong")),
  // Deliberately stricter than the Admin API, which accepts a project with no
  // model aliases (it just cannot call anything). The console guides the chain,
  // so it requires at least one; the API stays the authority for scripts.
  routes: z.array(z.string()).min(1, t("projects.routeRequired")),
  rpm: z.coerce.number().int().min(0),
  tpm: z.coerce.number().int().min(0),
  concurrency: z.coerce.number().int().min(0),
  budget: z.coerce.number().min(0),
  requestKB: z.coerce.number().min(0),
  streamSeconds: z.coerce.number().int().min(0),
  deferredResponses: z.boolean(),
  deferredQueue: z.coerce.number().int().min(0).max(MAX_DEFERRED_QUEUE),
  runGovernance: z.boolean(),
  runDefaultBudget: z.coerce.number().min(0),
  runMaxBudget: z.coerce.number().min(0),
  runDefaultTTLHours: z.coerce.number().int().min(0).max(720),
  runMaxTTLHours: z.coerce.number().int().min(0).max(720),
  runMaxActive: z.coerce.number().int().min(0).max(1_000),
  runMaxOpenWorkUnits: z.coerce.number().int().min(0).max(1_000),
  cidrs: z.string().refine(
    (value) => splitValues(value).every(isCIDR),
    { message: t("projects.cidrInvalid") },
  ),
  tokenGuardPolicyID: z.string(),
  redactionPolicyID: z.string(),
  enabled: z.boolean(),
}).superRefine((value, context) => {
  if (!value.runGovernance) return;
  if (value.runDefaultBudget <= 0 || value.runMaxBudget <= 0 || value.runDefaultBudget > value.runMaxBudget) {
    context.addIssue({ code: "custom", path: ["runDefaultBudget"], message: t("projects.runBudgetInvalid") });
  }
  if (value.runDefaultTTLHours <= 0 || value.runMaxTTLHours <= 0 || value.runDefaultTTLHours > value.runMaxTTLHours) {
    context.addIssue({ code: "custom", path: ["runDefaultTTLHours"], message: t("projects.runTTLInvalid") });
  }
  if (value.runMaxActive <= 0 || value.runMaxOpenWorkUnits <= 0) {
    context.addIssue({ code: "custom", path: ["runMaxActive"], message: t("projects.runLimitsInvalid") });
  }
});
type ProjectInput = z.input<ReturnType<typeof projectSchema>>;
type ProjectValue = z.output<ReturnType<typeof projectSchema>>;

function pageQuery(cursor: string) {
  return `?${new URLSearchParams({ limit: PAGE_SIZE, ...(cursor ? { cursor } : {}) })}`;
}

function routeHasUsableTarget(route: Route, deployment: Deployment | undefined) {
  return route.enabled && !route.withheld && deployment?.enabled && !deployment.pricing_quarantined &&
    deployment.probe?.state !== "unhealthy";
}

function gatewayKeyScopes(key: GatewayKey): GatewayScope[] {
  return key.scopes?.length ? key.scopes : ["inference"];
}

function gatewayKeyExpired(key: GatewayKey) {
  return Boolean(key.expires_at && new Date(key.expires_at).getTime() <= Date.now());
}

function projectUpdateBody(project: Project, enabled: boolean) {
  return {
    name: project.name,
    enabled,
    allowed_models: project.allowed_models ?? [],
    rpm: project.rpm,
    tpm: project.tpm,
    max_concurrency: project.max_concurrency,
    daily_budget_micros_usd: project.daily_budget_micros_usd,
    max_input_tokens: project.max_input_tokens,
    max_output_tokens: project.max_output_tokens,
    max_request_bytes: project.max_request_bytes,
    max_stream_duration_seconds: Math.round(project.max_stream_duration / 1_000_000_000),
    // Carried through an enable/disable toggle rather than defaulted. Omitting
    // them here would send zero, quietly switching deferred responses off for a
    // project whose operator only clicked "disable" on something else.
    deferred_responses: project.deferred_responses,
    max_deferred_queue: project.max_deferred_queue,
    allowed_cidrs: project.allowed_cidrs ?? [],
    redaction_policy_id: project.redaction_policy_id,
    token_guard_policy_id: project.token_guard_policy_id,
    run_governance: project.run_governance,
  };
}

export function ProjectsPage() {
  const { t } = useTranslation();
  const readOnly = useIsReadOnly();
  const { params, update } = useListQuery();
  const selected = params.get("project_id");
  const [creating, setCreating] = useState(() => !readOnly && hasOnboardingCreateIntent());
  // Keep the entire opening snapshot with the draft, including its If-Match
  // revision. Each opening gets its own object, even for a cached row, so a
  // late save or reload can only replace the draft it belongs to.
  const [editing, setEditing] = useState<Project>();
  // A list refetch must preserve the draft. An explicit navigation to a
  // different project closes it once the operator accepts leaving.
  useEffect(() => { setEditing(undefined); }, [selected]);
  const [query, setQuery] = useState("");
  const [status, setStatus] = useState<ResourceStatusFilter>("all");
  // The server truncates an unpaged list at 50. A silently missing project is a project
  // whose budget and keys nobody can reach, so every page is followed to the end.
  const projects = useInfiniteQuery({
    queryKey: ["projects", "paged"],
    initialPageParam: "",
    queryFn: ({ pageParam }) => api.projectsPage(pageQuery(pageParam)),
    getNextPageParam: (page) => page.next_cursor || undefined,
  });
  const listed = useMemo(
    () => projects.data?.pages.flatMap((page) => page.items) ?? [],
    [projects.data?.pages],
  );
  // A linked project can be beyond the loaded pages. Resolve just that
  // project before mounting any detail panel, including its key queries.
  const needsLookup = selected !== null && !projects.isPending && !listed.some((item) => item.id === selected);
  const linked = useQuery({
    queryKey: ["projects", "linked", selected],
    enabled: needsLookup,
    queryFn: async () => {
      if (!selected) throw new ApiError(404, "missing project ID");
      const { data } = await api.project(selected);
      if (data.id !== selected) throw new ApiError(404, "project mismatch");
      return data;
    },
  });
  const items = useMemo(() => needsLookup && linked.isSuccess ? [linked.data, ...listed] : listed,
    [needsLookup, linked.isSuccess, linked.data, listed]);
  const filtering = Boolean(query.trim()) || status !== "all";
  // /projects accepts only cursor and limit — any other parameter is a 400 — so filtering
  // happens here. A filter over a partial list would hide matches, so pull the rest first.
  const { hasNextPage, isFetchingNextPage, fetchNextPage } = projects;
  useEffect(() => {
    if (filtering && hasNextPage && !isFetchingNextPage) fetchNextPage();
  }, [filtering, hasNextPage, isFetchingNextPage, fetchNextPage]);
  const visible = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return items.filter((project) =>
      (!needle || project.name.toLowerCase().includes(needle) || project.id.toLowerCase().includes(needle)) &&
      (status === "all" || (status === "enabled") === project.enabled));
  }, [items, query, status]);
  const selectedProject = selected === null ? visible[0] : visible.find((item) => item.id === selected);
  const selectedID = selectedProject?.id ?? "";
  return (
    <>
      <PageHeader
        title={t("projects.title")}
        action={
          <div className="button-group">
            {!readOnly && <Link className="button secondary" href="/admin/settings/ai-configuration">{t("projects.aiConfigurationEntry")}</Link>}
            <button className="button primary" disabled={readOnly} onClick={() => setCreating(true)}>{t("projects.create")}</button>
          </div>
        }
      />
      <OnboardingContextBanner />
      {projects.isPending && <Loading />}
      {projects.isError && <ErrorState error={projects.error} />}
      {needsLookup && linked.isPending && <Loading />}
      {needsLookup && linked.isError && (
        linked.error instanceof ApiError && [403, 404].includes(linked.error.status)
          ? <div className="notice warning" role="alert">{t(linked.error.status === 403 ? "projects.linkForbidden" : "projects.linkMissing")}</div>
          : <ErrorState error={linked.error} action={<button className="button ghost" onClick={() => void linked.refetch()}>{t("common.retry")}</button>} />
      )}
      {projects.isSuccess && items.length === 0 && selected === null && (
        <EmptyState
          title={t("projects.emptyTitle")}
          action={<button className="button primary" disabled={readOnly} onClick={() => setCreating(true)}>{t("projects.first")}</button>}
        >
          {t("projects.emptyDescription")}
        </EmptyState>
      )}
      {items.length > 0 && (
        <div className="split-view">
          <div className="resource-column">
            <ResourceToolbar
              query={query}
              onQueryChange={setQuery}
              queryPlaceholder={t("projects.searchProjects")}
              count={hasNextPage
                ? t("common.resultCount", { visible: visible.length, total: items.length })
                : t("projects.allLoaded", { total: items.length })}
              status={status}
              onStatusChange={setStatus}
            />
            <section className="resource-list" aria-label={t("projects.list")}>
              {visible.map((project) => (
                <button
                  key={project.id}
                  className={selectedID === project.id ? "selected" : ""}
                  aria-current={selectedID === project.id ? "true" : undefined}
                  onClick={() => update({ project_id: project.id }, false)}
                >
                  <span className="resource-title">
                    <StatusDot ok={project.enabled} label={project.enabled ? t("common.enabled") : t("common.disabled")} />
                    <strong>{project.name}</strong>
                  </span>
                  <span className="resource-meta">
                    {project.rpm ? `${compactNumber(project.rpm)} RPM` : t("projects.noProjectRateLimit")}
                    {" · "}
                    {project.daily_budget_micros_usd
                      ? t("projects.budgetPerDay", { amount: money(project.daily_budget_micros_usd) })
                      : t("projects.noProjectBudgetLimit")}
                  </span>
                  <code>{project.id}</code>
                </button>
              ))}
              {!visible.length && <p className="quiet-row">{t("common.noMatches")}</p>}
              {hasNextPage && (
                <LoadMore
                  label={isFetchingNextPage ? t("common.loadingMore") : t("common.loadMore")}
                  busy={isFetchingNextPage}
                  onLoad={fetchNextPage}
                />
              )}
            </section>
          </div>
          {selectedProject && <ProjectDetail key={selectedID} project={selectedProject} onEdit={() => setEditing({ ...selectedProject })} />}
        </div>
      )}
      {creating && <ProjectForm onClose={() => setCreating(false)} />}
      {editing && <ProjectForm
        key={editing.revision}
        current={editing}
        latestRevision={items.find((item) => item.id === editing.id)?.revision}
        onReload={(project) => setEditing((draft) => draft === editing ? project : draft)}
        onClose={() => setEditing((draft) => draft === editing ? undefined : draft)}
      />}
    </>
  );
}

function ProjectDetail({ project, onEdit }: { project: Project; onEdit: () => void }) {
  const { t } = useTranslation();
  const readOnly = useIsReadOnly();
  const [keyDialog, setKeyDialog] = useState(false);
  const [aiIntegration, setAIIntegration] = useState(false);
  const keys = useInfiniteQuery({
    queryKey: ["project-keys", project.id, "paged"],
    initialPageParam: "",
    queryFn: ({ pageParam }) => api.keysPage(project.id, pageQuery(pageParam)),
    getNextPageParam: (page) => page.next_cursor || undefined,
  });
  const keyItems = keys.data?.pages.flatMap((page) => page.items) ?? [];
  const aliases = new Set(project.allowed_models ?? []);
  const checkRoutes = project.enabled && aliases.size > 0;
  const routes = useQuery({ queryKey: ["routes"], queryFn: api.routes, enabled: checkRoutes });
  const deployments = useQuery({ queryKey: ["deployments"], queryFn: api.deployments, enabled: checkRoutes });
  const routeStatusKnown = checkRoutes && routes.isSuccess && deployments.isSuccess;
  const authorizedRoutes = routeStatusKnown ? routes.data.items.filter((route) =>
    route.enabled && aliases.has(route.public_model)
  ) : undefined;
  const deploymentByID = new Map(deployments.data?.items.map((deployment) => [deployment.id, deployment]));
  const routableAliases = authorizedRoutes
    ? new Set(authorizedRoutes.filter((route) =>
      routeHasUsableTarget(route, deploymentByID.get(route.deployment_id))
    ).map((route) => route.public_model))
    : undefined;
  const inferenceKeys = keyItems.filter((key) => !gatewayKeyExpired(key) && gatewayKeyScopes(key).includes("inference"));
  const hasInferenceKey = inferenceKeys.some((key) => key.enabled);
  let callState: "disabled" | "missingModels" | "checking" | "routesUnknown" | "missingRoutes" | "missingTargets" |
    "keysUnknown" | "moreKeys" | "missingKey" | "noInferenceKey" | "disabledInferenceKey" | "ready";
  if (!project.enabled) callState = "disabled";
  else if (!aliases.size) callState = "missingModels";
  else if (routes.isError || deployments.isError) callState = "routesUnknown";
  else if (!routableAliases) callState = "checking";
  else if (!routableAliases.size) callState = authorizedRoutes?.length ? "missingTargets" : "missingRoutes";
  else if (keys.isPending) callState = "checking";
  else if (keys.isError && !keys.isFetchNextPageError) callState = "keysUnknown";
  else if (hasInferenceKey) callState = "ready";
  else if (keys.hasNextPage) callState = "moreKeys";
  else if (!keyItems.length) callState = "missingKey";
  else if (inferenceKeys.length) callState = "disabledInferenceKey";
  else callState = "noInferenceKey";

  const { notify } = useNotify();
  const unblock = useMutation({
    mutationFn: (reauth: ReauthValues) => api.unblockProject(project.id, reauth),
    onSuccess: (value) => notify({ tone: "success", title: t("projects.unblocked", { count: value.subjects }), description: project.name }),
  });
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: (reauth: ReauthValues) => api.deleteProject(project.id, `"${project.revision}"`, reauth),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["projects"] });
      notify({ tone: "success", title: t("projects.notifyDeleted"), description: project.name });
    },
  });
  const enableStepUp = useStepUpPrompt();
  const { ready: enableReauthReady } = useReauthReadiness(enableStepUp.values, enableStepUp.asked);
  const toggleStatus = useMutation({
    mutationFn: (reauth: ReauthValues) =>
      api.updateProject(project.id, projectUpdateBody(project, !project.enabled), `"${project.revision}"`, reauth),
    onSuccess: () => {
      enableStepUp.reset();
      queryClient.invalidateQueries({ queryKey: ["projects"] });
      notify({ tone: "success", title: t(project.enabled ? "projects.notifyDisabled" : "projects.notifyEnabled"), description: project.name });
    },
  });
  const enableProject = (reauth: ReauthValues) => {
    enableStepUp.begin();
    toggleStatus.mutate(reauth, {
      onError: (error) => { enableStepUp.absorb(error); },
    });
  };
  return (
    <section className="detail-panel project-detail" aria-labelledby="selected-project-name">
      <header className="detail-title">
        <div>
          <h2 id="selected-project-name">
            {project.name}
            <span className={`badge ${project.enabled ? "good" : "muted"}`}>
              {project.enabled ? t("common.enabled") : t("common.disabled")}
            </span>
          </h2>
          <code>{project.id}</code>
        </div>
        <div className="row-actions">
          <button className="button secondary" disabled={readOnly} title={readOnly ? t("navigation.readOnlyAction") : undefined} onClick={onEdit}>{t("projects.edit")}</button>
          {!readOnly && <OverflowMenu label={t("projects.moreActions")}>
            {project.enabled && <ConfirmButton
              className="button ghost"
              label={t("projects.disableProject")}
              confirmLabel={keys.isSuccess
                ? t(keys.hasNextPage ? "projects.disableConfirmMoreKeys" : "projects.disableConfirm", { name: project.name, count: keyItems.length })
                : t("projects.disableConfirmAllKeys", { name: project.name })}
              disabled={toggleStatus.isPending}
              requireStepUp
              onConfirm={(reauth) => toggleStatus.mutateAsync(reauth)}
            />}
            <ConfirmButton
              label={t("projects.deleteProject")}
              confirmLabel={t("projects.deleteConfirm", { name: project.name })}
              disabled={remove.isPending}
              requireStepUp
              onConfirm={(reauth) => remove.mutateAsync(reauth)}
            />
          </OverflowMenu>}
        </div>
      </header>

      <section className="project-call-status" aria-labelledby="project-call-status-title">
        <div className="project-call-copy">
          <h3 id="project-call-status-title">{t("projects.callStatusTitle")}</h3>
          <div role="status">
            <strong className={`project-call-verdict ${callState === "ready" ? "ready" : ""}`}>{t(`projects.callStatus.${callState}.title`)}</strong>
            <p>{t(`projects.callStatus.${callState}.description`)}</p>
          </div>
          <div className="project-call-counts">
            <span>{t("projects.modelCount", { count: aliases.size })}</span>
            {routableAliases && <span>{t("projects.routableModelCount", { count: routableAliases.size })}</span>}
          </div>
        </div>
        {callState === "disabled" && <button className="button primary" disabled={readOnly || toggleStatus.isPending} onClick={() => enableProject(enableStepUp.values)}>{toggleStatus.isPending ? t("common.working") : t("projects.enableProject")}</button>}
        {callState === "missingModels" && <button className="button primary" disabled={readOnly} onClick={onEdit}>{t("projects.authorizeModels")}</button>}
        {(callState === "missingRoutes" || callState === "missingTargets") && <Link className="button primary" href="/admin/routes">{t("projects.viewModelRoutes")}</Link>}
        {callState === "routesUnknown" && <button className="button secondary" disabled={routes.isFetching || deployments.isFetching} onClick={() => { void routes.refetch(); void deployments.refetch(); }}>{t("common.retry")}</button>}
        {callState === "keysUnknown" && <button className="button secondary" disabled={keys.isFetching} onClick={() => void keys.refetch()}>{t("common.retry")}</button>}
      </section>
      {toggleStatus.isError && !isStepUpPrompt(toggleStatus.error) && !enableStepUp.asked && <ErrorState error={toggleStatus.error} />}
      {remove.isError && !isStepUpPrompt(remove.error) && <ErrorState error={remove.error} />}
      {enableStepUp.asked && (
        <Modal
          title={t("projects.enableProject")}
          dirty={Boolean(enableStepUp.values.currentPassword)}
          closeDisabled={toggleStatus.isPending}
          onClose={() => { enableStepUp.reset(); toggleStatus.reset(); }}
        >
          <form onSubmit={(event) => {
            event.preventDefault();
            if (toggleStatus.isPending || !enableReauthReady) return;
            enableProject(enableStepUp.values);
          }}>
            <ReauthFields values={enableStepUp.values} onChange={enableStepUp.setValues} description={t("auth.stepUpSecurityControl")} />
            {toggleStatus.isError && !enableStepUp.probing && <ErrorState error={toggleStatus.error} />}
            <div className="form-actions">
              <button type="button" className="button ghost" disabled={toggleStatus.isPending} onClick={() => { enableStepUp.reset(); toggleStatus.reset(); }}>{t("common.cancel")}</button>
              <button className="button primary" disabled={toggleStatus.isPending || !enableReauthReady}>{toggleStatus.isPending ? t("common.working") : t("projects.enableProject")}</button>
            </div>
          </form>
        </Modal>
      )}

      <section className="project-keys" aria-labelledby="project-keys-title">
        <header className="section-header">
          <div>
            <h3 id="project-keys-title">{t("projects.gatewayKeys")}</h3>
            <p>{t("projects.gatewayKeysPurpose")}</p>
          </div>
          <div className="row-actions">
            {keyItems.length > 0 && <button className="button secondary" disabled={readOnly} onClick={() => setKeyDialog(true)}>{t("projects.createKey")}</button>}
            <button className="button secondary" onClick={() => setAIIntegration(true)}>{t("aiIntegration.title")}</button>
          </div>
        </header>
        {keys.isPending && <Loading label={t("projects.loadingKeys")} />}
        {keys.isError && <ErrorState error={keys.error} />}
        {keys.isSuccess && keyItems.length === 0 && !keys.hasNextPage && (
          <div className="project-key-empty">
            <strong>{t("projects.noKeysTitle")}</strong>
            <button className={`button ${callState === "missingKey" ? "primary" : "secondary"}`} disabled={readOnly} onClick={() => setKeyDialog(true)}>{t("projects.createFirstKey")}</button>
          </div>
        )}
        {keyItems.map((key) => <KeyRow project={project} value={key} key={key.id} />)}
        {keys.hasNextPage && (
          <LoadMore
            label={keys.isFetchingNextPage ? t("common.loadingMore") : t("common.loadMore")}
            busy={keys.isFetchingNextPage}
            onLoad={keys.fetchNextPage}
          />
        )}
      </section>

      <details className="policy-details">
        <summary>
          <svg className="policy-details-chevron" viewBox="0 0 16 16" aria-hidden="true"><path d="M6 3.5 10.5 8 6 12.5" /></svg>
          <span className="policy-details-label">{t("projects.policyDetails")}</span>
          <small>{[
            project.rpm ? `${compactNumber(project.rpm)} RPM` : t("projects.noProjectRateLimit"),
            project.daily_budget_micros_usd
              ? t("projects.budgetPerDay", { amount: money(project.daily_budget_micros_usd) })
              : t("projects.noProjectBudgetLimit"),
          ].join(" · ")}</small>
          <span className="button ghost policy-details-toggle" aria-hidden="true">
            <span className="on-closed">{t("common.expandDetails")}</span>
            <span className="on-open">{t("common.collapseDetails")}</span>
          </span>
        </summary>
        <div className="policy-grid">
          <Policy label={t("projects.allowedModels")} value={[...aliases].join(", ") || t("common.none")} />
          <Policy label={t("projects.rateLimit")} value={[
            project.rpm ? `${compactNumber(project.rpm)} RPM` : t("projects.noProjectRateLimit"),
            project.tpm ? `${compactNumber(project.tpm)} TPM` : t("projects.noProjectTokenLimit"),
          ].join(" · ")} />
          <Policy label={t("projects.concurrency")} value={String(project.max_concurrency || t("common.unlimited"))} />
          <Policy label={t("projects.dailyBudget")} value={project.daily_budget_micros_usd ? money(project.daily_budget_micros_usd) : t("common.unlimited")} />
          <Policy label={t("projects.runGovernance")} value={project.run_governance?.enabled
            ? `${t("projects.runGovernanceEnabled")} · ${money(project.run_governance.default_run_budget_micros_usd)} / ${project.run_governance.default_run_ttl_seconds / 3600}h`
            : t("projects.runGovernanceDisabled")} />
        </div>
        {project.run_governance?.enabled && <Link className="notice-link" href={`/admin/run-governance?project_id=${encodeURIComponent(project.id)}`}>{t("projects.openRunGovernance")} →</Link>}
        <div className="project-security">
          <h3>{t("projects.securityControls")}</h3>
          <div className="policy-grid">
            <Policy label={t("projects.tokenGuardPolicy")} value={project.token_guard_policy_id || t("projects.notAttached")} />
            <Policy label={t("projects.redactionPolicy")} value={project.redaction_policy_id || t("projects.notAttached")} />
          </div>
          {!readOnly && <div className="project-guard-action">
            <p>{t("projects.unblockDescription")}</p>
            <ConfirmButton
              className="button secondary"
              label={t("projects.unblock")}
              confirmLabel={t("projects.unblockConfirm", { name: project.name })}
              disabled={unblock.isPending}
              requireStepUp
              onConfirm={(reauth) => unblock.mutateAsync(reauth)}
            />
          </div>}
          {unblock.isError && !isStepUpPrompt(unblock.error) && <ErrorState error={unblock.error} />}
        </div>
      </details>
      {keyDialog && <CreateKey project={project} onClose={() => setKeyDialog(false)} />}
      {aiIntegration && <ProjectAIIntegration project={project} preferredModel={routableAliases?.values().next().value} onClose={() => setAIIntegration(false)} />}
    </section>
  );
}

function KeyRow({ project, value }: { project: Project; value: GatewayKey }) {
  const { t } = useTranslation();
  const readOnly = useIsReadOnly();
  const dateTime = useInstantFormatter();
  const queryClient = useQueryClient();
  const refresh = () => queryClient.invalidateQueries({ queryKey: ["project-keys", project.id] });
  const { notify } = useNotify();
  const enableStepUp = useStepUpPrompt();
  const { ready: enableReauthReady } = useReauthReadiness(enableStepUp.values, enableStepUp.asked);
  const mutation = useMutation({
    mutationFn: (reauth: ReauthValues) => api.updateKey(
      project.id,
      value.id,
      { name: value.name, enabled: !value.enabled, scopes: gatewayKeyScopes(value), ...(value.expires_at ? { expires_at: value.expires_at } : {}) },
      value.revision,
      reauth,
    ),
    onSuccess: () => {
      enableStepUp.reset();
      refresh();
      notify({ tone: "success", title: t(value.enabled ? "projects.notifyKeyDisabled" : "projects.notifyKeyEnabled"), description: value.name });
    },
    // No onError: this mutation renders an ErrorState in place, which carries the
    // reason. A second copy in the notification column says less and, on the
    // confirm-gated path, appears above a modal whose Tab trap cannot reach it.
  });
  const enableKey = (reauth: ReauthValues) => {
    enableStepUp.begin();
    mutation.mutate(reauth, {
      onError: (error) => { enableStepUp.absorb(error); },
    });
  };
  const remove = useMutation({
    mutationFn: (reauth: ReauthValues) => api.deleteKey(project.id, value.id, value.revision, reauth),
    onSuccess: () => {
      refresh();
      notify({ tone: "success", title: t("projects.notifyKeyDeleted"), description: value.name });
    },
  });
  const expired = gatewayKeyExpired(value);
  const live = value.enabled && !expired;
  return (
    <>
      <div id={`gateway-key-${value.id}`} className="key-row">
        <div>
          <span>
            <strong>{value.name}</strong>
            <span className={`badge ${live ? "good" : "muted"}`}>{t(live ? "common.enabled" : expired ? "projects.expired" : "common.disabled")}</span>
          </span>
          <code>{value.id}</code>
          <small>{t("projects.keyScopes")}: {gatewayKeyScopes(value).join(", ")}</small>
        </div>
        <div className="key-dates">
          <small>{t("projects.created", { date: dateTime(value.created_at) })}</small>
          <small className={expired ? "key-expiry expired" : "key-expiry"}>
            {value.expires_at
              ? t(expired ? "projects.expiredAt" : "projects.expiresAt", { date: dateTime(value.expires_at) })
              : t("projects.neverExpires")}
          </small>
        </div>
        <div className="row-actions">
          {value.enabled
            ? <ConfirmButton className="button ghost" label={t("common.disable")} title={t("projects.keyDisableTitle")} confirmLabel={t("projects.keyDisableConfirm", { name: value.name })} disabled={mutation.isPending} requireStepUp onConfirm={(reauth) => mutation.mutateAsync(reauth)} />
            : <button className="button ghost" disabled={readOnly || mutation.isPending} onClick={() => enableKey(enableStepUp.values)}>{mutation.isPending ? t("common.working") : t("common.enable")}</button>}
          <ConfirmButton
            label={t("common.delete")}
            confirmLabel={t("projects.keyDeleteConfirm", { name: value.name })}
            disabled={remove.isPending}
            requireStepUp
            onConfirm={(reauth) => remove.mutateAsync(reauth)}
          />
        </div>
      </div>
      {/* A revocation that silently failed leaves a live credential the operator believes
          is gone, so both key mutations report their errors in place. */}
      {mutation.isError && !isStepUpPrompt(mutation.error) && !enableStepUp.asked && <ErrorState error={mutation.error} />}
      {remove.isError && !isStepUpPrompt(remove.error) && <ErrorState error={remove.error} />}
      {enableStepUp.asked && (
        <Modal
          title={t("common.enable")}
          dirty={Boolean(enableStepUp.values.currentPassword)}
          closeDisabled={mutation.isPending}
          onClose={() => { enableStepUp.reset(); mutation.reset(); }}
        >
          <form onSubmit={(event) => {
            event.preventDefault();
            if (mutation.isPending || !enableReauthReady) return;
            enableKey(enableStepUp.values);
          }}>
            <ReauthFields values={enableStepUp.values} onChange={enableStepUp.setValues} description={t("auth.stepUpSecurityControl")} />
            {mutation.isError && !enableStepUp.probing && <ErrorState error={mutation.error} />}
            <div className="form-actions">
              <button type="button" className="button ghost" disabled={mutation.isPending} onClick={() => { enableStepUp.reset(); mutation.reset(); }}>{t("common.cancel")}</button>
              <button className="button primary" disabled={mutation.isPending || !enableReauthReady}>{mutation.isPending ? t("common.working") : t("common.enable")}</button>
            </div>
          </form>
        </Modal>
      )}
    </>
  );
}

function ProjectForm({ current, latestRevision, onReload, onClose }: {
  current?: Project;
  latestRevision?: number;
  onReload?: (project: Project) => void;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const schema = useMemo(() => projectSchema(t), [t]);
  const queryClient = useQueryClient();
  const policies = useQuery({
    queryKey: ["token-guard-policies"],
    queryFn: api.tokenGuardPolicies,
  });
  const redactionPolicies = useQuery({
    queryKey: ["redaction-policies"],
    queryFn: api.redactionPolicies,
  });
  const availableRoutes = useQuery({
    queryKey: ["routes"],
    queryFn: api.routes,
  });
  // The alias picker describes what an alias can fall back to, and an enabled
  // route whose deployment is switched off or failing its probe is not a
  // candidate the gateway would ever reach.
  const availableDeployments = useQuery({
    queryKey: ["deployments"],
    queryFn: api.deployments,
  });
  const routeOptions = useMemo(() => {
    const retained = new Set(current?.allowed_models ?? []);
    const deploymentByID = new Map(availableDeployments.data?.items.map((item) => [item.id, item]) ?? []);
    const options = new Map<string, { enabledCount: number; targetCount: number; strategies: Set<string> }>();
    retained.forEach((value) => options.set(value, { enabledCount: 0, targetCount: 0, strategies: new Set() }));
    availableRoutes.data?.items.forEach((route) => {
      const existing = options.get(route.public_model)
        ?? { enabledCount: 0, targetCount: 0, strategies: new Set<string>() };
      // Both readings come from the enabled routes only. Counting the strategy
      // of a disabled route made a retired row with a different strategy hide
      // the label entirely, beside a count that had already ignored that row.
      if (!route.enabled) return;
      existing.enabledCount += 1;
      // The effective candidate count, not the enabled-route count. The gateway
      // drops a candidate the registry withheld, one whose deployment is
      // disabled, and one whose probe has actually failed — `not_probed` still
      // routes, so it still counts here. Counting enabled routes instead would
      // print "3 targets" for an alias whose probes left it one.
      //
      // `withheld` carries the causes this page cannot derive on its own:
      // capability drift, an unreadable price, a switched-off profile binding,
      // a rejected target. Without it the picker and the route list gave
      // contradictory answers about the same alias — one said two targets, the
      // other said one of them was withheld.
      const deployment = deploymentByID.get(route.deployment_id);
      if (routeHasUsableTarget(route, deployment)) {
        existing.targetCount += 1;
        existing.strategies.add(route.strategy || "ordered");
      }
      options.set(route.public_model, existing);
    });
    return Array.from(options, ([value, state]) => ({ value, ...state }))
      .filter((option) => option.enabledCount > 0 || retained.has(option.value))
      .sort((a, b) => a.value.localeCompare(b.value));
  }, [availableRoutes.data, availableDeployments.data, current?.allowed_models]);
  // A failed deployments read is not a fact about the configuration. Without
  // this the picker printed "no usable target" beside every alias when the
  // request errored — an error rendered as a verdict, and one that reads as a
  // reason to go and repair routes that are fine. `listAll` refusing a
  // truncated answer lands here too, which is exactly the case that must not be
  // presented as a complete one.
  const targetStateUnknown = availableDeployments.isError;
  const {
    control,
    register,
    handleSubmit,
    watch,
    formState: { errors, isDirty },
  } = useForm<ProjectInput, unknown, ProjectValue>({
    resolver: zodResolver(schema),
    defaultValues: {
      name: current?.name ?? "",
      rpm: current?.rpm ?? 60,
      tpm: current?.tpm ?? 100_000,
      concurrency: current?.max_concurrency ?? 8,
      budget: (current?.daily_budget_micros_usd ?? 50_000_000) / 1_000_000,
      // A new project declares no ceiling of its own: the instance already sets
      // one, and inventing a tighter number the operator never chose is how a
      // limit surprises them.
      requestKB: (current?.max_request_bytes ?? 0) / 1024,
      // The same rule for streams: zero follows gateway.stream_max_duration.
      streamSeconds: Math.round((current?.max_stream_duration ?? 0) / 1_000_000_000),
      deferredResponses: current?.deferred_responses ?? false,
      deferredQueue: current?.max_deferred_queue ?? 0,
      runGovernance: current?.run_governance?.enabled ?? false,
      runDefaultBudget: (current?.run_governance?.default_run_budget_micros_usd ?? 5_000_000) / 1_000_000,
      runMaxBudget: (current?.run_governance?.max_run_budget_micros_usd ?? 100_000_000) / 1_000_000,
      runDefaultTTLHours: (current?.run_governance?.default_run_ttl_seconds ?? 86_400) / 3_600,
      runMaxTTLHours: (current?.run_governance?.max_run_ttl_seconds ?? 2_592_000) / 3_600,
      runMaxActive: current?.run_governance?.max_active_runs ?? 1_000,
      runMaxOpenWorkUnits: current?.run_governance?.max_open_work_units ?? 1_000,
      routes: current?.allowed_models ?? [],
      cidrs: (current?.allowed_cidrs ?? []).join(", "),
      tokenGuardPolicyID: current?.token_guard_policy_id ?? "",
      redactionPolicyID: current?.redaction_policy_id ?? "",
      enabled: current?.enabled ?? true,
    },
  });
  const selectedRouteAliases = watch("routes") ?? [];
  const enabled = watch("enabled");
  const deferredResponses = watch("deferredResponses");
  const runGovernance = watch("runGovernance");
  const capacitySummary = `${watch("rpm")} RPM · ${compactNumber(Number(watch("tpm")))} TPM · ${t("projects.concurrency")} ${watch("concurrency")}${Number(watch("requestKB")) ? ` · ${watch("requestKB")} KiB` : ""}${Number(watch("streamSeconds")) ? ` · ${watch("streamSeconds")} s` : ""}`;
  const runSummary = runGovernance ? [
    t("common.enabled"),
    `${watch("runDefaultBudget")} / ${watch("runMaxBudget")} USD`,
    `${watch("runDefaultTTLHours")} / ${watch("runMaxTTLHours")} h`,
    t("projects.runCapacitySummary", { runs: watch("runMaxActive"), units: watch("runMaxOpenWorkUnits") }),
  ].join(" · ") : t("common.disabled");
  const tokenGuardOptions = useMemo(() => {
    const items = policies.data?.items ?? [];
    const options = items
      .filter((policy) => policy.enabled)
      .map((policy) => ({
        id: policy.id,
        label: `${policy.name} · ${policy.action === "temporary_block" ? t("policies.temporaryBlock") : policy.action === "alert" ? t("policies.alert") : t("policies.observe")}`,
      }));
    const boundID = current?.token_guard_policy_id ?? "";
    if (boundID && !options.some((item) => item.id === boundID)) {
      const bound = items.find((policy) => policy.id === boundID);
      options.unshift({
        id: boundID,
        label: bound
          ? `${bound.name} · ${t("common.disabled")}`
          : policies.isPending
            ? `${boundID} · ${t("common.loadingShort")}`
            : boundID,
      });
    }
    return options;
  }, [policies.data?.items, policies.isPending, current?.token_guard_policy_id, t]);
  const redactionOptions = useMemo(() => {
    const items = redactionPolicies.data?.items ?? [];
    const options = items
      .filter((policy) => policy.enabled)
      .map((policy) => ({
        id: policy.id,
        label: `${policy.name} · ${policy.mode === "strict" ? t("redaction.strictBadge") : policy.mode === "bounded_stream" ? t("redaction.boundedBadge") : t("redaction.detectStreamBadge")}`,
      }));
    const boundID = current?.redaction_policy_id ?? "";
    if (boundID && !options.some((item) => item.id === boundID)) {
      const bound = items.find((policy) => policy.id === boundID);
      options.unshift({
        id: boundID,
        label: bound
          ? `${bound.name} · ${t("common.disabled")}`
          : redactionPolicies.isPending
            ? `${boundID} · ${t("common.loadingShort")}`
            : boundID,
      });
    }
    return options;
  }, [redactionPolicies.data?.items, redactionPolicies.isPending, current?.redaction_policy_id, t]);
  const stepUp = useStepUpPrompt();
  const { ready: reauthReady } = useReauthReadiness(stepUp.values, Boolean(current) && stepUp.asked);
  const { notify } = useNotify();
  // One key per open form: a retry after a lost response reaches the same
  // record instead of creating a second one, while a deliberate second create
  // opens the form again and gets a new key.
  const idempotencyKey = useRef(crypto.randomUUID());
  const mutation = useMutation({
    mutationFn: (value: ProjectValue) => {
      const body = {
      name: value.name,
      enabled: value.enabled,
      allowed_models: value.routes,
      rpm: value.rpm,
      tpm: value.tpm,
      max_concurrency: value.concurrency,
      daily_budget_micros_usd: Math.round(value.budget * 1_000_000),
      max_input_tokens: current?.max_input_tokens ?? 128_000,
      max_output_tokens: current?.max_output_tokens ?? 16_384,
      max_request_bytes: Math.round(value.requestKB * 1024),
      max_stream_duration_seconds: value.streamSeconds,
      deferred_responses: value.deferredResponses,
      max_deferred_queue: value.deferredQueue,
      allowed_cidrs: splitValues(value.cidrs),
      redaction_policy_id: value.redactionPolicyID,
      token_guard_policy_id: value.tokenGuardPolicyID,
      run_governance: value.runGovernance ? {
        enabled: true,
        default_run_budget_micros_usd: Math.round(value.runDefaultBudget * 1_000_000),
        max_run_budget_micros_usd: Math.round(value.runMaxBudget * 1_000_000),
        default_run_ttl_seconds: value.runDefaultTTLHours * 3_600,
        max_run_ttl_seconds: value.runMaxTTLHours * 3_600,
        max_active_runs: value.runMaxActive,
        max_open_work_units: value.runMaxOpenWorkUnits,
      } : {
        enabled: false,
        default_run_budget_micros_usd: 0,
        max_run_budget_micros_usd: 0,
        default_run_ttl_seconds: 0,
        max_run_ttl_seconds: 0,
        max_active_runs: 0,
        max_open_work_units: 0,
      },
      };
      return current
        ? api.updateProject(current.id, body, `"${current.revision}"`, stepUp.values)
        : api.createProject(body, idempotencyKey.current);
    },
    onMutate: () => { if (current) stepUp.begin(); },
    onError: (error) => {
      if (!current) return;
      if (error instanceof ApiError && error.status === 412) {
        stepUp.reset();
        void queryClient.invalidateQueries({ queryKey: ["projects"] });
      } else {
        stepUp.absorb(error);
      }
    },
    onSuccess: (_result, value) => {
      queryClient.invalidateQueries({ queryKey: ["projects"] });
      notify({ tone: "success", title: t(current ? "projects.notifyUpdated" : "projects.notifyCreated"), description: value.name });
      onClose();
    },
  });
  const conflict = current && ((latestRevision !== undefined && latestRevision > current.revision)
    || (mutation.error instanceof ApiError && mutation.error.status === 412));
  useEffect(() => {
    if (!current || !isDirty) return;
    setNavigationBlocked(true, t("common.discardChangesPrompt"));
    return () => setNavigationBlocked(false);
  }, [current, isDirty, t]);
  return (
    // Dismissing the dialog mid-flight would unmount the mutation before its success
    // handler refreshes the list, leaving the console showing stale server state.
    <Modal wide closeDisabled={mutation.isPending} dirty={isDirty} title={current ? t("projects.edit") : t("projects.createTitle")} onClose={onClose}>
      <form
        className="project-form"
        onSubmit={handleSubmit((value) => {
          // Enter inside a field submits natively, bypassing the disabled button.
          if (mutation.isPending || conflict || !reauthReady) return;
          mutation.mutate(value);
        })}
      >
        <section className="project-form-section" aria-labelledby="project-basics-title">
          <h3 id="project-basics-title" className="sr-only">{t("projects.basicInfo")}</h3>
          <div className="form-grid">
            <Field label={t("projects.name")} error={errors.name?.message}><input autoComplete="off" data-modal-initial maxLength={MAX_PROJECT_NAME} {...register("name")} /></Field>
            <Field label={t("projects.dailyBudgetUSD")} error={errors.budget?.message}><input autoComplete="off" type="number" step="0.01" {...register("budget")} /></Field>
            <div className="model-picker" role="group" aria-labelledby="project-model-title">
              <div className="model-picker-heading">
                <strong id="project-model-title">{t("projects.aliases")}</strong>
                <span className="model-picker-selection-count">{t("projects.selectedAliases", { count: selectedRouteAliases.length })}</span>
              </div>
              {availableDeployments.isError && <ErrorState error={availableDeployments.error} />}
              {availableRoutes.isPending || availableDeployments.isPending ? <Loading label={t("projects.loadingModels")} /> : routeOptions.length ? <div className="route-alias-picker">
                <div className="model-option-grid">
                  {routeOptions.map((route) => {
                    const strategy = route.strategies.size === 1 ? Array.from(route.strategies)[0] : "";
                    // The strategy names a rule for choosing among candidates,
                    // so it is only said where there is a choice. Printing it
                    // beside a single target promised a fallback that does not
                    // exist — the misleading label this replaces.
                    const failover = route.targetCount > 1 && strategy
                      ? ` · ${strategy === "round_robin" ? t("routes.roundRobin") : t("routes.ordered")}`
                      : "";
                    // The same four sentences the route list uses, from the
                    // same keys: two pages describing one alias must not word
                    // it differently, which is how they came to disagree.
                    const summary = targetStateUnknown
                      ? t("aliasTargets.unknown")
                      : route.enabledCount === 0
                        ? t("projects.unavailableAlias")
                        : route.targetCount === 0
                          ? t("aliasTargets.none")
                          : route.targetCount === 1
                            ? t("aliasTargets.single")
                            : t("aliasTargets.count", { count: route.targetCount });
                    return <label className="model-option" key={route.value}>
                      <input type="checkbox" value={route.value} {...register("routes")} />
                      <span>
                        <strong>{route.value}</strong>
                        <small className={targetStateUnknown || route.targetCount ? undefined : "unavailable"}>{summary}{targetStateUnknown ? "" : failover}</small>
                      </span>
                    </label>;
                  })}
                </div>
              </div> : <div className="notice warning"><strong>{t("projects.noConfiguredModels")}</strong><span>{t("projects.noConfiguredModelsDescription")}</span><Link className="notice-link" href="/admin/routes">{t("projects.openRoutes")}</Link></div>}
              {errors.routes?.message && <small className="field-error" role="alert">{errors.routes.message}</small>}
            </div>
          </div>
        </section>
        <DisclosureSection title={t("projects.requestLimits")} summary={capacitySummary} invalid={Boolean(errors.rpm || errors.tpm || errors.concurrency || errors.requestKB || errors.streamSeconds)}>
          <div className="form-grid compact-number-grid">
            <Field label={t("projects.rpm")} error={errors.rpm?.message}><input autoComplete="off" type="number" {...register("rpm")} /></Field>
            <Field label={t("projects.tpm")} error={errors.tpm?.message}><input autoComplete="off" type="number" {...register("tpm")} /></Field>
            <Field label={t("projects.maxConcurrency")} error={errors.concurrency?.message}><input autoComplete="off" type="number" {...register("concurrency")} /></Field>
            <Field label={t("projects.maxRequestKB")} error={errors.requestKB?.message} hint={t("projects.maxRequestKBHint")}><input autoComplete="off" type="number" min={0} step="any" {...register("requestKB")} /></Field>
            <Field label={t("projects.maxStreamSeconds")} error={errors.streamSeconds?.message} hint={t("projects.maxStreamSecondsHint")}><input autoComplete="off" type="number" min={0} step={1} {...register("streamSeconds")} /></Field>
          </div>
        </DisclosureSection>
        <DisclosureSection title={t("projects.deferredResponses")} summary={deferredResponses ? `${t("common.enabled")} · ${t("projects.deferredQueueSummary", { count: Number(watch("deferredQueue")) || 100 })}` : t("common.disabled")} invalid={Boolean(errors.deferredQueue)}>
          <p>{t("projects.deferredResponsesDescription")}</p>
          <div className="form-grid">
            <Field label={t("projects.deferredResponsesEnable")} hint={t("projects.deferredResponsesHint")}>
              <label className="form-inline-check">
                <input type="checkbox" {...register("deferredResponses")} />
                <span>{deferredResponses ? t("common.enabled") : t("common.disabled")}</span>
              </label>
            </Field>
            <Field label={t("projects.deferredQueue")} error={errors.deferredQueue?.message} hint={t("projects.deferredQueueHint")}>
              <input autoComplete="off" type="number" min={0} max={MAX_DEFERRED_QUEUE} disabled={!deferredResponses} {...register("deferredQueue")} />
            </Field>
          </div>
        </DisclosureSection>
        <DisclosureSection title={t("projects.runGovernance")} summary={runSummary} invalid={Boolean(errors.runDefaultBudget || errors.runMaxBudget || errors.runDefaultTTLHours || errors.runMaxTTLHours || errors.runMaxActive || errors.runMaxOpenWorkUnits)}>
          <div className="form-grid">
            <Field label={t("projects.runGovernanceEnable")}>
              <label className="form-inline-check"><input type="checkbox" {...register("runGovernance")} /><span>{runGovernance ? t("common.enabled") : t("common.disabled")}</span></label>
            </Field>
            <Field label={t("projects.runDefaultBudgetUSD")} error={errors.runDefaultBudget?.message}><input type="number" min={0} step="0.01" disabled={!runGovernance} {...register("runDefaultBudget")} /></Field>
            <Field label={t("projects.runMaxBudgetUSD")} error={errors.runMaxBudget?.message}><input type="number" min={0} step="0.01" disabled={!runGovernance} {...register("runMaxBudget")} /></Field>
            <Field label={t("projects.runDefaultTTLHours")} error={errors.runDefaultTTLHours?.message}><input type="number" min={1} max={720} disabled={!runGovernance} {...register("runDefaultTTLHours")} /></Field>
            <Field label={t("projects.runMaxTTLHours")} error={errors.runMaxTTLHours?.message}><input type="number" min={1} max={720} disabled={!runGovernance} {...register("runMaxTTLHours")} /></Field>
            <Field label={t("projects.runMaxActive")} error={errors.runMaxActive?.message}><input type="number" min={1} max={1000} disabled={!runGovernance} {...register("runMaxActive")} /></Field>
            <Field label={t("projects.runMaxOpenWorkUnits")} error={errors.runMaxOpenWorkUnits?.message}><input type="number" min={1} max={1000} disabled={!runGovernance} {...register("runMaxOpenWorkUnits")} /></Field>
          </div>
        </DisclosureSection>
        <DisclosureSection title={t("projects.securityControls")} summary={[watch("tokenGuardPolicyID") ? policies.data?.items.find((policy) => policy.id === watch("tokenGuardPolicyID"))?.name || watch("tokenGuardPolicyID") : "", watch("redactionPolicyID") ? redactionPolicies.data?.items.find((policy) => policy.id === watch("redactionPolicyID"))?.name || watch("redactionPolicyID") : "", watch("cidrs")].filter(Boolean).join(" · ") || t("projects.noBinding")} invalid={Boolean(errors.cidrs)}>
          <div className="form-grid">
            <Controller
              control={control}
              name="tokenGuardPolicyID"
              render={({ field }) => (
                <Field label={t("projects.tokenGuardPolicy")}>
                  <select {...field}>
                    <option value="">{t("projects.noBinding")}</option>
                    {tokenGuardOptions.map((option) => <option value={option.id} key={option.id}>{option.label}</option>)}
                  </select>
                </Field>
              )}
            />
            <Controller
              control={control}
              name="redactionPolicyID"
              render={({ field }) => (
                <Field label={t("projects.redactionPolicy")}>
                  <select {...field}>
                    <option value="">{t("projects.noBinding")}</option>
                    {redactionOptions.map((option) => <option value={option.id} key={option.id}>{option.label}</option>)}
                  </select>
                </Field>
              )}
            />
            <Field label={t("projects.allowedCIDR")} hint={t("projects.cidrHint")} error={errors.cidrs?.message}><textarea autoComplete="off" rows={3} placeholder={t("projects.cidrPlaceholder")} {...register("cidrs")} /></Field>
          </div>
        </DisclosureSection>
        {conflict && current && onReload && (
          <div className="notice warning has-action" role="alert">
            <div className="notice-copy">
              <strong>{t("projects.editConflict")}</strong>
              <span>{t("projects.editConflictHelp")}</span>
            </div>
            <div className="notice-action">
              <ConfirmButton
                className="button secondary"
                label={t("projects.reloadProject")}
                confirmLabel={t("projects.reloadConfirm")}
                disabled={mutation.isPending}
                onConfirm={async () => {
                  const { data } = await api.project(current.id);
                  if (data.id !== current.id || data.revision <= current.revision || (latestRevision && data.revision < latestRevision)) {
                    throw new ApiError(412, "resource revision conflict");
                  }
                  onReload(data);
                }}
              />
            </div>
          </div>
        )}
        {!conflict && mutation.isError && !stepUp.probing && <ErrorState error={mutation.error} />}
        {!conflict && current && stepUp.asked && <ReauthFields values={stepUp.values} onChange={stepUp.setValues} description={t("auth.stepUpSecurityControl")} />}
        <div className="form-actions sticky-form-actions">
          <div className="form-footer-state">
            <label className="form-footer-enable">
              <input type="checkbox" {...register("enabled")} />
              <span><strong>{t("projects.enable")}</strong>{!enabled && <small>{t("projects.disabledImpact")}</small>}</span>
            </label>
          </div>
          <button type="button" className="button ghost" disabled={mutation.isPending} data-modal-close>{t("common.cancel")}</button>
          <button className="button primary" disabled={mutation.isPending || conflict || !reauthReady}>{mutation.isPending ? t("common.working") : current ? t("projects.saveApplied") : t("projects.createSubmit")}</button>
        </div>
      </form>
    </Modal>
  );
}

function CreateKey({ project, onClose }: { project: Project; onClose: () => void }) {
  const { t } = useTranslation();
  const [name, setName] = useState("");
  const [expiresAt, setExpiresAt] = useState("");
  const [scopes, setScopes] = useState<GatewayScope[]>(["inference"]);
  const timeZone = useAccountingTimeZone();
  const [created, setCreated] = useState<CreatedGatewayKey | null>(null);
  const [acknowledged, setAcknowledged] = useState(false);
  const [copied, setCopied] = useState(false);
  const [copyFailed, setCopyFailed] = useState(false);
  const { notify } = useNotify();
  // One key per dialog: a retry after a timeout replays this token, so the server can
  // recognise the second attempt instead of issuing a key the operator never sees.
  const idempotencyKey = useRef(crypto.randomUUID());
  const queryClient = useQueryClient();
  // Minting a key asks for the same proof a deletion does: the plaintext is
  // shown once and the key outlives this session, so a stolen session that
  // could not delete anything could still leave with durable billable access.
  const [reauth, setReauth] = useState<ReauthValues>({ currentPassword: "", totpCode: "" });
  const { ready: reauthReady } = useReauthReadiness(reauth);
  const setScope = (scope: GatewayScope, checked: boolean) => {
    setScopes((current) => {
      if (scope === "discovery" && checked) {
        return Array.from(new Set([...current, "inference", "discovery"]));
      }
      if (scope === "inference" && !checked) {
        return current.filter((item) => item !== "inference" && item !== "discovery");
      }
      return checked ? Array.from(new Set([...current, scope])) : current.filter((item) => item !== scope);
    });
  };
  const mutation = useMutation({
    mutationFn: () => api.createKey(
      project.id,
      name,
      idempotencyKey.current,
      reauth,
      // Read in the accounting zone, which is the zone the key row renders the
      // expiry back in; the browser's own wall clock would have made the two
      // disagree by the offset between them.
      zonedInputToISO(expiresAt, timeZone) || undefined,
      scopes,
    ),
    onSuccess: (result) => {
      setCreated(result.data);
      queryClient.invalidateQueries({ queryKey: ["project-keys", project.id] });
      // The plaintext key stays in the dialog that can gate its own close; the
      // column only says a key now exists, and never carries the secret.
      notify({ tone: "success", title: t("projects.notifyKeyCreated"), description: name });
    },
  });
  const safelyClose = () => {
    if (created && !acknowledged) return;
    setNavigationBlocked(false);
    setCreated(null);
    onClose();
  };
  useEffect(() => {
    if (!mutation.isPending && (!created || acknowledged)) {
      setNavigationBlocked(false);
      return;
    }
    setNavigationBlocked(true, t("projects.oneTimeDescription"));
    const beforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", beforeUnload);
    return () => {
      setNavigationBlocked(false);
      window.removeEventListener("beforeunload", beforeUnload);
    };
  }, [mutation.isPending, created, acknowledged, t]);
  if (created) {
    return (
      // Closing before the acknowledgement destroys the only copy of the plaintext, so
      // the dialog reports the close control as unavailable rather than ignoring clicks.
      <Modal title={t("projects.saveKey")} closeDisabled={!acknowledged} onClose={safelyClose}>
        <div className="one-time-secret">
          <div className="notice error">
            <strong>{t("projects.oneTime")}</strong>
            <span>{t("projects.oneTimeDescription")}</span>
          </div>
          <code className="secret-value">{created.key}</code>
          <button
            className="button secondary wide"
            onClick={async () => {
              try {
                await navigator.clipboard.writeText(created.key);
                setCopied(true);
                setCopyFailed(false);
              } catch {
                // Clipboard access is denied outside a secure context. Say so instead of
                // leaving a button that silently does nothing.
                setCopyFailed(true);
              }
            }}
          >
            {copied ? t("common.copied") : t("projects.copyKey")}
          </button>
          {copyFailed && <small className="field-error" role="alert">{t("projects.copyFailed")}</small>}
          <label className="check-row">
            <input type="checkbox" checked={acknowledged} onChange={(event) => setAcknowledged(event.target.checked)} />
            <span>{t("projects.keyStored")}</span>
          </label>
          <button className="button primary wide" disabled={!acknowledged} onClick={safelyClose}>
            {t("projects.finish")}
          </button>
        </div>
      </Modal>
    );
  }
  return (
    <Modal title={t("projects.createKeyTitle")} closeDisabled={mutation.isPending} onClose={onClose}>
      <form
        onSubmit={(event) => {
          event.preventDefault();
          // Without this guard, holding Enter mints extra keys whose plaintext is never
          // shown — live credentials nobody knows exist.
          if (mutation.isPending || !reauthReady || scopes.length === 0) return;
          if (name.trim()) mutation.mutate();
        }}
      >
        <Field label={t("projects.keyName")} hint={t("projects.keyNameHint")}>
          <input autoComplete="off" data-modal-initial value={name} onChange={(event) => setName(event.target.value)} />
        </Field>
        <Field label={t("projects.keyExpiry")} hint={t("projects.keyExpiryHint")}>
          <input autoComplete="off" type="datetime-local" value={expiresAt} onChange={(event) => setExpiresAt(event.target.value)} />
        </Field>
        <GatewayKeyScopes value={scopes} onChange={setScope} disabled={mutation.isPending} />
        <ReauthFields values={reauth} onChange={setReauth} description={t("auth.stepUpMintKey")} />
        {mutation.isError && <ErrorState error={mutation.error} />}
        <div className="form-actions">
          <button type="button" className="button ghost" disabled={mutation.isPending} onClick={onClose}>{t("common.cancel")}</button>
          <button className="button primary" disabled={!name.trim() || scopes.length === 0 || !reauthReady || mutation.isPending}>{mutation.isPending ? t("common.working") : t("projects.generateKey")}</button>
        </div>
      </form>
    </Modal>
  );
}

function Policy({ label, value }: { label: string; value: string }) {
  return <div><small>{label}</small><strong>{value}</strong></div>;
}

function splitValues(value: string) {
  return value.split(/[,\n]/).map((item) => item.trim()).filter(Boolean);
}

// The server parses these with netip.ParsePrefix and rejects the whole project on the
// first bad entry. Catch it in the field so the operator sees which value is wrong.
function isCIDR(value: string) {
  const [address, bits, ...rest] = value.split("/");
  if (rest.length || !address) return false;
  const isIPv6 = address.includes(":");
  if (bits !== undefined) {
    if (!/^\d{1,3}$/.test(bits) || Number(bits) > (isIPv6 ? 128 : 32)) return false;
  }
  if (isIPv6) return /^[0-9a-fA-F:]+$/.test(address) && (address.match(/::/g) ?? []).length <= 1;
  const octets = address.split(".");
  return octets.length === 4 && octets.every((octet) => /^\d{1,3}$/.test(octet) && Number(octet) <= 255);
}
