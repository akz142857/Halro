import type {
  PricingClockReview,
  PricingClockConfirmation,
  AdminUser,
  AdvisorFindingCatalog,
  AuditRecord,
  AlertWebhook,
  CapabilityPreflight,
  CreatedGatewayKey,
  Credential,
  Dashboard,
  OnboardingReadiness,
  Deployment,
  GatewayKey,
  GatewayScope,
  Page,
  Project,
  Run,
  WorkUnit,
	OutcomeDefinition,
	Outcome,
	GovernanceSummary,
  Provider,
  ProviderEgressCatalog,
  RouteSuspensionCatalog,
  ProviderEgressProxy,
  ProviderCapabilities,
  InvocationTargetCatalog,
  ResolvedInvocationTarget,
  ModelCapabilityDetection,
  RedactionPolicy,
  RedactionTestResult,
  Route,
  RuntimeSettings,
  UIBootstrap,
  InstanceUISettings,
  AccountingSettings,
  UsageSettings,
  AdminPreferences,
  LocalePreference,
  Appearance,
  SupportedLocale,
  Session,
  MFAChallenge,
  MFAStatus,
  MFAEnrollment,
	MasterKeyCustody,
  SetupStatus,
  SystemStatus,
  ClusterStatus,
  ConfigurationBindings,
  ConfigurationImportPreview,
  ConfigurationImportSelection,
  ConfigurationImportResult,
  AIConfigurationPreview,
  AIConfigurationResult,
  SystemConfig,
  ModelCatalogInfo,
  TokenGuardPolicy,
  TokenGuardPreview,
  FailurePayload,
  RequestFailure,
  UsageAttempt,
  UsageRequestDetail,
  UsageSummary,
  DeploymentPriceVersion,
  DeploymentPriceProposal,
  ProviderProfilesCatalog,
} from "./types";

const API_ROOT = "/admin/api/v1";
let csrfToken = "";
let sessionGeneration = 0;
let sessionSuspended = false;
type SessionEnd = "expired" | "logout";
const sessionEndListeners = new Set<(reason: SessionEnd) => void>();

export function subscribeSessionEnd(listener: (reason: SessionEnd) => void) {
  sessionEndListeners.add(listener);
  return () => { sessionEndListeners.delete(listener); };
}

// Match the Admin session middleware, not every 401: password verification,
// MFA, step-up and forwarded Gateway responses have their own recovery paths.
export function isSessionExpiry(error: unknown): error is ApiError {
  return error instanceof ApiError && error.status === 401 && (
    error.message === "admin authentication required" ||
    error.code === "session_required" || error.code === "admin_session_required"
  );
}

function observeSessionFailure(error: ApiError, generation: number) {
  if (!isSessionExpiry(error) || generation !== sessionGeneration || sessionSuspended) return;
  endSession("expired");
}

function endSession(reason: SessionEnd) {
  sessionSuspended = true;
  csrfToken = "";
  sessionGeneration += 1;
  sessionEndListeners.forEach((listener) => listener(reason));
}

function acceptSession(session: Session) {
  sessionGeneration += 1;
  sessionSuspended = false;
  csrfToken = session.csrf_token;
}

function requireAvailableSession(path: string) {
  if (sessionSuspended && !["/session", "/session/logout", "/session/login", "/session/mfa/totp", "/session/mfa/recovery-code", "/session/mfa/challenge", "/setup/status", "/setup/admin", "/ui/bootstrap"].includes(path)) {
    throw new ApiError(401, "admin authentication required", "session_required");
  }
}

export class ApiError extends Error {
  constructor(
    public readonly status: number,
    message: string,
    public readonly code = "",
    // What the far side actually answered, when a handler forwards it. A webhook endpoint
    // that rejects a payload explains itself in its body, not in our error string.
    public readonly detail = "",
    public readonly payload: unknown = undefined,
  ) {
    super(message);
  }
}

export interface ApiResult<T> {
  data: T;
  etag: string;
}

// 100 pages of 100 records is far beyond any single instance, so reaching it
// means the cursor is misbehaving rather than that the operator has that many.
export const LIST_PAGE_CEILING = 100;

function listingIncomplete(resource: string, reason: string) {
  return new ApiError(0, `${resource} listing ${reason}`, "listing_incomplete");
}

/**
 * Every page of a listing, or an error — never a prefix.
 *
 * The console derives facts from these lists that are wrong when the list is
 * short: how many enabled routes point at a deployment, which is the reason its
 * delete button is disabled; how many deployments exist, which is printed as a
 * total. Reading one page and dropping `next_cursor` made those answers quietly
 * describe the first fifty records and present themselves as describing all of
 * them, and the server's default page size is fifty.
 *
 * So the pages are followed to the end, and the two ways that can go wrong —
 * a cursor that stops advancing, a listing that outruns the ceiling — fail
 * rather than return what has been collected so far. A truncated answer must
 * never look like a complete one.
 */
async function listAll<T>(resource: string, path: string): Promise<T[]> {
  const items: T[] = [];
  const seenCursors = new Set<string>();
  const question = path.indexOf("?");
  const pathname = question < 0 ? path : path.slice(0, question);
  const baseQuery = new URLSearchParams(question < 0 ? "" : path.slice(question + 1));
  let cursor = "";
  for (let page = 0; page < LIST_PAGE_CEILING; page++) {
    const query = new URLSearchParams(baseQuery);
    query.set("limit", "100");
    if (cursor) query.set("cursor", cursor);
    else query.delete("cursor");
    const result = await request<Page<T>>(`${pathname}?${query}`).then((value) => value.data);
    if (!Array.isArray(result?.items) || (result.next_cursor != null && typeof result.next_cursor !== "string")) {
      throw listingIncomplete(resource, "returned an invalid page");
    }
    items.push(...result.items);
    const next = result.next_cursor;
    if (!next) return items;
    if (seenCursors.has(next)) throw listingIncomplete(resource, "cursor did not advance");
    seenCursors.add(next);
    cursor = next;
  }
  throw listingIncomplete(resource, `exceeded ${LIST_PAGE_CEILING} pages`);
}

/**
 * A complete listing in the page shape its callers already read. `next_cursor`
 * is empty because there is no next page left to fetch, not because the caller
 * should ignore one.
 */
async function pageOfAll<T>(resource: string, path: string): Promise<Page<T>> {
  return { items: await listAll<T>(resource, path), next_cursor: "" };
}

async function request<T>(
  path: string,
  init: RequestInit = {},
  etag = "",
  responseType: "json" | "text" = "json",
): Promise<ApiResult<T>> {
  requireAvailableSession(path);
  const generation = sessionGeneration;
  const headers = new Headers(init.headers);
  headers.set("Accept", "application/json");
  if (init.body) headers.set("Content-Type", "application/json");
  if (csrfToken && init.method && init.method !== "GET") {
    headers.set("X-CSRF-Token", csrfToken);
  }
  if (etag) headers.set("If-Match", etag);
  const response = await fetch(`${API_ROOT}${path}`, {
    ...init,
    headers,
    credentials: "same-origin",
    cache: "no-store",
  });
  const text = await response.text();
  // Old successes are just as stale as old 401s. In particular an export,
  // one-time key or page cursor must never reach a subsequent account.
  if (generation !== sessionGeneration && path !== "/ui/bootstrap" && path !== "/setup/status") {
    throw new ApiError(response.status === 401 ? 401 : 409, "admin session changed", "session_changed");
  }
  if (response.ok && responseType === "text") {
    return { data: text as T, etag: response.headers.get("ETag") || "" };
  }
  let payload: unknown = undefined;
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      throw new ApiError(response.status, "server returned an invalid response", "invalid_response");
    }
  }
  if (!response.ok) {
    const error = payload as { error?: string; code?: string; response?: string } | undefined;
    const failure = new ApiError(
      response.status,
      error?.error || `request failed (${response.status})`,
      error?.code,
      error?.response,
      payload,
    );
    if (path !== "/session/logout") observeSessionFailure(failure, generation);
    throw failure;
  }
  return { data: payload as T, etag: response.headers.get("ETag") || "" };
}

function json(method: string, value?: unknown): RequestInit {
  return { method, body: value === undefined ? undefined : JSON.stringify(value) };
}

// Reauth is the step-up material every destructive Admin delete carries. The
// server verifies it per request rather than issuing an elevated session, so it
// travels with the call rather than being held anywhere.
export interface Reauth {
  currentPassword: string;
  totpCode: string;
}

function stepUpBody(reauth: Reauth) {
  return { current_password: reauth.currentPassword, totp_code: reauth.totpCode };
}

// Keep the bundle's original JSON bytes so JS numbers cannot round int64
// limits or prices. Parse only to verify that the file contains a single value.
function configurationImportBody(bundle: string, options: { bindings: ConfigurationBindings; selection?: ConfigurationImportSelection; plan_id?: string; accept_operator_declarations?: boolean } & Partial<ReturnType<typeof stepUpBody>>): RequestInit {
  const value: unknown = JSON.parse(bundle);
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("invalid configuration bundle");
  return { method: "POST", body: `{"bundle":${bundle},${JSON.stringify(options).slice(1)}` };
}

export const api = {
  uiBootstrap: () => request<UIBootstrap>("/ui/bootstrap").then((result) => result.data),
  setupStatus: () =>
    request<SetupStatus>("/setup/status").then((value) => value.data),
  async setupAdmin(
    username: string,
    password: string,
    passwordConfirmation: string,
    setupToken: string,
  ) {
    const result = await request<Session>(
      "/setup/admin",
      json("POST", {
        username,
        password,
        password_confirmation: passwordConfirmation,
        setup_token: setupToken,
      }),
    );
    acceptSession(result.data);
    return result.data;
  },
  async login(username: string, password: string) {
    const result = await request<Session | MFAChallenge>(
      "/session/login",
      json("POST", { username, password }),
    );
	if ("csrf_token" in result.data) acceptSession(result.data);
    return result.data;
  },
  async completeMFA(challengeToken: string, code: string) {
    const result = await request<Session>("/session/mfa/totp", json("POST", { challenge_token: challengeToken, code })); acceptSession(result.data); return result.data;
  },
  async completeMFARecovery(challengeToken: string, recoveryCode: string) {
    const result = await request<Session>("/session/mfa/recovery-code", json("POST", { challenge_token: challengeToken, recovery_code: recoveryCode })); acceptSession(result.data); return result.data;
  },
  cancelMFAChallenge: (challengeToken:string) => request<{status:string}>("/session/mfa/challenge",json("DELETE",{challenge_token:challengeToken})).then((v)=>v.data),
  mfaStatus: () => request<MFAStatus>("/security/mfa").then((v) => v.data),
  createMFAAuthenticator: (name: string, currentPassword: string, code: string) => request<MFAEnrollment>("/security/mfa/authenticators", json("POST", { name, current_password: currentPassword, code })).then((v) => v.data),
  confirmMFAAuthenticator: (id: string, code: string) => request<{status:string; recovery_codes?:string[]}>(`/security/mfa/authenticators/${encodeURIComponent(id)}/confirm`, json("POST", {code})).then((v)=>v.data),
  cancelPendingMFAAuthenticator: (id:string) => request<{status:string}>(`/security/mfa/authenticators/${encodeURIComponent(id)}/pending`,json("DELETE")).then((v)=>v.data),
  renameMFAAuthenticator: (id:string,name:string,revision:number) => request<{status:string}>(`/security/mfa/authenticators/${encodeURIComponent(id)}`,json("PATCH",{name}),`\"${revision}\"`).then((v)=>v.data),
  deleteMFAAuthenticator: (id: string, currentPassword: string, code: string) => request<{status:string}>(`/security/mfa/authenticators/${encodeURIComponent(id)}`, json("DELETE", {current_password:currentPassword,code})).then((v)=>v.data),
  regenerateMFARecoveryCodes: (currentPassword:string,code:string) => request<{recovery_codes:string[]}>("/security/mfa/recovery-codes/regenerate",json("POST",{current_password:currentPassword,code})).then((v)=>v.data),
  disableMFA: (currentPassword:string,code:string) => request<{status:string}>("/security/mfa",json("DELETE",{current_password:currentPassword,code})).then((v)=>v.data),
  async session() {
    const generation = sessionGeneration;
    const result = await request<Session>("/session");
    if (generation === sessionGeneration) csrfToken = result.data.csrf_token;
    return result.data;
  },
  listAdminUsers: () => request<{ users: AdminUser[] }>("/admin-users").then((v) => v.data.users),
  createAdminUser: (username: string, password: string, role: AdminUser["role"], currentPassword: string, totpCode: string) =>
    request<AdminUser>("/admin-users", json("POST", {
      username, password, role, current_password: currentPassword, totp_code: totpCode,
    })).then((v) => v.data),
  deleteAdminUser: (username: string, currentPassword: string, totpCode: string) =>
    request<void>(`/admin-users/${encodeURIComponent(username)}`, json("DELETE", {
      current_password: currentPassword, totp_code: totpCode,
    })).then((v) => v.data),
  async logout() {
    try {
      const result = await request<{ status: string }>("/session/logout", {
        ...json("POST"), signal: AbortSignal.timeout(10_000),
      });
      if (result.data?.status !== "logged_out") throw new ApiError(502, "sign-out not confirmed");
    } catch (error) {
      if (!isSessionExpiry(error)) throw error;
    }
    endSession("logout");
  },
  async changePassword(currentPassword: string, newPassword: string) {
    const generation = sessionGeneration;
    const result = await request<Session>(
      "/session/password",
      json("POST", { current_password: currentPassword, new_password: newPassword }),
    );
    if (generation === sessionGeneration) csrfToken = result.data.csrf_token;
    return result.data;
  },
  dashboard: () => request<Dashboard>("/dashboard").then((value) => value.data),
	onboardingReadiness: () => request<OnboardingReadiness>("/onboarding/readiness").then((value) => value.data),
	masterKeyCustody: () => request<MasterKeyCustody>("/master-key/custody").then((value) => value.data),
  systemStatus: ({ signal }: { signal?: AbortSignal } = {}) => {
    const timeout = AbortSignal.timeout(5_000);
    return request<SystemStatus>("/system/status", {
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    }).then((value) => value.data);
  },
  clusterStatus: () =>
    request<ClusterStatus>("/cluster/status").then((value) => value.data),
  systemConfig: () =>
    request<SystemConfig>("/system/config").then((value) => value.data),
  exportConfiguration: () => request<string>("/configuration/export", {}, "", "text").then((value) => value.data),
  previewConfigurationImport: (bundle: string, bindings: ConfigurationBindings, selection?: ConfigurationImportSelection) =>
    request<ConfigurationImportPreview>("/configuration/import/preview", configurationImportBody(bundle, { bindings, selection })).then((value) => value.data),
  applyConfigurationImport: (bundle: string, bindings: ConfigurationBindings, planID: string, reauth: Reauth, acceptDeclarations: boolean, selection?: ConfigurationImportSelection) =>
    request<ConfigurationImportResult>("/configuration/import", configurationImportBody(bundle, {
      bindings, selection, plan_id: planID, accept_operator_declarations: acceptDeclarations, ...stepUpBody(reauth),
    })).then((value) => value.data),

  exportConfigurationSkill: (deploymentID: string, projectID: string, locale: string) =>
    request<string>(`/skill.md?${new URLSearchParams({ deployment_id: deploymentID, project_id: projectID, locale })}`, {}, "", "text").then((value) => value.data),
  previewAIConfiguration: (plan: string) =>
    request<AIConfigurationPreview>("/configuration/ai/preview", { method: "POST", body: plan }).then((value) => value.data),
  applyAIConfiguration: (plan: string, previewID: string, reauth: Reauth) => {
    const options = JSON.stringify({ preview_id: previewID, ...stepUpBody(reauth) });
    return request<AIConfigurationResult>("/configuration/ai/apply", { method: "POST", body: `{"plan":${plan},${options.slice(1)}` }).then((value) => value.data);
  },

  /** What this build can serve: capability keys, and per profile the defaults,
   * ceiling, endpoint template and initial endpoint. Compile-time data, so it
   * never changes while a session is open — fetch it once and keep it. */
  providerProfiles: () =>
    request<ProviderProfilesCatalog>("/provider-profiles").then((value) => value.data),
  providerEgressProxies: () =>
    request<ProviderEgressCatalog>("/provider-egress-proxies").then((value) => value.data),
  // Halro's own numbers put next to each other: the attempt ceilings against
  // the widest fan-out, the attempt deadline against the request budget, what
  // the admission gate is holding, and how its refusals classified. The same
  // rules `halro doctor` runs offline, against a process that can also answer
  // the last two. Read-only, and it states rather than acts — nothing here
  // applies a change.
  advisorFindings: () =>
    request<AdvisorFindingCatalog>("/advisor-findings").then((value) => value.data),
  // What the admission gate is refusing to route to right now. Durable rows
  // carry an opaque clear handle; clearing is step-up protected and the server
  // commits its audit intent with the deletion.
  routeSuspensions: () =>
    request<RouteSuspensionCatalog>("/route-suspensions").then((value) => value.data),
  clearRouteSuspension: (scopeID: string, reauth: Reauth) =>
    request<void>(
      `/route-suspensions/${encodeURIComponent(scopeID)}`,
      json("DELETE", stepUpBody(reauth)),
    ).then((value) => value.data),
  createProviderEgressProxy: (value: object, idempotencyKey: string, reauth: Reauth) =>
    request<ProviderEgressProxy>("/provider-egress-proxies", {
      ...json("POST", { ...value, ...stepUpBody(reauth) }), headers: { "Idempotency-Key": idempotencyKey },
    }).then((result) => result.data),
  updateProviderEgressProxy: (id: string, value: object, revision: number, reauth: Reauth) =>
    request<ProviderEgressProxy>(
      `/provider-egress-proxies/${encodeURIComponent(id)}`,
      json("PUT", { ...value, ...stepUpBody(reauth) }),
      `"${revision}"`,
    ).then((result) => result.data),
  deleteProviderEgressProxy: (id: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/provider-egress-proxies/${encodeURIComponent(id)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ).then((result) => result.data),
  modelCatalog: () => request<ModelCatalogInfo>("/model-catalog").then((value) => value.data),
  refreshModelCatalog: () => request<{ status: ModelCatalogInfo["status"] }>("/model-catalog/refresh", json("POST")).then((value) => value.data),
  settings: () => request<RuntimeSettings>("/settings"),
  updateSettings: (value: unknown, revision: number) =>
    request<RuntimeSettings>("/settings", json("PUT", value), `"${revision}"`),
  uiSettings: () => request<InstanceUISettings>("/settings/ui"),
  updateUISettings: (defaultLocale: SupportedLocale, revision: number) =>
    request<InstanceUISettings>("/settings/ui", json("PUT", { default_locale: defaultLocale }), `"${revision}"`),
  usageSettings: () => request<UsageSettings>("/settings/usage"),
  updateUsageSettings: (days: number, revision: number) =>
    request<UsageSettings>("/settings/usage", json("PUT", { console_window_days: days }), `"${revision}"`),
  accountingSettings: () => request<AccountingSettings>("/settings/accounting"),
  // The reset window after a switch is a server judgement: the client must
  // never derive a period boundary of its own.
  previewAccountingTimezone: (timezone: string) =>
    request<AccountingSettings>(`/settings/accounting?preview_timezone=${encodeURIComponent(timezone)}`),
  // Scheduling a timezone change, not applying one: the server pins it to the
  // end of the period in progress so a day already being billed never moves.
  scheduleAccountingTimezone: (timezone: string, revision: number) =>
    request<AccountingSettings>("/settings/accounting", json("PUT", { timezone }), `"${revision}"`),
  cancelAccountingTimezoneChange: (revision: number) =>
    request<AccountingSettings>("/settings/accounting/pending", { method: "DELETE" }, `"${revision}"`),
  preferences: () => request<AdminPreferences>("/preferences"),
  // The complete writable preference resource must be sent so updating one
  // field never clears another (PRD §4.4). Callers pass their current confirmed
  // values for the fields they are not changing.
  updatePreferences: (preferences: { locale: LocalePreference; appearance: Appearance }, revision: number) =>
    request<AdminPreferences>("/preferences", json("PUT", preferences), `"${revision}"`),
  projects: () => pageOfAll<Project>("project", "/projects"),
  projectsPage: (query = "") =>
    request<Page<Project>>(`/projects${query}`).then((value) => value.data),
  project: (id: string) => request<Project>(`/projects/${encodeURIComponent(id)}`),
  createProject: (value: unknown, idempotencyKey: string) =>
    request<Project>("/projects", { ...json("POST", value), headers: { "Idempotency-Key": idempotencyKey } }),
  updateProject: (id: string, value: object, etag: string, reauth: Reauth) =>
    request<Project>(`/projects/${encodeURIComponent(id)}`, json("PUT", { ...value, ...stepUpBody(reauth) }), etag),
  deleteProject: (id: string, etag: string, reauth: Reauth) =>
    request<void>(`/projects/${encodeURIComponent(id)}`, json("DELETE", stepUpBody(reauth)), etag),
  unblockProject: (id: string, reauth: Reauth) =>
    request<{ status: "unblocked"; subjects: number }>(
      `/projects/${encodeURIComponent(id)}/unblock`,
      json("POST", stepUpBody(reauth)),
    ).then((value) => value.data),
  keys: (projectID: string) =>
    pageOfAll<GatewayKey>("Gateway Key", `/projects/${encodeURIComponent(projectID)}/keys`),
  keysPage: (projectID: string, query = "") =>
    request<Page<GatewayKey>>(`/projects/${encodeURIComponent(projectID)}/keys${query}`)
      .then((value) => value.data),
  // The plaintext is returned once and never again, so a retried create must carry the
  // same idempotency key: the server then refuses to mint a second unaccounted credential.
  createKey: (projectID: string, name: string, idempotencyKey: string, reauth: Reauth, expiresAt?: string, scopes?: GatewayScope[]) =>
    request<CreatedGatewayKey>(
      `/projects/${encodeURIComponent(projectID)}/keys`,
      {
        ...json("POST", { name, ...stepUpBody(reauth), ...(expiresAt ? { expires_at: expiresAt } : {}), ...(scopes ? { scopes } : {}) }),
        headers: { "Idempotency-Key": idempotencyKey },
      },
    ),
  updateKey: (
    projectID: string,
    keyID: string,
    value: { name: string; enabled: boolean; expires_at?: string; scopes?: GatewayScope[] },
    revision: number,
    reauth: Reauth,
  ) =>
    request<GatewayKey>(
      `/projects/${encodeURIComponent(projectID)}/keys/${encodeURIComponent(keyID)}`,
      json("PUT", { ...value, ...stepUpBody(reauth) }),
      `"${revision}"`,
    ),
  deleteKey: (projectID: string, keyID: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/projects/${encodeURIComponent(projectID)}/keys/${encodeURIComponent(keyID)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ),
  credentials: () => pageOfAll<Credential>("credential", "/credentials"),
  createCredential: (value: unknown) =>
    request<Credential>("/credentials", json("POST", value)),
  // Replacing credential material carries step-up for the same reason deleting
  // it does: the server applies one criterion to both, so this client sends one
  // shape.
  rotateCredential: (id: string, value: object, revision: number, reauth: Reauth) =>
    request<Credential>(
      `/credentials/${encodeURIComponent(id)}`,
      json("PUT", { ...value, ...stepUpBody(reauth) }),
      `"${revision}"`,
    ),
  deleteCredential: (id: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/credentials/${encodeURIComponent(id)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ),
  providers: () => pageOfAll<Provider>("provider", "/providers"),
  // Reading the cached catalog is a GET. The two calls below reach the provider
  // with the operator's credential, so they are POSTs and carry the CSRF token
  // this client only attaches to non-GET requests.
  invocationTargets: (id: string, bindingID = "") => {
    const suffix = bindingID ? `?binding_id=${encodeURIComponent(bindingID)}` : "";
    return request<InvocationTargetCatalog>(`/providers/${encodeURIComponent(id)}/invocation-targets${suffix}`).then((value) => value.data);
  },
  refreshInvocationTargets: (id: string, bindingID = "") => {
    const suffix = bindingID ? `?binding_id=${encodeURIComponent(bindingID)}` : "";
    return request<InvocationTargetCatalog>(`/providers/${encodeURIComponent(id)}/invocation-targets${suffix}`, { method: "POST" }).then((value) => value.data);
  },
  resolveInvocationTarget: (providerID: string, targetID: string, options: { targetKind: string; canonicalModelRef?: string; region?: string; bindingID?: string }) => {
    const query = new URLSearchParams({ target_kind: options.targetKind });
    if (options.canonicalModelRef) query.set("canonical_model_ref", options.canonicalModelRef);
    if (options.region) query.set("region", options.region);
    if (options.bindingID) query.set("binding_id", options.bindingID);
    return request<ResolvedInvocationTarget>(
      `/providers/${encodeURIComponent(providerID)}/invocation-targets/${encodeURIComponent(targetID)}/resolution?${query.toString()}`,
      { method: "POST" },
    ).then((value) => value.data);
  },
  // Detection spends the operator's Provider credential upstream and writes the
  // capability evidence a Deployment can adopt, so it carries step-up too.
  createModelCapabilityDetection: (providerID: string, value: object, idempotencyKey: string, reauth: Reauth) =>
    request<ModelCapabilityDetection>(`/providers/${encodeURIComponent(providerID)}/model-capability-detections`, {
      ...json("POST", { ...value, ...stepUpBody(reauth) }), headers: { "Idempotency-Key": idempotencyKey },
    }).then((result) => result.data),
  modelCapabilityDetection: (id: string) =>
    request<ModelCapabilityDetection>(`/model-capability-detections/${encodeURIComponent(id)}`).then((result) => result.data),
  cancelModelCapabilityDetection: (id: string, revision: number) =>
    request<ModelCapabilityDetection>(`/model-capability-detections/${encodeURIComponent(id)}`, json("DELETE"), `"${revision}"`).then((result) => result.data),
  createProvider: (value: object, idempotencyKey: string, reauth: Reauth = { currentPassword: "", totpCode: "" }) =>
    request<Provider>("/providers", { ...json("POST", { ...value, ...stepUpBody(reauth) }), headers: { "Idempotency-Key": idempotencyKey } }),
  updateProvider: (id: string, value: object, revision: number, reauth: Reauth = { currentPassword: "", totpCode: "" }) =>
    request<Provider>(
      `/providers/${encodeURIComponent(id)}`,
      json("PUT", { ...value, ...stepUpBody(reauth) }),
      `"${revision}"`,
    ),
  testProvider: (id: string, bindingID?: string, deploymentID?: string) => {
    const query = new URLSearchParams();
    if (bindingID) query.set("binding_id", bindingID);
    if (deploymentID) query.set("deployment_id", deploymentID);
    const encoded = query.toString();
    return request<{ status: "healthy"; latency_ms: number; tested_at: string; revision: number; healthy_targets: number; total_targets: number; runtime_id?: string; egress_mode?: "direct" | "proxy"; proxy_stage?: string; proxy_status?: number }>(
      `/providers/${encodeURIComponent(id)}/test${encoded ? `?${encoded}` : ""}`,
      json("POST"),
    ).then((value) => value.data);
  },
  deleteProvider: (id: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/providers/${encodeURIComponent(id)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ),
  deployments: () => pageOfAll<Deployment>("deployment", "/deployments"),
  developerConfig: () =>
    request<{ gateway_base_url: string; enabled?: boolean; max_request_bytes?: number }>("/developer/config").then((value) => value.data),
  developerExecute: (endpoint: string, gatewayKey: string, value: unknown, streaming: boolean, signal: AbortSignal) => {
    requireAvailableSession("/developer/execute");
    const generation = sessionGeneration;
    const headers = new Headers({
      "Accept": streaming ? "text/event-stream" : "application/json",
      "Authorization": `Bearer ${gatewayKey}`,
      "Content-Type": "application/json",
    });
    if (csrfToken) headers.set("X-CSRF-Token", csrfToken);
    return fetch(`${API_ROOT}/developer/execute/${encodeURIComponent(endpoint)}`, {
      method: "POST",
      body: JSON.stringify(value),
      headers,
      credentials: "same-origin",
      cache: "no-store",
      signal,
    }).then(async (response) => {
      if (generation !== sessionGeneration) {
        void response.body?.cancel().catch(() => {});
        throw new ApiError(409, "admin session changed", "session_changed");
      }
      if (response.status === 401) {
        const payload = await response.clone().json().catch(() => undefined);
        if (typeof payload?.error === "string") observeSessionFailure(new ApiError(401, payload.error, payload.code), generation);
      }
      return response;
    });
  },
  createDeployment: (value: unknown, idempotencyKey: string) =>
    request<Deployment>("/deployments", { ...json("POST", value), headers: { "Idempotency-Key": idempotencyKey } }),
  updateDeployment: (id: string, value: unknown, revision: number) =>
    request<Deployment>(
      `/deployments/${encodeURIComponent(id)}`,
      json("PUT", value),
      `"${revision}"`,
    ),
  deleteDeployment: (id: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/deployments/${encodeURIComponent(id)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ),
  testDeployment: (id: string) =>
    request<{ status: "healthy"; latency_ms: number; tested_at: string; revision: number }>(
      `/deployments/${encodeURIComponent(id)}/test`,
      json("POST"),
    ).then((value) => value.data),
  /** Asks which routes a proposed capability set would strand, before saving it.
   * Writes nothing, so it carries no revision precondition. */
  preflightDeploymentCapabilities: (id: string, capabilities: ProviderCapabilities) =>
    request<CapabilityPreflight>(
      `/deployments/${encodeURIComponent(id)}/capabilities/preflight`,
      json("POST", { capabilities }),
    ).then((value) => value.data),
  deploymentPrices: (id: string) => request<Page<DeploymentPriceVersion>>(`/deployments/${encodeURIComponent(id)}/prices`).then((value) => value.data),
  createDeploymentPrice: (id: string, value: unknown, idempotencyKey: string) =>
    request<DeploymentPriceVersion>(`/deployments/${encodeURIComponent(id)}/prices`, { ...json("POST", value), headers: { "Idempotency-Key": idempotencyKey } }).then((result) => result.data),
  cancelDeploymentPrice: (deploymentID: string, priceID: string, revision: number) =>
    request<DeploymentPriceVersion>(`/deployments/${encodeURIComponent(deploymentID)}/prices/${encodeURIComponent(priceID)}/cancel`, json("POST"), `"${revision}"`).then((result) => result.data),
  reviewClockDeploymentPricing: (id: string) => request<PricingClockReview>(`/deployments/${encodeURIComponent(id)}/prices/clock-confirm`).then((result) => result.data),
  confirmClockDeploymentPricing: (id: string, confirmation: PricingClockConfirmation, reauth: Reauth) => request<{ deployment_id: string; pricing_quarantine: false }>(`/deployments/${encodeURIComponent(id)}/prices/clock-confirm`, json("POST", { confirmation, ...stepUpBody(reauth) })).then((result) => result.data),
	confirmRestoredDeploymentPricing: (deploymentID: string, value: unknown) => request<{ deployment_id: string; pricing_quarantine: false }>(`/deployments/${encodeURIComponent(deploymentID)}/prices/restore-confirm`, json("POST", value)).then((result) => result.data),
  deploymentPriceProposals: (id: string) => request<Page<DeploymentPriceProposal>>(`/deployments/${encodeURIComponent(id)}/price-proposals`).then((value) => value.data),
  createDeploymentPriceProposal: (id: string, value: unknown, idempotencyKey: string) =>
    request<DeploymentPriceProposal>(`/deployments/${encodeURIComponent(id)}/price-proposals`, { ...json("POST", value), headers: { "Idempotency-Key": idempotencyKey } }).then((result) => result.data),
  adoptDeploymentPriceProposal: (deploymentID: string, proposalID: string, revision: number, value: unknown) =>
    request<{ proposal: DeploymentPriceProposal; price_version: DeploymentPriceVersion }>(`/deployments/${encodeURIComponent(deploymentID)}/price-proposals/${encodeURIComponent(proposalID)}/adopt`, json("POST", value), `"${revision}"`).then((result) => result.data),
  rejectDeploymentPriceProposal: (deploymentID: string, proposalID: string, revision: number) =>
    request<DeploymentPriceProposal>(`/deployments/${encodeURIComponent(deploymentID)}/price-proposals/${encodeURIComponent(proposalID)}/reject`, json("POST"), `"${revision}"`).then((result) => result.data),
  routes: () => pageOfAll<Route>("route", "/routes"),
  // The caller builds a project's model authorization list out of this, so a
  // truncated answer must never look like a complete one. A cursor that stops
  // advancing, or a listing that outruns the page ceiling, fails closed rather
  // than returning a prefix the caller cannot tell apart from the whole list.
  createRoute: (value: unknown, idempotencyKey: string) =>
    request<Route>("/routes", { ...json("POST", value), headers: { "Idempotency-Key": idempotencyKey } }),
  updateRoute: (id: string, value: unknown, revision: number) =>
    request<Route>(
      `/routes/${encodeURIComponent(id)}`,
      json("PUT", value),
      `"${revision}"`,
    ),
  deleteRoute: (id: string, revision: number, reauth: Reauth) =>
    request<void>(`/routes/${encodeURIComponent(id)}`, json("DELETE", stepUpBody(reauth)), `"${revision}"`),
  testRoute: (id: string) =>
    request<{ status: "healthy"; latency_ms: number; tested_at: string; revision: number }>(
      `/routes/${encodeURIComponent(id)}/test`,
      json("POST"),
    ).then((value) => value.data),
  usageSummary: (query = "") =>
    request<UsageSummary>(`/usage/summary${query}`).then((value) => value.data),
  usage: (query = "") =>
    request<Page<UsageAttempt>>(`/usage${query}`).then((value) => value.data),
  // Run Governance needs the complete attempt chain for one Run. The Usage
  // endpoint caps pages at 100, so follow its cursor instead of asking for an
  // invalid oversized page or presenting the first page as the whole Run.
  usageAll: (query = "") =>
    pageOfAll<UsageAttempt>("Usage attempt", `/usage${query}`),
  workUnits: (query = "") =>
    pageOfAll<WorkUnit>("Work Unit", `/run-governance/work-units${query}`),
  workUnit: (id: string) =>
    request<WorkUnit>(`/run-governance/work-units/${encodeURIComponent(id)}`).then((value) => value.data),
  runs: (query = "") =>
    pageOfAll<Run>("Run", `/run-governance/runs${query}`),
  run: (id: string) =>
    request<Run>(`/run-governance/runs/${encodeURIComponent(id)}`).then((value) => value.data),
  outcomeDefinitions: (projectID: string) =>
    pageOfAll<OutcomeDefinition>("Outcome definition", `/projects/${encodeURIComponent(projectID)}/outcome-definitions`),
  createOutcomeDefinition: (projectID: string, revision: number, value: unknown) =>
    request<OutcomeDefinition>(`/projects/${encodeURIComponent(projectID)}/outcome-definitions`, json("POST", value), `"${revision}"`).then((result) => result.data),
  createOutcomeDefinitionVersion: (projectID: string, definitionID: string, revision: number, value: unknown) =>
    request<OutcomeDefinition>(`/projects/${encodeURIComponent(projectID)}/outcome-definitions/${encodeURIComponent(definitionID)}/versions`, json("POST", value), `"${revision}"`).then((result) => result.data),
  outcomes: (query = "") => pageOfAll<Outcome>("Outcome", `/governance/outcomes${query}`),
  governanceSummary: (query: string) => request<GovernanceSummary>(`/governance/summary${query}`).then((value) => value.data),
  usageFailures: (query = "") =>
    request<Page<RequestFailure>>(`/usage/failures${query}`).then((value) => value.data),
  usageFailurePayload: (requestID: string) =>
    request<FailurePayload>(`/usage/failures/${encodeURIComponent(requestID)}/payload`).then((value) => value.data),
  usageRequest: (requestID: string) =>
    request<UsageRequestDetail>(`/usage/requests/${encodeURIComponent(requestID)}`).then((value) => value.data),
  audit: (query = "") => request<Page<AuditRecord>>(`/audit${query}`).then((value) => value.data),
  tokenGuardPolicies: () => pageOfAll<TokenGuardPolicy>("token guard policy", "/token-guard-policies"),
  tokenGuardPoliciesPage: (query = "") =>
    request<Page<TokenGuardPolicy>>(`/token-guard-policies${query}`).then((value) => value.data),
  createTokenGuardPolicy: (value: unknown) =>
    request<TokenGuardPolicy>("/token-guard-policies", json("POST", value)),
  // An edit can switch a policy off or raise it to unlimited, which is the same
  // loss of enforcement as deleting it; the server asks for step-up on both.
  updateTokenGuardPolicy: (id: string, value: object, revision: number, reauth: Reauth) =>
    request<TokenGuardPolicy>(
      `/token-guard-policies/${encodeURIComponent(id)}`,
      json("PUT", { ...value, ...stepUpBody(reauth) }),
      `"${revision}"`,
    ),
  deleteTokenGuardPolicy: (id: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/token-guard-policies/${encodeURIComponent(id)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ),
  previewTokenGuardPolicy: (id: string, value: unknown) =>
    request<TokenGuardPreview>(
      `/token-guard-policies/${encodeURIComponent(id)}/test`,
      json("POST", value),
    ).then((result) => result.data),
  redactionPolicies: () => pageOfAll<RedactionPolicy>("redaction policy", "/redaction-policies"),
  redactionPoliciesPage: (query = "") =>
    request<Page<RedactionPolicy>>(`/redaction-policies${query}`).then((value) => value.data),
  createRedactionPolicy: (value: unknown) =>
    request<RedactionPolicy>("/redaction-policies", json("POST", value)),
  // Same criterion: a policy edited down to no rules stops redacting without
  // being deleted.
  updateRedactionPolicy: (id: string, value: object, revision: number, reauth: Reauth) =>
    request<RedactionPolicy>(
      `/redaction-policies/${encodeURIComponent(id)}`,
      json("PUT", { ...value, ...stepUpBody(reauth) }),
      `"${revision}"`,
    ),
  deleteRedactionPolicy: (id: string, revision: number, reauth: Reauth) =>
    request<void>(
      `/redaction-policies/${encodeURIComponent(id)}`,
      json("DELETE", stepUpBody(reauth)),
      `"${revision}"`,
    ),
  testRedactionPolicy: (id: string, value: unknown) =>
    request<RedactionTestResult>(
      `/redaction-policies/${encodeURIComponent(id)}/test`,
      json("POST", value),
    ).then((result) => result.data),
  alerts: () => request<Page<AlertWebhook>>("/alerts").then((value) => value.data),
  alertsPage: (query = "") =>
    request<Page<AlertWebhook>>(`/alerts${query}`).then((value) => value.data),
  createAlert: (value: unknown) =>
    request<AlertWebhook>("/alerts", json("POST", value)),
  updateAlert: (id: string, value: unknown, revision: number) =>
    request<AlertWebhook>(
      `/alerts/${encodeURIComponent(id)}`,
      json("PUT", value),
      `"${revision}"`,
    ),
  deleteAlert: (id: string, revision: number, reauth: Reauth) =>
    request<void>(`/alerts/${encodeURIComponent(id)}`, json("DELETE", stepUpBody(reauth)), `"${revision}"`),
  testAlert: (id: string) =>
    request<{ status: string; latency_ms: number; status_code: number; response: string }>(
      `/alerts/${encodeURIComponent(id)}/test`,
      json("POST"),
    ).then((result) => result.data),
};

export function clearSensitiveClientState() {
  csrfToken = "";
  sessionGeneration += 1;
  sessionSuspended = false;
}
