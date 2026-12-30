import { zodResolver } from "@hookform/resolvers/zod";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useForm } from "react-hook-form";
import { z } from "zod";
import { api, ApiError } from "./api";
import { Field } from "./components";
import type { Session } from "./types";
import { LanguageNotice, LanguageSelect } from "./LanguageSelect";
import { localizedError } from "./i18n/errors";
import { MAX_PASSWORD_BYTES, MIN_PASSWORD_CHARACTERS, passwordByteCount, passwordCharacterCount } from "./password";

type SetupValue = { username: string; password: string; confirmation: string; setupToken: string };

const schema = z.object({
  username: z.string().trim().min(1, "auth.usernameRequired").max(128, "auth.usernameMax"),
  password: z.string()
    .refine((value) => passwordCharacterCount(value) >= MIN_PASSWORD_CHARACTERS, "auth.passwordMin")
    .refine((value) => passwordByteCount(value) <= MAX_PASSWORD_BYTES, "auth.passwordMax"),
  confirmation: z.string().min(1, "auth.confirmRequired")
    .refine((value) => passwordByteCount(value) <= MAX_PASSWORD_BYTES, "auth.passwordMax"),
  setupToken: z.string().max(128, "auth.tokenMax"),
}).refine((value) => value.password === value.confirmation, {
  path: ["confirmation"], message: "auth.passwordMismatch",
});

export function Setup({
  tokenRequired,
  onSuccess,
  onAlreadyComplete,
}: {
  tokenRequired: boolean;
  onSuccess: (session: Session) => void;
  onAlreadyComplete: () => void;
}) {
  const { t } = useTranslation();
  const [failure, setServerError] = useState<ApiError | "unavailable">();
  const serverError = failure instanceof ApiError ? localizedError(t, failure) : failure ? t("auth.serviceUnavailable") : "";
  const {
    register,
    handleSubmit,
    formState: { errors, isSubmitting },
    setError,
    reset,
  } = useForm<SetupValue>({
    resolver: zodResolver(schema),
    defaultValues: { username: "admin", password: "", confirmation: "", setupToken: "" },
  });
  const submit = handleSubmit(async (value) => {
    if (tokenRequired && !value.setupToken.trim()) {
      setError("setupToken", { message: "auth.tokenRequired" });
      return;
    }
    setServerError(undefined);
    try {
      const session = await api.setupAdmin(
        value.username.trim(),
        value.password,
        value.confirmation,
        value.setupToken.trim(),
      );
      reset();
      onSuccess(session);
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        reset();
        onAlreadyComplete();
        return;
      }
      setServerError(error instanceof ApiError ? error : "unavailable");
    }
  });
  return (
    <main className="login-page setup-page auth-focused">
      <section className="login-panel">
        <LanguageSelect compact />
        <div className="brand login-brand"><span className="brand-mark" aria-hidden="true">H</span><strong>HALRO</strong></div>
        <form onSubmit={submit} autoComplete="off">
          <h1>{t("auth.setupHeading")}</h1>
          <p>{t("auth.setupOnlyOnce")}</p>
          <LanguageNotice />
          {serverError && <div className="notice error" role="alert">{serverError}</div>}
          <Field label={t("auth.username")} error={errors.username?.message && t(errors.username.message)}>
            <input autoFocus autoComplete="username" {...register("username")} />
          </Field>
          <Field label={t("auth.password")} hint={t("auth.passwordHint")} error={errors.password?.message && t(errors.password.message)}>
            <input type="password" autoComplete="new-password" {...register("password")} />
          </Field>
          <Field label={t("auth.confirmPassword")} error={errors.confirmation?.message && t(errors.confirmation.message)}>
            <input type="password" autoComplete="new-password" {...register("confirmation")} />
          </Field>
          {tokenRequired && (
            <Field
              label={t("auth.setupToken")}
              hint={t("auth.setupTokenHint")}
              error={errors.setupToken?.message && t(errors.setupToken.message)}
            >
              <input type="password" autoComplete="off" spellCheck={false} {...register("setupToken")} />
            </Field>
          )}
          <button className="button primary wide" disabled={isSubmitting}>
            {isSubmitting ? t("auth.settingUp") : t("auth.setupSubmit")}
          </button>
        </form>
      </section>
    </main>
  );
}
