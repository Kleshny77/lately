import { useEffect, useEffectEvent, useState } from "react";
import type { FormEvent } from "react";
import { getFoodDayOverview, getNutrientReport, getNutritionDayMeals, getNutritionWeek, nutritionReportStart, nutritionWeekStart, SessionRequired, setFoodDayPreferences } from "./api";
import type { FoodDayOverview, FoodDayPreferences, NutrientReport, NutrientReportDay, NutrientReportDays, NutritionDayMeals, NutritionWeek, Session } from "./api";

type Reading<T> =
  | { kind: "loading" | "error" }
  | { kind: "ready"; data: T };

type WeekWindow = { kind: "week"; endDate: string };
type ReportWindow = { kind: "report"; endDate: string; days: NutrientReportDays; weekEndDate: string };
type View =
  | (WeekWindow & { reading: Reading<NutritionWeek> })
  | (ReportWindow & { reading: Reading<NutrientReport> })
  | { kind: "day"; window: WeekWindow | ReportWindow; date: string; reading: Reading<NutritionDayMeals> }
  | { kind: "food-day"; window: WeekWindow | ReportWindow; date: string; reading: Reading<FoodDayOverview> };

const requestTimeoutMs = 20_000;
const numberFormat = new Intl.NumberFormat("ru-RU", { maximumFractionDigits: 3 });
const nutrientNames = new Map([
  ["energy", "Калории"], ["protein", "Белок"], ["fat", "Жиры"], ["carbohydrate", "Углеводы"],
  ["fiber", "Клетчатка"], ["saturated_fat", "Насыщенные жиры"], ["trans_fat", "Трансжиры"],
  ["sugar", "Сахара"], ["added_sugar", "Добавленные сахара"], ["sucrose", "Сахароза"],
  ["sodium", "Натрий"], ["salt", "Соль"], ["iron", "Железо"], ["iodine", "Йод"],
  ["calcium", "Кальций"], ["magnesium", "Магний"], ["potassium", "Калий"], ["phosphorus", "Фосфор"],
  ["zinc", "Цинк"], ["selenium", "Селен"], ["copper", "Медь"], ["manganese", "Марганец"],
  ["cholesterol", "Холестерин"], ["caffeine", "Кофеин"],
  ["vitamin_a", "Витамин A"], ["vitamin_c", "Витамин C"], ["vitamin_d", "Витамин D"],
  ["vitamin_e", "Витамин E"], ["vitamin_k", "Витамин K"], ["vitamin_b1", "Витамин B1"],
  ["vitamin_b2", "Витамин B2"], ["vitamin_b6", "Витамин B6"], ["vitamin_b12", "Витамин B12"],
  ["folate", "Фолат"], ["folic_acid", "Фолиевая кислота"],
]);
const milligramNutrients = new Set([
  "sodium", "iron", "calcium", "magnesium", "potassium", "phosphorus", "zinc", "copper", "manganese",
  "cholesterol", "caffeine", "vitamin_c", "vitamin_e", "vitamin_b1", "vitamin_b2", "vitamin_b6",
]);
const microgramNutrients = new Set([
  "iodine", "selenium", "vitamin_a", "vitamin_d", "vitamin_k", "vitamin_b12", "folate", "folic_acid",
]);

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

function nutrientLabel(code: string): string {
  return nutrientNames.get(code) ?? code;
}

function massLabel(code: string, grams: string): string {
  const places = microgramNutrients.has(code) ? 6 : milligramNutrients.has(code) ? 3 : 0;
  const unit = places === 6 ? "мкг" : places === 3 ? "мг" : "г";
  // Move the decimal point in the API string to preserve even small contributions.
  const [whole, fraction = ""] = grams.split(".");
  const digits = whole + fraction.padEnd(places, "0");
  const end = whole.length + places;
  const integer = digits.slice(0, end).replace(/^0+(?=\d)/, "");
  const decimals = digits.slice(end).replace(/0+$/, "");
  return integer + (decimals ? "," + decimals : "") + " " + unit;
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
  const [reportDaysInput, setReportDaysInput] = useState<NutrientReportDays>(7);
  const [reportMetric, setReportMetric] = useState("energy");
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

  function loadReport(window: ReportWindow) {
    setEndDateInput(window.endDate);
    setReportDaysInput(window.days);
    return read(
      (signal) => getNutrientReport(session, window.endDate, window.days, signal),
      (reading) => setView({ ...window, reading }),
    );
  }

  function loadDay(date: string, window: WeekWindow | ReportWindow) {
    return read(
      (signal) => getNutritionDayMeals(session, date, signal),
      (reading) => setView({ kind: "day", window, date, reading }),
    );
  }

  function loadFoodDay(date: string, window: WeekWindow | ReportWindow) {
    return read(
      (signal) => getFoodDayOverview(session, date, signal),
      (reading) => setView({ kind: "food-day", window, date, reading }),
    );
  }

  function submitWeek(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (nutritionWeekStart(endDateInput) !== null) void loadWeek(endDateInput);
  }

  if (view.kind === "day") {
    const { date, window, reading } = view;
    return (
      <section aria-labelledby="nutrition-day-title">
        <div className="page-actions">
          {window.kind === "report" ? (
            <button type="button" onClick={() => void loadReport(window)}>К отчёту</button>
          ) : <button type="button" onClick={() => void loadWeek(window.endDate)}>К неделе</button>}
          <button type="button" onClick={() => void loadFoodDay(date, window)}>Пищевой день</button>
        </div>
        <h2 id="nutrition-day-title">Записи за <time dateTime={date}>{date}</time></h2>
        {reading.kind === "loading" && <p role="status">Загрузка записей…</p>}
        {reading.kind === "error" && (
          <>
            <p role="alert">Не удалось загрузить записи дня.</p>
            <button type="button" onClick={() => void loadDay(date, window)}>Повторить</button>
          </>
        )}
        {reading.kind === "ready" && <NutritionDayRecords meals={reading.data.meals} />}
      </section>
    );
  }

  if (view.kind === "food-day") {
    const { date, window, reading } = view;
    return (
      <section aria-labelledby="food-day-title">
        <div className="page-actions">
          <button type="button" onClick={() => void loadDay(date, window)}>К календарным записям</button>
          <button type="button" onClick={() => void loadFoodDay(date, window)} disabled={reading.kind === "loading"}>
            Обновить
          </button>
        </div>
        <h2 id="food-day-title">Пищевой день <time dateTime={date}>{date}</time></h2>
        {reading.kind === "loading" && <p role="status">Загрузка пищевого дня…</p>}
        {reading.kind === "error" && <p role="alert">Не удалось загрузить пищевой день.</p>}
        {reading.kind === "ready" && (
          <>
            <FoodDayTotals summary={reading.data.summary} />
            <NutritionDayRecords meals={reading.data.meals} foodDate={date} bedtime={reading.data.preferences.bedtime} />
            <FoodDayPreferencesForm
              preferences={reading.data.preferences}
              session={session}
              startRequest={startRequest}
              onSessionExpired={onSessionExpired}
              onSaved={() => void loadFoodDay(date, window)}
            />
          </>
        )}
      </section>
    );
  }

  if (view.kind === "report") {
    const { endDate, days, weekEndDate, reading } = view;
    const window: ReportWindow = { kind: "report", endDate, days, weekEndDate };
    const validWindow = nutritionReportStart(endDateInput, reportDaysInput) !== null;

    function submitReport(event: FormEvent<HTMLFormElement>) {
      event.preventDefault();
      if (validWindow) void loadReport({ ...window, endDate: endDateInput, days: reportDaysInput });
    }

    return (
      <section aria-labelledby="nutrient-report-title">
        <button type="button" onClick={() => void loadWeek(weekEndDate)}>К неделе</button>
        <h2 id="nutrient-report-title">Все нутриенты</h2>
        <form className="nutrition-period" onSubmit={submitReport}>
          <div className="export-fields nutrient-report-fields">
            <div>
              <label htmlFor="nutrient-report-days">Период</label>
              <select id="nutrient-report-days" value={reportDaysInput}
                onChange={(event) => setReportDaysInput(event.currentTarget.value === "30" ? 30 : 7)}>
                <option value="7">7 дней</option>
                <option value="30">30 дней</option>
              </select>
            </div>
            <div>
              <label htmlFor="nutrient-report-end">Конец периода</label>
              <input id="nutrient-report-end" type="date" min={reportDaysInput === 7 ? "0001-01-07" : "0001-01-30"}
                max="9999-12-31" value={endDateInput} required onChange={(event) => setEndDateInput(event.currentTarget.value)} />
            </div>
            <button type="submit" disabled={!validWindow}>Показать</button>
          </div>
        </form>
        {reading.kind === "loading" && <p role="status">Загрузка нутриентов…</p>}
        {reading.kind === "error" && (
          <>
            <p role="alert">Не удалось загрузить нутриенты.</p>
            <button type="button" onClick={() => void loadReport(window)}>Повторить</button>
          </>
        )}
        {reading.kind === "ready" && (
          <NutrientReportTable report={reading.data} metric={reportMetric} onSelectMetric={setReportMetric}
            onOpenDay={(date) => void loadDay(date, window)} />
        )}
      </section>
    );
  }

  const { reading } = view;
  return (
    <section aria-labelledby="page-title">
      <button type="button" onClick={onClose}>К истории</button>
      <button type="button" onClick={() => void loadReport({ kind: "report", endDate: view.endDate, days: 7,
        weekEndDate: view.endDate })}>Все нутриенты</button>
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
          <NutritionWeekTable summary={reading.data}
            onOpenDay={(date) => void loadDay(date, { kind: "week", endDate: reading.data.to })} />
        </>
      )}
    </section>
  );
}

function ReportAmount({ day, metric }: { day: NutrientReportDay; metric: string }) {
  if (day.mealCount === 0) return <>Нет записей</>;
  if (metric === "energy") {
    return <CoveredAmount value={energyLabel(day.energyKcal)} count={day.mealsWithEnergy} total={day.mealCount} />;
  }
  if (metric === "protein") {
    const value = day.proteinMg === null ? null : proteinLabel(day.proteinMg.min, day.proteinMg.max, day.proteinEstimated);
    return <CoveredAmount value={value} count={day.mealsWithProtein} total={day.mealCount} />;
  }
  const nutrient = day.nutrients.find(({ code }) => code === metric);
  return nutrient ? (
    <CoveredAmount value={massLabel(nutrient.code, nutrient.amountG)} count={nutrient.mealsWithAmount} total={day.mealCount} />
  ) : <>Нет данных</>;
}

function NutrientReportTable({ report, metric, onSelectMetric, onOpenDay }: {
  report: NutrientReport;
  metric: string;
  onSelectMetric: (code: string) => void;
  onOpenDay: (date: string) => void;
}) {
  const extras = new Set<string>();
  for (const day of report.days) {
    for (const nutrient of day.nutrients) extras.add(nutrient.code);
  }
  const options = ["energy", "protein", ...Array.from(extras).sort()];
  const selected = options.includes(metric) ? metric : "energy";
  return (
    <>
      <p>Период с <time dateTime={report.from}>{report.from}</time> по <time dateTime={report.to}>{report.to}</time>.</p>
      <p>
        <label htmlFor="nutrient-report-metric">Нутриент</label>
        <select id="nutrient-report-metric" className="connection-select" value={selected}
          onChange={(event) => onSelectMetric(event.currentTarget.value)}>
          {options.map((code) => <option key={code} value={code}>{nutrientLabel(code)}</option>)}
        </select>
      </p>
      <table className="nutrition-table" aria-label="Нутриенты по дням">
        <thead><tr><th scope="col">Дата</th><th scope="col">{nutrientLabel(selected)}</th></tr></thead>
        <tbody>
          {report.days.map((day) => (
            <tr key={day.date}>
              <th scope="row">
                {day.mealCount > 0 ? (
                  <button type="button" aria-label={"Открыть записи за " + day.date} onClick={() => onOpenDay(day.date)}>
                    <time dateTime={day.date}>{day.date}</time>
                  </button>
                ) : <time dateTime={day.date}>{day.date}</time>}
              </th>
              <td><ReportAmount day={day} metric={selected} /></td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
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

function FoodDayPreferencesForm({ preferences, session, startRequest, onSessionExpired, onSaved }: {
  preferences: FoodDayPreferences;
  session: Session;
  startRequest: () => AbortSignal;
  onSessionExpired: () => void;
  onSaved: () => void;
}) {
  const [timeZone, setTimeZone] = useState(() => preferences.timeZone ?? Intl.DateTimeFormat().resolvedOptions().timeZone);
  const [bedtime, setBedtime] = useState(preferences.bedtime ?? "");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function save(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const zone = timeZone.trim();
    try {
      new Intl.DateTimeFormat("ru-RU", { timeZone: zone });
    } catch {
      setError("Укажи часовой пояс, например Europe/Moscow.");
      return;
    }
    const signal = startRequest();
    const requestSignal = AbortSignal.any([signal, AbortSignal.timeout(requestTimeoutMs)]);
    setError(null);
    setSaving(true);
    try {
      await setFoodDayPreferences(session, zone, bedtime || null, requestSignal);
      requestSignal.throwIfAborted();
      onSaved();
    } catch (failure) {
      if (signal.aborted) return;
      if (failure instanceof SessionRequired && !requestSignal.aborted) onSessionExpired();
      else setError("Не удалось сохранить границу пищевого дня.");
    } finally {
      if (!signal.aborted) setSaving(false);
    }
  }

  return (
    <details>
      <summary>Настройки пищевого дня</summary>
      <p>Если подтверждённой ночи нет, день сменяется по заданному времени. Пустое время означает 03:00.</p>
      <form className="nutrition-period" onSubmit={(event) => void save(event)}>
        <div className="export-fields nutrient-report-fields">
          <label>Часовой пояс<input type="text" value={timeZone} onChange={(event) => setTimeZone(event.target.value)} required /></label>
          <label>Обычное время окончания дня<input type="time" step="60" value={bedtime} onChange={(event) => setBedtime(event.target.value)} /></label>
          <button type="submit" disabled={saving}>{saving ? "Сохраняю…" : "Сохранить"}</button>
        </div>
      </form>
      {error && <p role="alert">{error}</p>}
    </details>
  );
}

const foodDayBasisLabel = {
  confirmed_wake: "По подтверждённому подъёму",
  recorded_date: "По записанной дате",
  configured_bedtime: "По заданной границе",
  default_boundary: "По границе 03:00",
} as const;

function NutritionDayRecords({ meals, foodDate, bedtime }: {
  meals: NutritionDayMeals["meals"] | FoodDayOverview["meals"];
  foodDate?: string;
  bedtime?: string | null;
}) {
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
                      {foodDayBasisLabel[meal.basis]}{meal.basis === "configured_bedtime" && bedtime && " " + bedtime}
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
