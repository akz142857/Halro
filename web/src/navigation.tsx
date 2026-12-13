import { useEffect, useState, type MouseEvent, type ReactNode } from "react";

const navigationEvent = "halro:navigate";
export const navigationConfirmationEvent = "halro:navigation-confirm";
let navigationBlocked = false;
let blockedPath = "";
let blockedMessage = "";

export function setNavigationBlocked(blocked: boolean, message = "") {
  navigationBlocked = blocked;
  blockedPath = blocked ? window.location.pathname + window.location.search : "";
  blockedMessage = blocked ? message : "";
}

export type NavigationConfirmation = { message: string; onConfirm: () => void };

export function confirmNavigation(onConfirm: () => void = () => {}) {
  if (!navigationBlocked) return true;
  window.dispatchEvent(new CustomEvent<NavigationConfirmation>(navigationConfirmationEvent, {
    detail: { message: blockedMessage, onConfirm },
  }));
  return false;
}

export function navigate(path: string, options: { replace?: boolean } = {}) {
  const commit = () => {
    // Compared against the query too, not the path alone. Several destinations carry
    // their subject in the query — a request ID, a project — so comparing only the
    // path made "go to this page filtered differently" a no-op whenever the reader
    // was already on that page, including clearing a filter back to the plain list.
    if (window.location.pathname + window.location.search === path) return;
    setNavigationBlocked(false);
    window.history[options.replace ? "replaceState" : "pushState"]({}, "", path);
    window.dispatchEvent(new Event(navigationEvent));
  };
  if (!confirmNavigation(commit)) return;
  commit();
}

export function useNavigationLocation() {
  const current = () => window.location.pathname + window.location.search;
  const [location, setLocation] = useState(current);
  useEffect(() => {
    const update = () => {
      if (navigationBlocked && blockedPath && current() !== blockedPath) {
        const target = current();
        window.history.pushState({}, "", blockedPath);
        setLocation(blockedPath);
        confirmNavigation(() => {
          setNavigationBlocked(false);
          window.history.pushState({}, "", target);
          window.dispatchEvent(new Event(navigationEvent));
        });
        return;
      }
      setLocation(current());
    };
    window.addEventListener("popstate", update);
    window.addEventListener(navigationEvent, update);
    return () => {
      window.removeEventListener("popstate", update);
      window.removeEventListener(navigationEvent, update);
    };
  }, []);
  return location;
}

export function usePathname() {
  return useNavigationLocation().split("?", 1)[0];
}

export function Link({
  href,
  children,
  className,
  ariaCurrent,
  "aria-label": ariaLabel,
}: {
  href: string;
  children: ReactNode;
  className?: string;
  ariaCurrent?: "page";
  "aria-label"?: string;
}) {
  const onClick = (event: MouseEvent<HTMLAnchorElement>) => {
    if (
      event.button !== 0 ||
      event.metaKey ||
      event.ctrlKey ||
      event.shiftKey ||
      event.altKey
    ) return;
    event.preventDefault();
    navigate(href);
  };
  return <a href={href} onClick={onClick} className={className} aria-current={ariaCurrent} aria-label={ariaLabel}>{children}</a>;
}
