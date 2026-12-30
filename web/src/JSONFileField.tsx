import { useRef } from "react";
import { useTranslation } from "react-i18next";

export function JSONFileField({ id, label, hint, fileName, busy, working, onSelect }: {
  id: string;
  label: string;
  hint: string;
  fileName: string;
  busy: boolean;
  working: boolean;
  onSelect: (file: File) => void;
}) {
  const { t } = useTranslation();
  const input = useRef<HTMLInputElement>(null);
  return <div className="configuration-transfer-row configuration-file">
    <div>
      <label htmlFor={id}>{label}</label>
      <p className="configuration-transfer-note" id={id + "-detail"} aria-live="polite">{fileName || hint}</p>
    </div>
    <input ref={input} id={id} type="file" accept=".json,application/json" hidden disabled={busy}
      onChange={(event) => {
        const file = event.currentTarget.files?.[0];
        event.currentTarget.value = "";
        if (file) onSelect(file);
      }} />
    <button className={`button${fileName ? "" : " primary"}`} type="button" disabled={busy}
      aria-describedby={id + "-detail"} onClick={() => input.current?.click()}>
      {working ? t("common.working") : t(fileName ? "configurationTransfer.replaceFile" : "configurationTransfer.chooseFile")}
    </button>
  </div>;
}
