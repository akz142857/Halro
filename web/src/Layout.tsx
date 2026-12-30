import { LanguageNotice } from "./LanguageSelect";
import { isComposing } from "./keyboard";
import { api } from "./api";
import { Modal } from "./components";
import { confirmNavigation, Link, navigate, navigationConfirmationEvent, setNavigationBlocked, usePathname, type NavigationConfirmation } from "./navigation";
import { useIsReadOnly } from "./session";
import { resetAppearance } from "./theme";
import { useAccountingTimeZone } from "./timezone";
import { Fragment, useEffect, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

const navigation = [
  ["/admin", "overview", "M3 3h18v18H3zM8 8h8M8 12h5M8 16h7"],
  ["/admin/providers", "providers", "M12 3v4M6.5 5.5l2.8 2.8M17.5 5.5l-2.8 2.8M5 12h4m6 0h4M8 17h8v4H8z"],
  ["/admin/deployments", "deployments", "M12 3 4 7v10l8 4 8-4V7zM4 7l8 4 8-4M12 11v10"],
  ["/admin/routes", "routes", "M5 5h6a4 4 0 0 1 4 4v10M11 19h8M16 16l3 3-3 3"],
  ["/admin/policies", "policies", "M12 3 5 6v5c0 4.8 2.9 8.2 7 10 4.1-1.8 7-5.2 7-10V6zM9 12l2 2 4-4"],
  ["/admin/projects", "projects", "M4 6h16v13H4zM8 6V4h8v2M8 11h8M8 15h5"],
  ["/admin/developer", "developer", "M8 8 4 12l4 4M16 8l4 4-4 4M14 5l-4 14"],
  ["/admin/usage", "usage", "M4 19V9M10 19V5M16 19v-7M22 19H2"],
  ["/admin/run-governance", "runGovernance", "M4 7h7v5H4zM13 12h7v5h-7zM7 12v5h4M16 7v5"],
  ["/admin/operations", "operations", "M12 3v3M12 18v3M3 12h3M18 12h3M5.6 5.6l2.1 2.1M16.3 16.3l2.1 2.1M18.4 5.6l-2.1 2.1M7.7 16.3l-2.1 2.1M12 9a3 3 0 1 0 0 6 3 3 0 0 0 0-6z"],
  ["/admin/cluster", "cluster", "M12 3 4 7v10l8 4 8-4V7zM4 7l8 4 8-4M12 11v10M8 13h8"],
  ["/admin/settings", "settings", "M4 6h6m4 0h6M10 3v6M4 12h10m4 0h2M14 9v6M4 18h3m4 0h9M7 15v6"],
] as const;

function NavIcon({ path }: { path: string }) {
  return <span className="nav-code" aria-hidden="true"><svg viewBox="0 0 24 24"><path d={path} /></svg></span>;
}

function LogoutIcon() {
  return <svg aria-hidden="true" viewBox="0 0 24 24"><path d="M10 5H5v14h5M14 8l4 4-4 4M8 12h10" /></svg>;
}

export function Layout({
  username,
  children,
  connection = "checking",
  restricted = false,
}: {
  username: string;
  children: ReactNode;
  connection?: "checking" | "connected" | "unavailable";
  restricted?: boolean;
}) {
  const { t } = useTranslation();
  const path = usePathname();
  const timeZone = useAccountingTimeZone();
  const readOnly = useIsReadOnly();
  const accountRef = useRef<HTMLElement>(null);
  const accountTriggerRef = useRef<HTMLButtonElement>(null);
  const [accountOpen, setAccountOpen] = useState(false);
  const [logoutFailed, setLogoutFailed] = useState(false);
  const [loggingOut, setLoggingOut] = useState(false);
  const [online, setOnline] = useState(() => (typeof navigator === "undefined" ? true : navigator.onLine));
  useEffect(() => {
    const onOnline = () => setOnline(true);
    const onOffline = () => setOnline(false);
    window.addEventListener("online", onOnline);
    window.addEventListener("offline", onOffline);
    return () => {
      window.removeEventListener("online", onOnline);
      window.removeEventListener("offline", onOffline);
    };
  }, []);
  const menuTrigger = useRef<HTMLButtonElement>(null);
  const [mobileNavigationOpen, setMobileNavigationOpen] = useState(false);
  const connectionLabel = !online ? "navigation.gatewayOffline"
    : connection === "connected" ? "navigation.gatewayOnline"
    : connection === "unavailable" ? "navigation.gatewayUnavailable"
    : "navigation.gatewayChecking";
  const [navigationConfirmation, setNavigationConfirmation] = useState<NavigationConfirmation | null>(null);
  useEffect(() => {
    const receiveConfirmation = (event: Event) => setNavigationConfirmation((event as CustomEvent<NavigationConfirmation>).detail);
    window.addEventListener(navigationConfirmationEvent, receiveConfirmation);
    return () => window.removeEventListener(navigationConfirmationEvent, receiveConfirmation);
  }, []);
  useEffect(() => { setMobileNavigationOpen(false); setAccountOpen(false); }, [path]);
  useEffect(() => {
    if (!accountOpen && !mobileNavigationOpen) return;
    const dismissOutside = (event: Event) => {
      if (event.target instanceof Node && !accountRef.current?.contains(event.target)) setAccountOpen(false);
    };
    const dismissEscape = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented || isComposing(event) || document.querySelector(".modal-backdrop")) return;
      if (accountOpen) {
        setAccountOpen(false);
        accountTriggerRef.current?.focus();
      } else {
        setMobileNavigationOpen(false);
        menuTrigger.current?.focus();
      }
    };
    document.addEventListener("pointerdown", dismissOutside);
    document.addEventListener("focusin", dismissOutside);
    document.addEventListener("keydown", dismissEscape);
    return () => {
      document.removeEventListener("pointerdown", dismissOutside);
      document.removeEventListener("focusin", dismissOutside);
      document.removeEventListener("keydown", dismissEscape);
    };
  }, [accountOpen, mobileNavigationOpen]);
  const completeLogout = async () => {
    if (loggingOut) return;
    setLoggingOut(true);
    try {
      await api.logout();
    } catch {
      setLoggingOut(false);
      setLogoutFailed(true);
      return;
    }
    resetAppearance();
    setNavigationBlocked(false);
    navigate("/admin/login", { replace: true });
  };
  const logout = () => {
    // Dialogs must return focus to a control that survives closing the panel.
    accountTriggerRef.current?.focus();
    setAccountOpen(false);
    if (!confirmNavigation(() => { void completeLogout(); })) return;
    void completeLogout();
  };
  return (
    <div className="shell">
      <a className="skip-link" href="#main-content">{t("navigation.skip")}</a>
      <aside className={`sidebar${mobileNavigationOpen ? " mobile-open" : ""}`}>
        <div className="sidebar-header">
          <Link href="/admin" className="brand" aria-label={`Halro ${t("navigation.overview")}`}>
            <span className="brand-mark">H</span>
            <span>
              <strong>HALRO</strong>
            </span>
          </Link>
          <button type="button" className="mobile-navigation-toggle" ref={menuTrigger} aria-controls="primary-navigation" aria-expanded={mobileNavigationOpen} onClick={() => { setMobileNavigationOpen((open) => !open); setAccountOpen(false); }}>
            <span>{mobileNavigationOpen ? t("navigation.closeMenu") : t("navigation.openMenu")}</span>
            <span aria-hidden="true">{mobileNavigationOpen ? "×" : "☰"}</span>
          </button>
        </div>
        <nav id="primary-navigation" aria-label={t("navigation.label")}>
          {navigation.filter(([href]) => !restricted || href === "/admin/settings").map(([href, key, icon]) => {
            const active = href === "/admin"
              ? path === href || path === "/admin/"
              : path === href || path.startsWith(`${href}/`);
            return (
              <Fragment key={href}>
              {!restricted && ["/admin/providers", "/admin/usage", "/admin/cluster"].includes(href) && <div className="navigation-section-label">{t(href === "/admin/providers" ? "listControls.config" : href === "/admin/usage" ? "listControls.activity" : "listControls.system")}</div>}
              <Link href={href} className={active ? "active" : ""} ariaCurrent={active ? "page" : undefined}>
                <NavIcon path={icon} />
                <span><strong>{t(`navigation.${key}`)}</strong></span>
              </Link>
              </Fragment>
            );
          })}
        </nav>
        <footer className="account-footer" ref={accountRef}>
          <button type="button" className="account-trigger" ref={accountTriggerRef} aria-expanded={accountOpen} aria-controls="account-panel" onClick={() => setAccountOpen((open) => !open)}>
            <span className="account-avatar" aria-hidden="true">{username.slice(0, 1).toUpperCase()}</span>
            <span className="account-copy"><strong title={username}>{username}</strong><small>{readOnly ? t("navigation.readOnlyAdmin") : t("navigation.localAdmin")}</small></span>
            <svg className="account-chevron" viewBox="0 0 24 24" aria-hidden="true"><path d={accountOpen ? "m7 9 5 5 5-5" : "m7 15 5-5 5 5"} /></svg>
          </button>
          {accountOpen && <div className="account-panel" id="account-panel" role="region" aria-label={t("navigation.accountActions")}>
            <div className="account-panel-identity"><small>{readOnly ? t("navigation.readOnlyAdmin") : t("navigation.localAdmin")}</small><strong>{username}</strong></div>
            <Link href="/admin/settings/general" className="account-action">{t("navigation.settings")}</Link>
            <button type="button" className="account-action account-logout" onClick={logout} disabled={loggingOut}>
              <span>{loggingOut ? t("navigation.loggingOut") : t("navigation.logout")}</span><LogoutIcon />
            </button>
          </div>}
        </footer>
      </aside>
      <main className="main" id="main-content" tabIndex={-1}>
        <div className="topline">
          <span aria-live="polite">
            {(!online || connection !== "checking") && <i className={online && connection === "connected" ? "pulse" : "status-dot bad"} aria-hidden="true" />}
            {t(connectionLabel)}
          </span>
          {/* Every figure in the console is measured against this zone, so it
              belongs where it is always visible rather than on the one page
              that happens to report a daily total. */}
          <span>{t("navigation.timeZoneLabel")}<span className="topline-timezone">{timeZone}</span></span>
        </div>
        {/* Stated once, where it is always visible. A read-only admin who is
            not told will read every disabled control as a broken console. */}
        <LanguageNotice />
        {readOnly ? <div className="notice info" role="status">{t("navigation.readOnlyNotice")}</div> : null}
        {children}
      </main>
      {logoutFailed && (
        <Modal title={t("navigation.logoutFailed")} onClose={() => setLogoutFailed(false)} closeDisabled={loggingOut} dangerous describedBy="logout-failed-description">
          <div className="confirmation-dialog">
            <p id="logout-failed-description">{t("navigation.logoutUnconfirmed")}</p>
            <div className="form-actions">
              <button type="button" className="button ghost" disabled={loggingOut} onClick={() => setLogoutFailed(false)}>{t("common.cancel")}</button>
              <button type="button" className="button primary" data-modal-initial disabled={loggingOut} onClick={() => void completeLogout()}>{loggingOut ? t("navigation.loggingOut") : t("common.retry")}</button>
            </div>
          </div>
        </Modal>
      )}
      {navigationConfirmation ? (
        <Modal title={t("navigation.leavePageTitle")} onClose={() => setNavigationConfirmation(null)} dangerous describedBy="navigation-leave-description">
          <div className="confirmation-dialog">
            <p id="navigation-leave-description">{navigationConfirmation.message}</p>
            <div className="form-actions">
              <button type="button" className="button ghost" data-modal-initial onClick={() => setNavigationConfirmation(null)}>{t("navigation.stayOnPage")}</button>
              <button type="button" className="button danger" onClick={() => {
                const action = navigationConfirmation.onConfirm;
                setNavigationConfirmation(null);
                action();
              }}>{t("navigation.leavePage")}</button>
            </div>
          </div>
        </Modal>
      ) : null}
    </div>
  );
}
