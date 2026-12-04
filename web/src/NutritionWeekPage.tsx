import { useEffect, useEffectEvent, useState } from "react";
import type { FormEvent } from "react";
import { getFoodDayOverview, getNutritionDayMeals, getNutritionWeek, nutritionWeekStart, SessionRequired } from "./api";
import type { FoodDayOverview, NutritionDayMeals, NutritionWeek, Session } from "./api";

type Reading<T> =
  | { kind: "loading" | "error" }
  | { kind: "ready"; data: T };

type View =
  | { kind: "week"; endDate: string; reading: Reading<NutritionWeek> }
  | { kind: "day"; endDate: string; date: string; reading: Reading<NutritionDayMeals> }
  | { kind: "food-day"; endDate: string; date: string; reading: Reading<FoodDayOverview> };

const requestTimeoutMs = 20_000;
const numberFormat = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 3 });

function todayDate(): string {
  const today = new Date();
  return new Date(Date.UTC(today.getFullYear(), today.getMonth(), today.getDate())).toISOString().slice(0, 10);
}

function energyLabel(kcal: string | null): string | null {
  return kcal === null ? null : kcal.replace(".", ",") + " ккал";
}

function proteinLabel(min: number, max: number, estimated: boolean): string {
  const first = numberFormat.format(min / 1000);
  const value = min === max ? first : first + "–" + numberFormat.format(max / 1000);
  return (estimated ? "≈" : "") + value + " г";
}

function CoveredAmount({ value, count, total }: { value: string | null; count: number; total: number }) {
  if (value === null) return <>Нет данных</>;
  return <>{value}{count < total && <> по {count} из {total} записей</>}</>;
}

export function NutritionWeekPage({ session, startRequest, onSessionExpired, onClose }: {
  session: Session;
  startRequest: () => AbortSignal;
  onSessionExpired: () => void;
  onClose: () => void;
}) {
  const [endDateInput, setEndDateInput] = useState(todayDate);
  const [view, setView] = useState<View>({ kind: "week", endDate: endDateInput, reading: { kind: "loading" } });
  const loadInitialWeek = useEffectEvent(() => { void loadWeek(endDateInput); });
  useEffect(() => { loadInitialWeek(); }, []);

  async function read<T>(fetchData: (signal: AbortSignal) => Promise<T>, show: (reading: Reading<T>) => void) {
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]);
    show({ kind: "loading" });
    try {
      const data = await fetchData(requestSignal);
      requestSignal.throwIfAborted();
      show({ kind: "ready", data });
    } catch (error) {
      if (signal.aborted) return;
      if (error instanceof SessionRequired && !requestSignal.aborted) {
        onSessionExpired();
      } else {
        show({ kind: "error" });
      }
    }
  }

  function loadWeek(endDate: string) {
    setEndDateInput(endDate);
    return read(
      (signal) => getNutritionWeek(session, endDate, signal),
      (reading) => setView({ kind: "week", endDate, reading }),
    );
  }

  function loadDay(date: string, endDate: string) {
    return read(
      (signal) => getNutritionDayMeals(session, date, signal),
      (reading) => setView({ kind: "day", endDate, date, reading }),
    );
  }

  function loadFoodDay(date: string, endDate: string) {
    return read(
      (signal) => getFoodDayOverview(session, date, signal),
      (reading) => setView({ kind: "food-day", endDate, date, reading }),
    );
  }

  function submitWeek(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (nutritionWeekStart(endDateInput) !== null) void loadWeek(endDateInput);
  }

  if (view.kind === "day") {
    const { date, endDate, reading } = view;
    return (
      <section aria-labelledby="nutrition-day-title">
        <div className="page-actions">
          <button type="button" onClick={() => void loadWeek(endDate)}>К неделе</button>
          <button type="button" onClick={() => void loadFoodDay(date, endDate)}>Пищевой день</button>
        </div>
        <h2 id="nutrition-day-title">Записи за <time dateTime={date}>{date}</time></h2>
        {reading.kind === "loading" && <p role="status">Загрузка записей…</p>}
        {reading.kind === "error" && (
          <>
            <p role="alert">Не удалось загрузить записи дня.</p>
            <button type="button" onClick={() => void loadDay(date, endDate)}>Повторить</button>
          </>
        )}
        {reading.kind === "ready" && <NutritionDayRecords meals={reading.data.meals} />}
      </section>
    );
  }

  if (view.kind === "food-day") {
    const { date, endDate, reading } = view;
    return (
      <section aria-labelledby="food-day-title">
        <div className="page-actions">
          <button type="button" onClick={() => void loadDay(date, endDate)}>К календарным записям</button>
          <button type="button" onClick={() => void loadFoodDay(date, endDate)} disabled={reading.kind === "loading"}>
            Обновить
          </button>
        </div>
        <h2 id="food-day-title">Пищевой день <time dateTime={date}>{date}</time></h2>
        {reading.kind === "loading" && <p role="status">Загрузка пищевого дня…</p>}
        {reading.kind === "error" && <p role="alert">Не удалось загрузить пищевой день.</p>}
        {reading.kind === "ready" && (
          <>
            <FoodDayTotals summary={reading.data.summary} />
            <NutritionDayRecords meals={reading.data.meals} foodDate={date} />
          </>
        )}
      </section>
    );
  }

  const { reading } = view;
  return (
    <section aria-labelledby="page-title">
      <button type="button" onClick={onClose}>К истории</button>
      <form className="nutrition-period" onSubmit={submitWeek}>
        <label htmlFor="nutrition-week-end">Конец недели</label>
        <div className="export-fields">
          <input id="nutrition-week-end" type="date" min="0001-01-07" max="9999-12-31"
            value={endDateInput} required onChange={(event) => setEndDateInput(event.currentTarget.value)} />
          <button type="submit" disabled={nutritionWeekStart(endDateInput) === null}>Показать</button>
        </div>
      </form>
      {reading.kind === "loading" && <p role="status">Загрузка недели…</p>}
      {reading.kind === "error" && (
        <>
          <p role="alert">Не удалось загрузить неделю.</p>
          <button type="button" onClick={() => void loadWeek(view.endDate)}>Повторить</button>
        </>
      )}
      {reading.kind === "ready" && (
        <>
          <p>Период с <time dateTime={reading.data.from}>{reading.data.from}</time> по{" "}
            <time dateTime={reading.data.to}>{reading.data.to}</time>.</p>
          <NutritionWeekTable summary={reading.data} onOpenDay={(date) => void loadDay(date, reading.data.to)} />
        </>
      )}
    </section>
  );
}

function NutritionWeekTable({ summary, onOpenDay }: { summary: NutritionWeek; onOpenDay: (date: string) => void }) {
  return (
    <table className="nutrition-table">
      <thead>
        <tr><th scope="col">Дата</th><th scope="col">Калории</th><th scope="col">Белок</th></tr>
      </thead>
      <tbody>
        {summary.days.map((day) => (
          <tr key={day.date}>
            <th scope="row">
              <button type="button" aria-label={"Открыть записи за " + day.date} onClick={() => onOpenDay(day.date)}>
                <time dateTime={day.date}>{day.date}</time>
              </button>
            </th>
            {day.mealCount === 0 ? <td colSpan={2}>Нет записей</td> : (
              <>
                <td><CoveredAmount value={energyLabel(day.energyKcal)} count={day.mealsWithEnergy} total={day.mealCount} /></td>
                <td>
                  <CoveredAmount
                    value={day.proteinMg === null ? null : proteinLabel(day.proteinMg.min, day.proteinMg.max, day.proteinEstimated)}
                    count={day.mealsWithProtein} total={day.mealCount}
                  />
                </td>
              </>
            )}
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function FoodDayTotals({ summary }: { summary: FoodDayOverview["summary"] }) {
  if (summary.mealCount === 0) return null;
  const protein = summary.proteinMg;
  return (
    <dl>
      <dt>Калории</dt>
      <dd><CoveredAmount value={energyLabel(summary.energyKcal)} count={summary.mealsWithEnergy} total={summary.mealCount} /></dd>
      <dt>Белок</dt>
      <dd>
        <CoveredAmount
          value={protein === null ? null : proteinLabel(protein.min, protein.max, summary.proteinEstimated)}
          count={summary.mealsWithProtein} total={summary.mealCount}
        />
      </dd>
    </dl>
  );
}

function NutritionDayRecords({ meals, foodDate }: { meals: NutritionDayMeals["meals"] | FoodDayOverview["meals"]; foodDate?: string }) {
  if (meals.length === 0) return <p>Нет записей</p>;
  return (
    <table className="nutrition-table">
      <thead>
        <tr><th scope="col">Запись</th><th scope="col">Калории</th><th scope="col">Белок</th></tr>
      </thead>
      <tbody>
        {meals.map((meal) => {
          let protein = "Нет данных";
          if (meal.proteinMg !== null) {
            protein = proteinLabel(meal.proteinMg, meal.proteinMg, false);
          } else if (meal.estimatedProteinMg !== null) {
            protein = proteinLabel(meal.estimatedProteinMg.min, meal.estimatedProteinMg.max, true);
          }
          return (
            <tr key={meal.id}>
              <th scope="row">
                {meal.name}
                {"basis" in meal && (
                  <>
                    <br />
                    <small>
                      {meal.basis === "confirmed_wake" ? "По подтверждённому подъёму" : "По записанной дате"}
                      {meal.recordedDate !== foodDate && <> · Записано за <time dateTime={meal.recordedDate}>{meal.recordedDate}</time></>}
                    </small>
                  </>
                )}
              </th>
              <td>{energyLabel(meal.energyKcal) ?? "Нет данных"}</td>
              <td>{protein}</td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}
