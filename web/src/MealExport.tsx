import { useState } from "react";
import type { FormEvent } from "react";
import { getMealExport, SessionRequired } from "./api";
import type { Session } from "./api";

const requestTimeoutMs = 20_000;
const daysAfterStart = 6;
const isoDatePattern = /^(?!0000)[0-9]{4}-[0-9]{2}-[0-9]{2}$/;

function recentWeekStart(): string {
  const today = new Date();
  return new Date(Date.UTC(today.getFullYear(), today.getMonth(), today.getDate() - daysAfterStart))
    .toISOString().slice(0, 10);
}

function weekEnd(from: string): string | null {
  if (!isoDatePattern.test(from)) return null;
  const date = new Date(from + "T00:00:00Z");
  if (!Number.isFinite(date.getTime()) || date.toISOString().slice(0, 10) !== from) return null;
  date.setUTCDate(date.getUTCDate() + daysAfterStart);
  const end = date.toISOString().split("T", 1)[0];
  return isoDatePattern.test(end) ? end : null;
}

function downloadCSV(csv: Blob, filename: string) {
  const url = URL.createObjectURL(csv);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  link.hidden = true;
  document.body.append(link);
  link.click();
  link.remove();
  // Give the browser time to start reading the URL before releasing it.
  window.setTimeout(() => URL.revokeObjectURL(url), 1_000);
}

export function MealExport({ session, startRequest, onSessionExpired }: {
  session: Session;
  startRequest: () => AbortSignal;
  onSessionExpired: () => void;
}) {
  const [from, setFrom] = useState(recentWeekStart);
  const [state, setState] = useState<"idle" | "loading" | "error">("idle");
  const to = weekEnd(from);
  const loading = state === "loading";

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (to === null || loading) return;
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]);
    setState("loading");
    try {
      const csv = await getMealExport(session, from, to, requestSignal);
      requestSignal.throwIfAborted();
      downloadCSV(csv, `lately-meals-${from}-${to}.csv`);
      setState("idle");
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        onSessionExpired();
      } else {
        setState("error");
      }
    }
  }

  return (
    <form className="meal-export" onSubmit={submit} aria-busy={loading}>
      <label htmlFor="meal-export-from">Неделя с</label>
      <div className="export-fields">
        <input id="meal-export-from" type="date" value={from} required disabled={loading}
          onChange={(event) => {
            setFrom(event.currentTarget.value);
            setState("idle");
          }} />
        {to !== null && <span>по <time dateTime={to}>{to}</time></span>}
        <button type="submit" disabled={to === null || loading}>{loading ? "Подготовка…" : "Скачать CSV"}</button>
      </div>
      {state === "error" && <p role="alert">Не удалось скачать CSV. Попробуйте ещё раз.</p>}
    </form>
  );
}
