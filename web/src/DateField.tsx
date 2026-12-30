import { useEffect, useId, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

interface DateFieldProps {
  label: string;
  hint?: string;
  value: string;
  onChange: (value: string) => void;
  time?: boolean;
  min?: string;
  max?: string;
  required?: boolean;
  onInvalidChange?: (invalid: boolean) => void;
}

// These are calendar labels or wall times, never instants. The callers
// retain the accounting zone conversion (and any unedited URL precision).
function display(value: string, english: boolean) {
  if (!value) return "";
  const [date, time] = value.split("T");
  const [year, month, day] = date.split("-");
  return (english ? [month, day, year] : [year, month, day]).join("/") + (time ? " " + time : "");
}

function parse(text: string, english: boolean, time: boolean) {
  if (!text) return "";
  const parts = text.trim().replace("：", ":").split(/[T ]/);
  if (parts.length !== (time ? 2 : 1)) return null;
  const date = parts[0];
  const us = english && /^\d{2}\/\d{2}\/\d{4}$/.test(date);
  if (!us && !/^\d{4}-\d{2}-\d{2}$/.test(date) && (english || !/^\d{4}\/\d{2}\/\d{2}$/.test(date))) return null;
  const [a, b, c] = date.split(/[-/]/);
  const iso = us ? [c, a, b].join("-") : [a, b, c].join("-");
  const parsed = new Date(iso + "T00:00:00Z");
  if (!Number.isFinite(parsed.valueOf()) || parsed.getUTCFullYear() < 1 || parsed.toISOString().slice(0, 10) !== iso) return null;
  if (time && !/^([01]\d|2[0-3]):[0-5]\d$/.test(parts[1])) return null;
  return time ? iso + "T" + parts[1] : iso;
}

function inRange(value: string, min?: string, max?: string) {
  return !value || ((!min || value >= min) && (!max || value <= max));
}

export function DateField({ label, hint, value, onChange, time = false, min, max, required, onInvalidChange }: DateFieldProps) {
  const { t, i18n } = useTranslation();
  const id = useId();
  const picker = useRef<HTMLInputElement>(null);
  const english = i18n.resolvedLanguage === "en-US";
  const format = t(time ? "common.dateTimeFormat" : "common.dateFormat");
  const [edit, setEdit] = useState<{ text: string; source: string; english: boolean; parsed: string | null }>();
  const [blurred, setBlurred] = useState(false);
  const draft = edit?.source === value && edit.english === english ? edit : undefined;
  const error = !draft ? "" : draft.parsed ? t("errors.summaryOrder") : t("common.invalidDate", { format });
  const showError = blurred && !!error;
  useEffect(() => {
    // Changing the other endpoint can make a previously reversed range valid.
    if (draft?.parsed && inRange(draft.parsed, min, max)) {
      setEdit(undefined);
      onChange(draft.parsed);
    } else if (!draft && edit) setEdit(undefined);
    onInvalidChange?.(!!draft);
  }, [draft, edit, min, max, onChange, onInvalidChange]);

  function change(text: string) {
    setBlurred(false);
    const next = parse(text, english, time);
    if (next === null || !inRange(next, min, max)) {
      setEdit({ text, source: value, english, parsed: next });
      return;
    }
    setEdit(undefined);
    if (next !== value) onChange(next);
  }

  return <div className={hint || required ? "date-field field" : "date-field"}>
    <label htmlFor={id}><span>{label}</span></label>
    <div className="date-editor">
      <input id={id} type="text" autoComplete="off" spellCheck={false} required={required}
        ref={(node) => { node?.setCustomValidity(error); }}
        aria-describedby={showError || hint ? id + "-hint" : undefined} aria-invalid={showError || undefined}
        placeholder={format} value={draft?.text ?? display(value, english)}
        onChange={(event) => change(event.target.value)}
        onBlur={() => setBlurred(true)} onInvalid={() => setBlurred(true)}
        onKeyDown={(event) => {
          if (event.key === "Escape" && draft !== undefined) {
            event.stopPropagation();
            setEdit(undefined);
          }
        }} />
      {/* Keep the operating system calendar, without showing its browser-language placeholders. */}
      <input ref={picker} type={time ? "datetime-local" : "date"} min={min} max={max}
        tabIndex={-1} aria-hidden="true" className="date-picker" value={value}
        onChange={(event) => change(event.target.value)} />
      <button type="button" aria-label={t("common.pickDate", { label })} onClick={() => {
        const control = picker.current!;
        try {
          if (control.showPicker) control.showPicker();
          else control.click();
        } catch {
          // Some embedded browsers disallow a native popup. Keep keyboard entry available.
          document.getElementById(id)?.focus();
        }
      }}>
        <svg width="16" height="16" viewBox="0 0 20 20" fill="none" stroke="currentColor" strokeWidth="1.6" aria-hidden="true">
          <rect x="2.5" y="4" width="15" height="14" rx="2" /><path d="M6 2v4m8-4v4M3 8h14" />
        </svg>
      </button>
    </div>
    {(hint || showError) && <small id={id + "-hint"} className={showError ? "field-error" : undefined} role={showError ? "alert" : undefined}>{showError ? error : hint}</small>}
  </div>;
}
