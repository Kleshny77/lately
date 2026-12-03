import { useEffect, useEffectEvent, useRef, useState } from "react";
import { getHabitAccess, SessionRequired, setHabitAccess } from "./api";
import type { Session } from "./api";

type Settings =
  | { kind: "loading" | "error"; savingTo?: boolean }
  | { kind: "unavailable" }
  | { kind: "ready"; enabled: boolean; savingTo?: boolean; notice?: "saved" | "reloaded" };

const requestTimeoutMs = 20_000;

export function HabitConnectionSettings({ session, onSessionExpired }: {
  session: Session;
  onSessionExpired: () => void;
}) {
  const [settings, setSettings] = useState<Settings>({ kind: "loading" });
  const activeRequest = useRef<AbortController | null>(null);
  const loadForSession = useEffectEvent(() => { void loadSettings(); });

  useEffect(() => {
    loadForSession();
    return () => activeRequest.current?.abort();
  }, [session]);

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
      const enabled = await getHabitAccess(session, requestSignal);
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
      const confirmed = await setHabitAccess(session, enabled, requestSignal);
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
    <section aria-labelledby="habit-connection-title">
      <h2 id="habit-connection-title">Чтение привычек</h2>
      {settings.kind === "loading" && (
        <p role="status">{settings.savingTo === undefined ? "Загрузка доступа…" : "Проверка сохранения…"}</p>
      )}
      {settings.kind === "unavailable" && <p>Настройка чтения привычек недоступна.</p>}
      {settings.kind === "error" && (
        <>
          <p role="alert">Не удалось загрузить доступ к привычкам.</p>
          <button type="button" onClick={() => void loadSettings(settings.savingTo)}>Повторить</button>
        </>
      )}
      {settings.kind === "ready" && (
        <>
          <label>
            <input type="checkbox" checked={settings.savingTo ?? settings.enabled} disabled={settings.savingTo !== undefined}
              onChange={(event) => void saveAccess(event.currentTarget.checked)} />
            Разрешить чату читать привычки
          </label>
          {settings.savingTo !== undefined && <p role="status">Сохранение доступа…</p>}
          {settings.notice === "saved" && <p role="status">Чтение привычек {settings.enabled ? "включено" : "выключено"}.</p>}
          {settings.notice === "reloaded" && <p role="alert">Сохранение не подтверждено. Показано значение с сервера.</p>}
        </>
      )}
    </section>
  );
}
