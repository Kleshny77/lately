import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { createRoot } from "react-dom/client";
import { getHistory, getMeal, revokeSession, SessionRequired, signIn } from "./api";
import type { Meal, Session } from "./api";
import "./styles.css";

type Screen =
  | { kind: "signed-out"; busy: boolean; error?: string }
  | { kind: "loading"; session: Session; mealId: string | null }
  | { kind: "load-error"; session: Session; mealId: string | null }
  | { kind: "history"; session: Session; meals: Meal[] }
  | { kind: "detail"; session: Session; meal: Meal };

function App() {
  const [screen, setScreen] = useState<Screen>({ kind: "signed-out", busy: false });
  const activeRequest = useRef<AbortController | null>(null);

  useEffect(() => {
    function resetRestoredPage(event: PageTransitionEvent) {
      if (!event.persisted) return;
      activeRequest.current?.abort();
      setScreen({ kind: "signed-out", busy: false });
    }

    window.addEventListener("pageshow", resetRestoredPage);
    return () => {
      window.removeEventListener("pageshow", resetRestoredPage);
      activeRequest.current?.abort();
    };
  }, []);

  function startRequest(): AbortSignal {
    activeRequest.current?.abort();
    activeRequest.current = new AbortController();
    return activeRequest.current.signal;
  }

  async function openPage(session: Session, mealId: string | null) {
    const signal = startRequest();
    setScreen({ kind: "loading", session, mealId });
    try {
      const next: Screen = mealId === null
        ? { kind: "history", session, meals: await getHistory(session, signal) }
        : { kind: "detail", session, meal: await getMeal(session, mealId, signal) };
      if (!signal.aborted) setScreen(next);
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired) {
        setScreen({ kind: "signed-out", busy: false, error: "Сессия завершилась. Войдите снова." });
      } else {
        setScreen({ kind: "load-error", session, mealId });
      }
    }
  }

  async function submitLogin(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const credential = new FormData(form).get("credential");
    form.reset();
    if (typeof credential !== "string" || credential.length === 0) return;
    const signal = startRequest();
    setScreen({ kind: "signed-out", busy: true });
    try {
      const session = await signIn(credential, signal);
      if (!signal.aborted) void openPage(session, null);
    } catch (error) {
      if (signal.aborted) return;
      setScreen({
        kind: "signed-out",
        busy: false,
        error: error instanceof SessionRequired
          ? "Ключ входа не подошёл."
          : "Не удалось войти. Попробуйте ещё раз.",
      });
    }
  }

  function signOut(session: Session) {
    activeRequest.current?.abort();
    setScreen({ kind: "signed-out", busy: false });
    void revokeSession(session, AbortSignal.timeout(5_000)).catch(() => {
      // Local sign-out is complete. An unreachable server session expires normally.
    });
  }

  return (
    <main>
      <header className="page-header">
        <h1>История питания</h1>
        {screen.kind !== "signed-out" && (
          <button type="button" onClick={() => signOut(screen.session)}>Выйти</button>
        )}
      </header>

      {screen.kind === "signed-out" && (
        <form onSubmit={submitLogin} autoComplete="off">
          <label htmlFor="credential">Ключ входа</label>
          <div className="login-fields">
            <input id="credential" name="credential" type="password" required disabled={screen.busy} />
            <button type="submit" disabled={screen.busy}>Войти</button>
          </div>
          {screen.busy && <p role="status">Вход…</p>}
          {screen.error && <p role="alert">{screen.error}</p>}
        </form>
      )}

      {screen.kind === "history" && (
        screen.meals.length === 0
          ? <p>В истории пока нет записей.</p>
          : (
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
          )
      )}

      {screen.kind !== "signed-out" && screen.kind !== "history" &&
        (screen.kind === "detail" || screen.mealId !== null) && (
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

      {screen.kind === "detail" && <MealDetails meal={screen.meal} />}
    </main>
  );
}

function MealDetails({ meal }: { meal: Meal }) {
  return (
    <article data-meal-id={meal.id} data-meal-revision={meal.revision}>
      <h2>{meal.name}</h2>
      <dl>
        <dt>Дата</dt>
        <dd><time dateTime={meal.date}>{meal.date}</time></dd>
        <dt>Масса</dt>
        <dd>{meal.grams === null ? "Не указана" : meal.grams + " г"}</dd>
        <dt>Версия</dt>
        <dd>{meal.revision}</dd>
      </dl>
    </article>
  );
}

const root = document.getElementById("root");
if (root === null) throw new Error("Missing application root");
createRoot(root).render(<App />);
