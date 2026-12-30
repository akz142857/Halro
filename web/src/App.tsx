import { useQuery, useQueryClient } from "@tanstack/react-query";
import { lazy, Suspense, useEffect, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { api, ApiError, subscribeSessionEnd } from "./api";
import { Layout } from "./Layout";
import { GuestLanguage } from "./LanguageSelect";
import { Login } from "./Login";
import { Setup } from "./Setup";
import { ErrorBoundary, ErrorState, Loading } from "./components";
import { navigate, setNavigationBlocked, usePathname } from "./navigation";
import { applyLocale, resolveLocale, type SupportedLocale } from "./i18n";
import { applyAppearance, normalizeAppearance, resetAppearance } from "./theme";
import { adoptTimeContext, resetAccountingTimeZone } from "./timezone";

// Every page used to be imported statically, which put all eleven of them in
// the entry chunk even though a session opens one. They are reached by dynamic
// import instead, so a page's code is fetched when its path is; the bundle
// budget in web/scripts/check-bundle.mjs measures the initial graph by reading
// index.html, so a page split out this way leaves that budget by construction.
//
// Spelled out one by one rather than through a helper: lazy() keeps each
// page's own prop types this way, which matters for the one page that takes a
// prop — SettingsPage is also rendered directly for the MFA setup gate.
const DashboardPage = lazy(() => import("./pages/DashboardPage").then((module) => ({ default: module.DashboardPage })));
const DeploymentsPage = lazy(() => import("./pages/DeploymentsPage").then((module) => ({ default: module.DeploymentsPage })));
const OperationsPage = lazy(() => import("./pages/OperationsPage").then((module) => ({ default: module.OperationsPage })));
const ClusterPage = lazy(() => import("./pages/ClusterPage").then((module) => ({ default: module.ClusterPage })));
const PoliciesPage = lazy(() => import("./pages/PoliciesPage").then((module) => ({ default: module.PoliciesPage })));
const ProjectsPage = lazy(() => import("./pages/ProjectsPage").then((module) => ({ default: module.ProjectsPage })));
const ProvidersPage = lazy(() => import("./pages/ProvidersPage").then((module) => ({ default: module.ProvidersPage })));
const RoutesPage = lazy(() => import("./pages/RoutesPage").then((module) => ({ default: module.RoutesPage })));
const SettingsPage = lazy(() => import("./pages/SettingsPage").then((module) => ({ default: module.SettingsPage })));
const UsagePage = lazy(() => import("./pages/UsagePage").then((module) => ({ default: module.UsagePage })));
const RunGovernancePage = lazy(() => import("./pages/RunGovernancePage").then((module) => ({ default: module.RunGovernancePage })));
const DeveloperPage = lazy(() => import("./pages/DeveloperPage").then((module) => ({ default: module.DeveloperPage })));

export function App() {
  const [guestLocale, setGuestLocale] = useState<SupportedLocale>();
  return <GuestLanguage.Provider value={setGuestLocale}>
    <Console guestLocale={guestLocale} clearGuestLocale={setGuestLocale} />
  </GuestLanguage.Provider>;
}

function Console({ guestLocale, clearGuestLocale }: {
  guestLocale?: SupportedLocale;
  clearGuestLocale: (locale: undefined) => void;
}) {
  const { t } = useTranslation();
  const path = usePathname();
  const queryClient = useQueryClient();
  const [sessionEnd, setSessionEnd] = useState<"expired" | "logout" | null>(null);
  useEffect(() => subscribeSessionEnd((reason) => {
    // A first visit without a cookie is ordinary sign-in, not an expiry alert.
    if (!queryClient.getQueryData(["session"])) return;
    setSessionEnd(reason);
    setMFARecoveryCodesPending(false);
    setNavigationBlocked(false);
    void queryClient.cancelQueries();
    queryClient.removeQueries({ predicate: (query) => !["setup", "ui-bootstrap"].includes(String(query.queryKey[0])) });
    queryClient.getMutationCache().clear();
  }), [queryClient]);
  // Enabling the first authenticator changes the server-side session gate
  // immediately, but its recovery codes are returned only once. Keep the
  // restricted surface mounted while those codes are pending even if a focus
  // refresh observes mfa_setup_required=false before the operator saves them.
  const [mfaRecoveryCodesPending, setMFARecoveryCodesPending] = useState(false);
  const uiBootstrap = useQuery({
    queryKey: ["ui-bootstrap"],
    queryFn: api.uiBootstrap,
    staleTime: Infinity,
  });
  const setup = useQuery({
    queryKey: ["setup"],
    queryFn: api.setupStatus,
    retry: 2,
    staleTime: 10_000,
  });
  const session = useQuery({
    queryKey: ["session"],
    queryFn: api.session,
    retry: (count, error) => !(error instanceof ApiError && error.status === 401) && count < 2,
    staleTime: 60_000,
    enabled: setup.data?.setup_required === false && !sessionEnd,
  });
  const preference = session.data && !sessionEnd ? session.data.locale : guestLocale;
  const language = resolveLocale(preference, uiBootstrap.data?.default_locale);
  useEffect(() => {
    if (session.data && !sessionEnd) clearGuestLocale(undefined);
  }, [session.data, sessionEnd, clearGuestLocale]);
  useEffect(() => {
    void applyLocale(language);
  }, [language]);
  useEffect(() => {
    // Authenticated: apply the admin's server-confirmed appearance. Otherwise
    // (login, setup, unauthenticated errors) fall back to the Dark default so
    // no previous admin's preference leaks before authentication (PRD §4.3).
    if (session.data) {
      applyAppearance(normalizeAppearance(session.data.appearance));
    } else {
      resetAppearance();
    }
  }, [session.data]);
  // Every timestamp in the console renders in the server's accounting zone, so
  // it has to be known before any page draws — not just on the pages that
  // happen to fetch a dashboard. Signing out returns to the UTC default rather
  // than leaving the previous instance's zone on screen.
  const systemStatus = useQuery({
    queryKey: ["system-status"],
    queryFn: api.systemStatus,
    enabled: Boolean(session.data) && !sessionEnd,
    staleTime: 15_000,
    refetchInterval: 15_000,
    refetchOnReconnect: "always",
    refetchOnWindowFocus: "always",
    retry: false,
  });
  useEffect(() => {
    if (session.data) adoptTimeContext(systemStatus.data?.time_context);
    else resetAccountingTimeZone();
  }, [session.data, systemStatus.data]);
  useEffect(() => {
    if (!sessionEnd && session.data && path === "/admin/login") navigate(session.data.mfa_setup_required ? "/admin/settings" : "/admin");
  }, [path, session.data, sessionEnd]);
  useEffect(() => {
    if (session.data?.username && path !== "/admin/login") document.getElementById("main-content")?.focus();
  }, [path, session.data?.username]);
  if (sessionEnd) {
    return <Login expired={sessionEnd === "expired"} onSuccess={(created) => {
      queryClient.setQueryData(["session"], created);
      setSessionEnd(null);
      if (path === "/admin/login") navigate("/admin");
    }} />;
  }
  if (setup.isPending) {
    return <div className="boot"><span className="brand-mark">H</span><Loading label={t("app.checkingSetup")} /></div>;
  }
  if (setup.isError) {
    return (
      <div className="boot">
        <span className="brand-mark">H</span>
        <div className="notice error" role="alert">{t("app.setupUnavailable")}</div>
        <button className="button primary" onClick={() => setup.refetch()}>{t("common.retry")}</button>
      </div>
    );
  }
  if (setup.data.setup_required) {
    return (
      <Setup
        tokenRequired={setup.data.token_required}
        onAlreadyComplete={() => {
          queryClient.setQueryData(["setup"], { ...setup.data, setup_required: false });
          queryClient.removeQueries({ queryKey: ["session"] });
          navigate("/admin/login");
        }}
        onSuccess={(created) => {
          queryClient.setQueryData(["setup"], { ...setup.data, setup_required: false });
          queryClient.setQueryData(["session"], created);
          navigate("/admin");
        }}
      />
    );
  }
  if (session.isPending) {
    return <div className="boot"><span className="brand-mark">H</span><Loading label={t("app.checkingSession")} /></div>;
  }
  if (session.isError) {
    // A connection/server failure does not establish that the cookie expired.
    if (!(session.error instanceof ApiError && session.error.status === 401)) {
      return <div className="boot"><span className="brand-mark">H</span><ErrorState error={session.error} action={<button className="button primary" onClick={() => void session.refetch()}>{t("common.retry")}</button>} /></div>;
    }
    return (
      <Login
        onSuccess={(created) => {
          setMFARecoveryCodesPending(false);
          queryClient.setQueryData(["session"], created);
          if (path === "/admin/login" || !path.startsWith("/admin")) navigate("/admin");
        }}
      />
    );
  }
  const mfaRequired = systemStatus.error instanceof ApiError && systemStatus.error.code === "mfa_setup_required";
  const connection = systemStatus.isSuccess || mfaRequired ? "connected" : systemStatus.isError ? "unavailable" : "checking";
  if (session.data.mfa_setup_required || mfaRecoveryCodesPending) {
    return <Layout username={session.data.username} connection={connection} restricted><PageChunk><SettingsPage mfaSetupRequired onRecoveryCodesPendingChange={setMFARecoveryCodesPending} /></PageChunk></Layout>;
  }
  // Keyed by path so navigating away from a crashed page recovers on its own.
  return <Layout username={session.data.username} connection={connection}><ErrorBoundary key={path}><PageChunk><Route path={path} /></PageChunk></ErrorBoundary></Layout>;
}

// The wait for a page's own chunk. It sits inside the Layout and inside the
// error boundary, so the navigation stays on screen while the chunk arrives and
// a chunk that fails to load is caught the same way a page that throws is.
function PageChunk({ children }: { children: ReactNode }) {
  const { t } = useTranslation();
  return <Suspense fallback={<div className="page-chunk-pending"><Loading label={t("common.loading")} /></div>}>{children}</Suspense>;
}

function Route({ path }: { path: string }) {
  const { t } = useTranslation();
  if (path === "/admin" || path === "/admin/") return <DashboardPage />;
  if (path.startsWith("/admin/projects")) return <ProjectsPage />;
  if (path.startsWith("/admin/developer")) return <DeveloperPage />;
  if (path.startsWith("/admin/providers")) return <ProvidersPage />;
  if (path.startsWith("/admin/deployments")) return <DeploymentsPage />;
  if (path.startsWith("/admin/routes")) return <RoutesPage />;
  if (path.startsWith("/admin/policies") || path.startsWith("/admin/token-guard")) return <PoliciesPage />;
  if (path.startsWith("/admin/usage")) return <UsagePage />;
  if (path.startsWith("/admin/run-governance")) return <RunGovernancePage />;
  if (path.startsWith("/admin/operations") || path.startsWith("/admin/audit") || path.startsWith("/admin/alerts")) {
    return <OperationsPage />;
  }
  if (path === "/admin/cluster") return <ClusterPage />;
  if (path.startsWith("/admin/settings")) return <SettingsPage />;
  if (path.startsWith("/admin/master-key")) return <LegacyMasterKeyRedirect />;
  return (
    <section className="not-found">
      <h1>{t("app.notFound")}</h1>
      <button className="button primary" onClick={() => navigate("/admin")}>{t("app.backOverview")}</button>
    </section>
  );
}

function LegacyMasterKeyRedirect() {
  const { t } = useTranslation();
  useEffect(() => {
    // Defer until every navigation listener in the mounted shell is ready, so
    // both the route and the sidebar observe the compatibility redirect.
    const redirect = window.setTimeout(() => navigate("/admin/settings/custody"), 0);
    return () => window.clearTimeout(redirect);
  }, []);
  return <Loading label={t("common.loading")} />;
}
