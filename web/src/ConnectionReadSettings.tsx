import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from "react";
import { getHabitAccess, getWeightAccess, SessionRequired, setHabitAccess, setWeightAccess } from "./api";
import type { Session } from "./api";

type Settings =
  | { kind: "loading" | "error"; savingTo?: boolean }
  | { kind: "unavailable" }
  | { kind: "ready"; enabled: boolean; savingTo?: boolean; notice?: "saved" | "reloaded" };

const requestTimeoutMs = 20_000;

const readSettings = {
  habit: {
    title: "Чтение привычек",
    label: "Разрешить чату читать привычки",
    unavailable: "Настройка чтения привычек недоступна.",
    loadError: "Не удалось загрузить доступ к привычкам.",
    getAccess: getHabitAccess,
    setAccess: setHabitAccess,
  },
  weight: {
    title: "Чтение веса",
    label: "Разрешить чату читать последний замер веса",
    unavailable: "Настройка чтения веса недоступна.",
    loadError: "Не удалось загрузить доступ к весу.",
    getAccess: getWeightAccess,
    setAccess: setWeightAccess,
  },
} as const;

export function ConnectionReadSettings({ access, session, onSessionExpired }: {
  access: keyof typeof readSettings;
  session: Session;
  onSessionExpired: () => void;
}) {
  const entry = readSettings[access];
  const titleID = `${access}-connection-title`;
  const [settings, setSettings] = useState<Settings>({ kind: "loading" });
  const activeRequest = useRef<AbortController | null>(null);
  const loadForSession = useEffectEvent(() => { void loadSettings(); });

  // Tear down the old session's requests before a stale 401 can reach the new screen.
  useLayoutEffect(() => () => activeRequest.current?.abort(), [session, access]);
  useEffect(() => {
    loadForSession();
  }, [session, access]);

  function startRequest() {
    activeRequest.current?.abort();
    const request = new AbortController();
    activeRequest.current = request;
    return request.signal;
  }

  async function loadSettings(savingTo?: boolean) {
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]);
    setSettings({ kind: "loading", savingTo });
    try {
      const enabled = await entry.getAccess(session, requestSignal);
      requestSignal.throwIfAborted();
      if (enabled === null) {
        setSettings({ kind: "unavailable" });
        return;
      }
      const notice = savingTo === undefined ? undefined : enabled === savingTo ? "saved" : "reloaded";
      setSettings({ kind: "ready", enabled, notice });
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        onSessionExpired();
        return;
      }
      setSettings({ kind: "error", savingTo });
    }
  }

  async function saveAccess(enabled: boolean) {
    if (settings.kind !== "ready" || settings.savingTo !== undefined || settings.enabled === enabled) return;
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]);
    setSettings({ kind: "ready", enabled: settings.enabled, savingTo: enabled });
    try {
      const confirmed = await entry.setAccess(session, enabled, requestSignal);
      requestSignal.throwIfAborted();
      if (confirmed !== null) {
        setSettings({ kind: "ready", enabled: confirmed, notice: "saved" });
        return;
      }
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        onSessionExpired();
        return;
      }
    }
    // The PUT may have committed even if the answer was lost.
    void loadSettings(enabled);
  }

  return (
    <section aria-labelledby={titleID}>
      <h2 id={titleID}>{entry.title}</h2>
      {settings.kind === "loading" && (
        <p role="status">{settings.savingTo === undefined ? "Загрузка доступа…" : "Проверка сохранения…"}</p>
      )}
      {settings.kind === "unavailable" && <p>{entry.unavailable}</p>}
      {settings.kind === "error" && (
        <>
          <p role="alert">{entry.loadError}</p>
          <button type="button" onClick={() => void loadSettings(settings.savingTo)}>Повторить</button>
        </>
      )}
      {settings.kind === "ready" && (
        <>
          <label>
            <input type="checkbox" checked={settings.savingTo ?? settings.enabled} disabled={settings.savingTo !== undefined}
              onChange={(event) => void saveAccess(event.currentTarget.checked)} />
            {entry.label}
          </label>
          {settings.savingTo !== undefined && <p role="status">Сохранение доступа…</p>}
          {settings.notice === "saved" && <p role="status">{entry.title} {settings.enabled ? "включено" : "выключено"}.</p>}
          {settings.notice === "reloaded" && <p role="alert">Сохранение не подтверждено. Показано значение с сервера.</p>}
        </>
      )}
    </section>
  );
}
