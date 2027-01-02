import { isLoginCallback, loginClient, LoginFailure, type ContinueLogin } from "./login";
import { useEffect, useEffectEvent, useRef, useState } from "react";
import type { FormEvent } from "react";
import { createRoot } from "react-dom/client";
import {
  correctPortion, forgetPendingPortionCorrection, getDiaryAccess, getHistory, getImportedHistory, getLatestWeight, getMCPConnectionIds, getMeal,
  mealIdFromFragment, mostRecentMeal, readPendingPortionCorrection, rememberPendingPortionCorrection, revokeSession,
  SessionRequired, setDiaryAccess, signIn, validCorrectionRevision, validPortionGrams,
} from "./api";
import type { DiaryAccess, ImportedMeal, Meal, PortionCorrection, Session, WeightMeasurement } from "./api";
import { ConnectionReadSettings } from "./ConnectionReadSettings";
import { ImportedHistory } from "./ImportedHistory";
import { MealExport } from "./MealExport";
import { NutritionWeekPage } from "./NutritionWeekPage";
import "./styles.css";

type Screen =
  | { kind: "signed-out"; busy: boolean; error?: string; retry?: ContinueLogin }
  | { kind: "loading"; session: Session; mealId: string | null }
  | { kind: "load-error"; session: Session; mealId: string | null }
  | { kind: "history"; session: Session; meals: Meal[] }
  | { kind: "imported-history"; session: Session; reading: ImportedHistoryReading }
  | { kind: "weight"; session: Session; reading: WeightReading }
  | { kind: "nutrition-week"; session: Session }
  | ConnectionsScreen
  | DetailScreen;

type ImportedHistoryReading =
  | { kind: "loading" | "error" }
  | { kind: "ready"; meals: ImportedMeal[] };

type WeightReading =
  | { kind: "loading" | "error" }
  | { kind: "ready"; latest: WeightMeasurement | null };

type CorrectionState =
  | { kind: "idle" | "saving" | "saved" | "conflict" }
  | { kind: "unconfirmed"; command: PortionCorrection }
  | { kind: "error"; message: string };

type DetailScreen = {
  kind: "detail";
  session: Session;
  meal: Meal;
  draft: string;
  correction: CorrectionState;
};

type DiarySettings =
  | { kind: "loading" | "error"; afterSave: boolean }
  | { kind: "unavailable" }
  | { kind: "ready"; confirmed: DiaryAccess; selected: DiaryAccess; saving: boolean; notice?: "saved" | "reloaded" };

type ConnectionSelection = { clientIds: string[]; clientId: string };
type ConnectionsScreen = { kind: "connections"; session: Session; selection: ConnectionSelection | null; settings: DiarySettings };
type ReadyConnections = ConnectionsScreen & { selection: ConnectionSelection; settings: ReadyDiarySettings };

const correctionTimeoutMs = 20_000;
const diarySettingsTimeoutMs = 20_000;
const weightTimeoutMs = 20_000;

const pageTitles: Partial<Record<Screen["kind"], string>> = {
  connections: "Подключения",
  weight: "Вес",
  "imported-history": "История до перехода",
  "nutrition-week": "Аналитика питания",
};
const weightNumberFormat = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 3 });
const weightTimeFormat = new Intl.DateTimeFormat("ru-RU", { dateStyle: "medium", timeStyle: "short" });

const diaryAccessLabels: Record<DiaryAccess, string> = {
  off: "Выключен",
  events: "Читать события",
  transcript: "Читать с расшифровкой",
};

const correctionErrors = {
  "invalid-request": "Сервер отклонил правку. Проверьте введённую массу.",
  "not-found": "Запись больше недоступна.",
  "operation-key-reused": "Этот ключ уже использован. Откройте запись заново.",
  "prepared-portion": "Правка готовой порции через этот экран пока недоступна.",
};

function updateMealFragment(mealId: string | null) {
  const url = new URL(window.location.href);
  if (mealId === null && !url.hash.startsWith("#meal=")) return;
  url.hash = mealId === null ? "" : `meal=${mealId.toLowerCase()}`;
  if (url.href !== window.location.href) window.history.replaceState(window.history.state, "", url);
}

const domain = import.meta.env.VITE_AUTH0_DOMAIN?.trim() ?? "";
const clientId = import.meta.env.VITE_AUTH0_CLIENT_ID?.trim() ?? "";
const hostedLogin = Boolean(domain || clientId);

function App() {
  const [screen, setScreen] = useState<Screen>({ kind: "signed-out", busy: false });
  const activeRequest = useRef<AbortController | null>(null);
  const activeCorrection = useRef<AbortSignal | null>(null);
  const openLinkedPage = useEffectEvent(() => {
    if (screen.kind === "signed-out") return;
    const fragment = window.location.hash;
    const mealId = mealIdFromFragment(fragment);
    if (mealId !== null || fragment === "") void openPage(screen.session, mealId);
  });

  useEffect(() => {
    if (hostedLogin && isLoginCallback(new URL(window.location.href))) {
      const callback = window.location.href;
      window.history.replaceState(null, "", "/");
      void authenticate(undefined, callback);
    }

    function resetRestoredPage(event: PageTransitionEvent) {
      if (!event.persisted) return;
      activeRequest.current?.abort();
      setScreen({ kind: "signed-out", busy: false });
    }

    window.addEventListener("pageshow", resetRestoredPage);
    const followMealLink = () => openLinkedPage();
    window.addEventListener("hashchange", followMealLink);
    return () => {
      window.removeEventListener("pageshow", resetRestoredPage);
      window.removeEventListener("hashchange", followMealLink);
      activeRequest.current?.abort();
    };
  }, []);

  function startRequest(): AbortSignal {
    activeRequest.current?.abort();
    activeRequest.current = new AbortController();
    return activeRequest.current.signal;
  }

  function endExpiredSession() {
    activeRequest.current?.abort();
    setScreen({ kind: "signed-out", busy: false, error: "Сессия завершилась. Войдите снова." });
  }

  async function openPage(session: Session, mealId: string | null) {
    updateMealFragment(mealId);
    const signal = startRequest();
    setScreen({ kind: "loading", session, mealId });
    try {
      if (mealId === null) {
        const meals = await getHistory(session, signal);
        if (!signal.aborted) setScreen({ kind: "history", session, meals });
      } else {
        const meal = await getMeal(session, mealId, signal);
        if (!signal.aborted) {
          const pending = readPendingPortionCorrection(session.accountId, meal.id);
          setScreen({
            kind: "detail", session, meal,
            draft: (pending?.grams ?? meal.grams)?.toString() ?? "",
            correction: pending === null ? { kind: "idle" } : { kind: "unconfirmed", command: pending },
          });
        }
      }
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
      } else {
        setScreen({ kind: "load-error", session, mealId });
      }
    }
  }

  async function loadImportedHistory(session: Session) {
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(20_000)]);
    setScreen({ kind: "imported-history", session, reading: { kind: "loading" } });
    try {
      const meals = await getImportedHistory(session, requestSignal);
      requestSignal.throwIfAborted();
      setScreen({ kind: "imported-history", session, reading: { kind: "ready", meals } });
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
      } else {
        setScreen({ kind: "imported-history", session, reading: { kind: "error" } });
      }
    }
  }

  function submitNewCorrection(event: FormEvent<HTMLFormElement>, detail: DetailScreen) {
    event.preventDefault();
    if (detail.correction.kind === "unconfirmed" || detail.correction.kind === "saving" ||
      detail.meal.prepared || !validCorrectionRevision(detail.meal.revision)
    ) return;

    const input = detail.draft.trim();
    const grams = Number(input);
    if (!/^[0-9]+$/.test(input) || !validPortionGrams(grams)) {
      setScreen({ ...detail, correction: { kind: "error", message: "Введите целую массу от 1 до 100 000 г." } });
      return;
    }
    void submitCorrection(detail, Object.freeze({
      mealId: detail.meal.id,
      grams,
      revision: detail.meal.revision,
      idempotencyKey: crypto.randomUUID(),
    }));
  }

  async function submitCorrection(detail: DetailScreen, command: PortionCorrection) {
    if (activeCorrection.current?.aborted === false) return;
    const pending = rememberPendingPortionCorrection(detail.session.accountId, command);
    if (pending !== command) {
      setScreen({ ...detail, draft: pending.grams.toString(), correction: { kind: "unconfirmed", command: pending } });
      return;
    }

    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(correctionTimeoutMs)]);
    activeCorrection.current = signal;
    setScreen({ ...detail, correction: { kind: "saving" } });
    try {
      const outcome = await correctPortion(detail.session, command, requestSignal);
      requestSignal.throwIfAborted();
      forgetPendingPortionCorrection(detail.session.accountId, command);
      switch (outcome.kind) {
        case "accepted": {
          const meal = mostRecentMeal(detail.meal, outcome.meal);
          setScreen({ ...detail, meal, draft: meal.grams?.toString() ?? "", correction: { kind: "saved" } });
          break;
        }
        case "conflict":
          setScreen({ ...detail, meal: mostRecentMeal(detail.meal, outcome.current), correction: { kind: "conflict" } });
          break;
        case "rejected":
          setScreen({
            ...detail,
            meal: outcome.reason === "prepared-portion" ? { ...detail.meal, prepared: true } : detail.meal,
            correction: { kind: "error", message: correctionErrors[outcome.reason] },
          });
          break;
      }
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
      } else {
        setScreen({ ...detail, correction: { kind: "unconfirmed", command } });
      }
    } finally {
      if (activeCorrection.current === signal) activeCorrection.current = null;
    }
  }

  async function loadConnections(session: Session) {
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(diarySettingsTimeoutMs)]);
    setScreen({ kind: "connections", session, selection: null, settings: { kind: "loading", afterSave: false } });
    try {
      const clientIds = await getMCPConnectionIds(session, requestSignal);
      requestSignal.throwIfAborted();
      const clientId = clientIds[0];
      if (clientId === undefined) {
        setScreen({ kind: "connections", session, selection: null, settings: { kind: "unavailable" } });
      } else {
        void loadDiarySettings(session, { clientIds, clientId });
      }
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
      } else {
        setScreen({ kind: "connections", session, selection: null, settings: { kind: "error", afterSave: false } });
      }
    }
  }

  async function loadDiarySettings(session: Session, selection: ConnectionSelection, afterSave = false) {
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(diarySettingsTimeoutMs)]);
    setScreen({ kind: "connections", session, selection, settings: { kind: "loading", afterSave } });
    try {
      const confirmed = await getDiaryAccess(session, selection.clientId, requestSignal);
      requestSignal.throwIfAborted();
      setScreen({
        kind: "connections",
        session,
        selection,
        settings: confirmed === null
          ? { kind: "unavailable" }
          : { kind: "ready", confirmed, selected: confirmed, saving: false, notice: afterSave ? "reloaded" : undefined },
      });
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
      } else {
        setScreen({ kind: "connections", session, selection, settings: { kind: "error", afterSave } });
      }
    }
  }

  async function loadWeight(session: Session) {
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(weightTimeoutMs)]);
    setScreen({ kind: "weight", session, reading: { kind: "loading" } });
    try {
      const latest = await getLatestWeight(session, requestSignal);
      requestSignal.throwIfAborted();
      setScreen({ kind: "weight", session, reading: { kind: "ready", latest } });
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
      } else {
        setScreen({ kind: "weight", session, reading: { kind: "error" } });
      }
    }
  }

  async function saveDiaryAccess(event: FormEvent<HTMLFormElement>, connections: ReadyConnections) {
    event.preventDefault();
    const { session, selection, settings } = connections;
    if (settings.saving || settings.confirmed === settings.selected) return;
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(diarySettingsTimeoutMs)]);
    setScreen({ ...connections, settings: { ...settings, saving: true, notice: undefined } });
    try {
      const confirmed = await setDiaryAccess(session, selection.clientId, settings.selected, requestSignal);
      requestSignal.throwIfAborted();
      if (confirmed !== null) {
        setScreen({ ...connections, settings: { kind: "ready", confirmed, selected: confirmed, saving: false, notice: "saved" } });
        return;
      }
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        endExpiredSession();
        return;
      }
    }
    void loadDiarySettings(session, selection, true);
  }

  async function submitLogin(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (hostedLogin) return authenticate();
    const form = event.currentTarget;
    const credential = new FormData(form).get("credential");
    form.reset();
    if (typeof credential !== "string" || credential.length === 0) return;
    return authenticate(credential);
  }

  async function authenticate(credential?: string, callback?: string, retry?: ContinueLogin) {
    const signal = startRequest();
    setScreen({ kind: "signed-out", busy: true });
    let loginError = callback
      ? "Не удалось проверить ответ Auth0. Войдите ещё раз."
      : "Не удалось начать вход. Попробуйте ещё раз.";
    try {
      if (retry) return window.location.assign(await retry(signal));
      let mealId = mealIdFromFragment(window.location.hash);
      if (credential === undefined) {
        const client = loginClient(domain, clientId, window.location.origin, window.sessionStorage);
        if (!callback) return window.location.assign(await client.begin(mealId, signal));
        ({ credential, mealId } = await client.finish(callback, signal));
        signal.throwIfAborted();
      }
      loginError = "Не удалось создать сессию Lately. Войдите ещё раз.";
      const session = await signIn(credential, signal);
      if (!signal.aborted) void openPage(session, mealId);
    } catch (error) {
      if (signal.aborted) return;
      setScreen({
        kind: "signed-out",
        busy: false,
        retry: error instanceof LoginFailure ? error.retry : undefined,
        error: error instanceof LoginFailure ? error.message
          : hostedLogin && error instanceof TypeError ? "Ошибка сети при входе в Lately."
          : hostedLogin ? loginError : error instanceof SessionRequired
          ? "Ключ входа не подошёл."
          : "Не удалось войти. Попробуйте ещё раз.",
      });
    }
  }

  function signOut(session: Session) {
    activeRequest.current?.abort();
    updateMealFragment(null);
    setScreen({ kind: "signed-out", busy: false });
    void revokeSession(session, AbortSignal.timeout(5_000)).catch(() => {
      // Local sign-out is complete. An unreachable server session expires normally.
    });
  }

  return (
    <main>
      <header className="page-header">
        <h1 id="page-title">{pageTitles[screen.kind] ?? "История питания"}</h1>
        {screen.kind !== "signed-out" && (
          <div className="page-actions">
            {(screen.kind === "history" || (screen.kind === "load-error" && screen.mealId === null)) && (
              <>
                <button type="button" onClick={() => void loadImportedHistory(screen.session)}>История до перехода</button>
                <button type="button" onClick={() => setScreen({ kind: "nutrition-week", session: screen.session })}>Неделя</button>
                <button type="button" onClick={() => void loadWeight(screen.session)}>Вес</button>
                <button type="button" onClick={() => void loadConnections(screen.session)}>Подключения</button>
              </>
            )}
            <button type="button" onClick={() => signOut(screen.session)}>Выйти</button>
          </div>
        )}
      </header>

      {screen.kind === "signed-out" && (
        <form onSubmit={submitLogin} autoComplete="off">
          {!hostedLogin && <label htmlFor="credential">Ключ входа</label>}
          <div className="login-fields">
            {!hostedLogin && <input id="credential" name="credential" type="password" required disabled={screen.busy} />}
            {screen.retry && <button type="button" disabled={screen.busy}
              onClick={() => void authenticate(undefined, undefined, screen.retry)}>Повторить вход</button>}
            <button type="submit" disabled={screen.busy}>Войти</button>
          </div>
          {screen.busy && <p role="status">Вход…</p>}
          {screen.error && <p role="alert">{screen.error}</p>}
        </form>
      )}

      {screen.kind === "history" && (
        <>
          <MealExport session={screen.session} startRequest={startRequest} onSessionExpired={endExpiredSession} />
          {screen.meals.length === 0 ? <p>В истории пока нет записей.</p> : (
            <ul className="meal-list">
              {screen.meals.map((meal) => (
                <li key={meal.id}>
                  <button type="button" onClick={() => void openPage(screen.session, meal.id)}>
                    <span>{meal.name}</span>
                    <time dateTime={meal.date}>{meal.date}</time>
                  </button>
                </li>
              ))}
            </ul>
          )}
        </>
      )}

      {screen.kind === "imported-history" && (
        <>
          <button type="button" onClick={() => void openPage(screen.session, null)}>К списку</button>
          {screen.reading.kind === "loading" && <p role="status">Загрузка…</p>}
          {screen.reading.kind === "error" && (
            <>
              <p role="alert">Не удалось загрузить историю до перехода.</p>
              <button type="button" onClick={() => void loadImportedHistory(screen.session)}>Повторить</button>
            </>
          )}
          {screen.reading.kind === "ready" && <ImportedHistory meals={screen.reading.meals} />}
        </>
      )}

      {screen.kind === "nutrition-week" && (
        <NutritionWeekPage session={screen.session} startRequest={startRequest} onSessionExpired={endExpiredSession}
          onClose={() => void openPage(screen.session, null)} />
      )}

      {screen.kind === "connections" && (
        <>
          <DiaryConnectionSettings
            settings={screen.settings}
            selection={screen.selection}
            onClose={() => void openPage(screen.session, null)}
            onReload={(afterSave) => screen.selection === null
              ? void loadConnections(screen.session)
              : void loadDiarySettings(screen.session, screen.selection, afterSave)}
            onSelect={(clientId) => {
              if (screen.selection && clientId !== screen.selection.clientId) {
                void loadDiarySettings(screen.session, { ...screen.selection, clientId });
              }
            }}
            onChange={(settings, selected) => setScreen({ ...screen, settings: { ...settings, selected, notice: undefined } })}
            onSave={(event, settings) => {
              if (screen.selection) void saveDiaryAccess(event, { ...screen, selection: screen.selection, settings });
            }}
          />
          <ConnectionReadSettings access="habit" session={screen.session} onSessionExpired={endExpiredSession} />
          <ConnectionReadSettings access="weight" session={screen.session} onSessionExpired={endExpiredSession} />
        </>
      )}

      {screen.kind === "weight" && (
        <WeightSummary
          reading={screen.reading}
          onClose={() => void openPage(screen.session, null)}
          onRetry={() => void loadWeight(screen.session)}
        />
      )}

      {(screen.kind === "detail" ||
        ((screen.kind === "loading" || screen.kind === "load-error") && screen.mealId !== null)) && (
          <button type="button" onClick={() => void openPage(screen.session, null)}>К списку</button>
        )}

      {screen.kind === "loading" && <p role="status">Загрузка…</p>}

      {screen.kind === "load-error" && (
        <>
          <p role="alert">
            {screen.mealId === null ? "Не удалось загрузить историю." : "Не удалось открыть запись."}
          </p>
          <button type="button" onClick={() => void openPage(screen.session, screen.mealId)}>Повторить</button>
        </>
      )}

      {screen.kind === "detail" && (
        <MealDetails
          detail={screen}
          onChange={(draft) => setScreen({
            ...screen, draft, correction: screen.correction.kind === "saved" ? { kind: "idle" } : screen.correction,
          })}
          onSubmit={(event) => submitNewCorrection(event, screen)}
          onRetry={(command) => void submitCorrection(screen, command)}
        />
      )}
    </main>
  );
}

type WeightSummaryProps = {
  reading: WeightReading;
  onClose: () => void;
  onRetry: () => void;
};

function WeightSummary({ reading, onClose, onRetry }: WeightSummaryProps) {
  return (
    <section aria-labelledby="page-title">
      <button type="button" onClick={onClose}>К истории</button>
      {reading.kind === "loading" && <p role="status">Загрузка веса…</p>}
      {reading.kind === "error" && (
        <>
          <p role="alert">Не удалось загрузить вес.</p>
          <button type="button" onClick={onRetry}>Повторить</button>
        </>
      )}
      {reading.kind === "ready" && (reading.latest === null ? (
        <p>Замеров веса пока нет.</p>
      ) : (
        <dl>
          <dt>Последний замер</dt>
          <dd>{weightNumberFormat.format(reading.latest.kilograms)} кг</dd>
          <dt>Время замера</dt>
          <dd><time dateTime={reading.latest.measuredAt}>
            {weightTimeFormat.format(new Date(reading.latest.measuredAt))}
          </time></dd>
        </dl>
      ))}
    </section>
  );
}

type ReadyDiarySettings = Extract<DiarySettings, { kind: "ready" }>;

type DiaryConnectionSettingsProps = {
  settings: DiarySettings;
  selection: ConnectionSelection | null;
  onClose: () => void;
  onReload: (afterSave: boolean) => void;
  onSelect: (clientId: string) => void;
  onChange: (settings: ReadyDiarySettings, access: DiaryAccess) => void;
  onSave: (event: FormEvent<HTMLFormElement>, settings: ReadyDiarySettings) => void;
};

function DiaryConnectionSettings({ settings, selection, onClose, onReload, onSelect, onChange, onSave }: DiaryConnectionSettingsProps) {
  const saving = (settings.kind === "ready" && settings.saving) || (settings.kind === "loading" && settings.afterSave);
  return (
    <section aria-labelledby="page-title">
      <button type="button" onClick={onClose}>К истории</button>
      {selection && selection.clientIds.length > 1 && (
        <p>
          <label htmlFor="diary-connection">Подключение для дневника</label>
          <select id="diary-connection" className="connection-select" value={selection.clientId} disabled={saving}
            onChange={(event) => onSelect(event.currentTarget.value)}>
            {selection.clientIds.map((clientId) => <option key={clientId} value={clientId}>{clientId}</option>)}
          </select>
        </p>
      )}
      {settings.kind === "loading" && (
        <p role="status">
          {settings.afterSave ? "Перечитываем уровень…" : selection ? "Загрузка доступа…" : "Загрузка подключений…"}
        </p>
      )}
      {settings.kind === "unavailable" && <p>Настройка доступа к дневнику недоступна.</p>}
      {settings.kind === "error" && (
        <>
          <p role="alert">{selection ? "Не удалось загрузить текущий уровень доступа." : "Не удалось загрузить подключения."}</p>
          <button type="button" onClick={() => onReload(settings.afterSave)}>Повторить</button>
        </>
      )}
      {settings.kind === "ready" && (
        <>
          <p>На сервере – {diaryAccessLabels[settings.confirmed]}.</p>
          <form onSubmit={(event) => onSave(event, settings)} aria-busy={settings.saving}>
            <label htmlFor="diary-access">Доступ к дневнику</label>
            <div className="connection-fields">
              <select id="diary-access" value={settings.selected} disabled={settings.saving}
                onChange={(event) => onChange(settings, event.currentTarget.value as DiaryAccess)}>
                {Object.entries(diaryAccessLabels).map(([access, label]) => (
                  <option key={access} value={access}>{label}</option>
                ))}
              </select>
              <button type="submit" disabled={settings.saving || settings.selected === settings.confirmed}>Сохранить доступ</button>
            </div>
          </form>
          {settings.saving && <p role="status">Сохранение доступа…</p>}
          {settings.notice === "saved" && <p role="status">Доступ сохранён.</p>}
          {settings.notice === "reloaded" && <p role="alert">Не удалось подтвердить сохранение. Показан уровень с сервера.</p>}
        </>
      )}
    </section>
  );
}

type MealDetailsProps = {
  detail: DetailScreen;
  onChange: (draft: string) => void;
  onSubmit: (event: FormEvent<HTMLFormElement>) => void;
  onRetry: (command: PortionCorrection) => void;
};

function MealDetails({ detail: { meal, draft, correction }, onChange, onSubmit, onRetry }: MealDetailsProps) {
  const canEdit = !meal.prepared && validCorrectionRevision(meal.revision);
  const saving = correction.kind === "saving";
  const mass = meal.grams === null ? "Не указана" : meal.grams + " г";
  return (
    <article data-meal-id={meal.id} data-meal-revision={meal.revision}>
      <h2>{meal.name}</h2>
      <dl>
        <dt>Дата</dt>
        <dd><time dateTime={meal.date}>{meal.date}</time></dd>
        <dt>Масса</dt>
        <dd>{mass}</dd>
        <dt>Версия</dt>
        <dd>{meal.revision}</dd>
      </dl>
      {(canEdit || saving || correction.kind === "unconfirmed") && (
        <form onSubmit={onSubmit} aria-busy={saving}>
          <label htmlFor="portion-grams">Новая масса, г</label>
          <div className="portion-fields">
            <input
              id="portion-grams"
              inputMode="numeric"
              value={draft}
              disabled={saving || correction.kind === "unconfirmed"}
              onChange={(event) => onChange(event.currentTarget.value)}
            />
            {correction.kind === "unconfirmed"
              ? <button type="button" onClick={() => onRetry(correction.command)}>Повторить отправку</button>
              : <button type="submit" disabled={saving}>Сохранить массу</button>}
          </div>
        </form>
      )}
      {saving && <p role="status">Сохранение…</p>}
      {correction.kind === "saved" && <p role="status">Масса сохранена.</p>}
      {correction.kind === "unconfirmed" && <p role="alert">Ответ не подтверждён. Повторите ту же правку.</p>}
      {correction.kind === "conflict" && (
        <p role="alert">
          Запись изменилась. На сервере версия {meal.revision}, масса {meal.grams === null ? "не указана" : mass}.
          Проверьте введённую массу перед сохранением.
        </p>
      )}
      {correction.kind === "error" && <p role="alert">{correction.message}</p>}
      {meal.prepared && correction.kind !== "error" && <p>{correctionErrors["prepared-portion"]}</p>}
      {!meal.prepared && !validCorrectionRevision(meal.revision) && <p>Эту версию нельзя изменить в веб-клиенте.</p>}
    </article>
  );
}

const root = document.getElementById("root");
if (root === null) throw new Error("Missing application root");
createRoot(root).render(<App />);
