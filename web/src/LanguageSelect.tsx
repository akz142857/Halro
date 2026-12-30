import { createContext, useContext, useSyncExternalStore } from "react";
import { useTranslation } from "react-i18next";
import { applyLocale, failedLocale, subscribeLocaleFailure, supportedLocale, type SupportedLocale } from "./i18n";

export const GuestLanguage = createContext<(locale: SupportedLocale) => void>(applyLocale);

export function LanguageSelect({ compact = false }: { compact?: boolean }) {
  const { t, i18n } = useTranslation();
  const choose = useContext(GuestLanguage);
  const value = supportedLocale(i18n.resolvedLanguage) || "zh-CN";
  return (
    <label className={`language-select ${compact ? "compact" : ""}`}>
      {!compact && <span>{t("auth.languageLabel")}</span>}
      <select
        aria-label={t("auth.languageLabel")}
        value={value}
        onChange={(event) => choose(event.target.value as SupportedLocale)}
      >
        <option value="zh-CN">{t("common.localeZhCN")}</option>
        <option value="en-US">{t("common.localeEnUS")}</option>
      </select>
    </label>
  );
}

export function LanguageNotice() {
  const { t } = useTranslation();
  const failed = useSyncExternalStore(subscribeLocaleFailure, failedLocale);
  if (!failed) return null;
  return <div role="alert" className="notice error has-action">
    <span>{t("app.localeUnavailable", { language: t(failed === "zh-CN" ? "app.chinese" : "app.english") })}</span>
    <button type="button" className="button ghost" onClick={() => window.location.reload()}>{t("app.reload")}</button>
  </div>;
}
