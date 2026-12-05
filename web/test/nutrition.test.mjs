import assert from "node:assert/strict";
import test from "node:test";
import {
  getHistory, getNutrientReport, getNutritionDayMeals, getNutritionWeek, nutritionReportStart, nutritionWeekStart, SessionRequired,
} from "../src/api.ts";

const session = { accessToken: "x".repeat(43) };
const dates = ["2024-12-29", "2024-12-30", "2024-12-31", "2025-01-01", "2025-01-02", "2025-01-03", "2025-01-04"];
const from = dates[0];
const to = dates[6];
const knownMealId = "0e4694f6-7d0a-40f1-95d5-998c720d631d";
const unknownMealId = "5c24d091-4cf0-4b56-886b-58fd41753f29";

function weekResponse() {
  const empty = { meal_count: 0, meals_with_energy: 0, known_energy_kcal: null, meals_with_protein: 0,
    meals_with_estimated_protein: 0, known_protein_mg: null };
  const days = dates.map((date) => ({ date, ...empty }));
  Object.assign(days[0], {
    meal_count: 2, meals_with_energy: 1, known_energy_kcal: "56759212534490928043.076923",
    meals_with_protein: 1, meals_with_estimated_protein: 1, known_protein_mg: 20000,
    total_protein_mg: { min: 28000, max: 32000 },
  });
  Object.assign(days[1], {
    meal_count: 1, meals_with_energy: 1, known_energy_kcal: "0", meals_with_protein: 1, known_protein_mg: 0,
    total_protein_mg: { min: 0, max: 0 },
  });
  days[2].meal_count = 1;
  return { from, to, days };
}

function nutrientReportResponse(length = 7) {
  const week = weekResponse();
  const days = week.days.map((day) => ({ ...day, nutrients: [] }));
  days[0].nutrients.push({ nutrient_code: "iodine", known_amount_g: "0.0000003125", meals_with_amount: 1 });
  days[1].nutrients.push({ nutrient_code: "iron", known_amount_g: "0", meals_with_amount: 1 });
  if (length === 7) return { ...week, days };
  const earlier = Array.from({ length: 23 }, (_, offset) => ({
    ...days[3], date: "2024-12-" + String(offset + 6).padStart(2, "0"),
  }));
  return { from: "2024-12-06", to, days: [...earlier, ...days] };
}

test("reads exact calorie strings, independent coverage, and distinct unknown, empty and zero values", async (t) => {
  const calls = [];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return Response.json(weekResponse());
  });

  const { signal } = new AbortController();
  const week = await getNutritionWeek(session, to, signal);
  assert.deepEqual(week.days.map(({ date }) => date), dates);
  assert.deepEqual(week.days[0], {
    date: from, mealCount: 2, energyKcal: "56759212534490928043.076923", mealsWithEnergy: 1,
    proteinMg: { min: 28000, max: 32000 }, proteinEstimated: true, mealsWithProtein: 2,
  });
  assert.equal(week.days[1].energyKcal, "0");
  assert.equal(week.days[1].proteinMg.min, 0);
  assert.equal(week.days[2].mealCount, 1);
  assert.equal(week.days[2].energyKcal, null);
  assert.equal(week.days[2].proteinMg, null);
  assert.equal(week.days[3].mealCount, 0);
  assert.deepEqual(calls, [["/v1/nutrition/weeks/" + to, {
    cache: "no-store", credentials: "omit", redirect: "error", headers: { Authorization: "Bearer " + session.accessToken },
    signal,
  }]]);
});

test("rejects unsupported dates, displaced week days and inconsistent coverage", async (t) => {
  assert.equal(nutritionWeekStart("2024-03-03"), "2024-02-26");
  assert.equal(nutritionWeekStart("0001-01-07"), "0001-01-01");
  assert.equal(nutritionWeekStart("0001-01-06"), null);
  assert.equal(nutritionWeekStart("2025-02-29"), null);

  const wrongDay = weekResponse();
  wrongDay.days[1].date = from;
  const wrongCoverage = weekResponse();
  wrongCoverage.days[0].meals_with_estimated_protein = 2;
  const replies = [wrongDay, wrongCoverage];
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json(replies.shift()));

  const { signal } = new AbortController();
  await assert.rejects(getNutritionWeek(session, "0001-01-06", signal), /Invalid nutrition week end date/);
  await assert.rejects(getNutritionWeek(session, to, signal), /Invalid nutrition week date/);
  await assert.rejects(getNutritionWeek(session, to, signal), /Invalid protein coverage/);
  assert.equal(fetch.mock.callCount(), 2);
});

test("reads either report window with the same coverage and exact decimal strings", async (t) => {
  const calls = [];
  const replies = [nutrientReportResponse(), nutrientReportResponse(30)];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return Response.json(replies.shift());
  });

  const { signal } = new AbortController();
  const week = await getNutrientReport(session, to, 7, signal);
  const month = await getNutrientReport(session, to, 30, signal);
  assert.equal(week.from, from);
  assert.equal(month.from, "2024-12-06");
  assert.equal(month.days.length, 30);
  assert.deepEqual(month.days.slice(-7), week.days);
  assert.equal(week.days[0].proteinEstimated, true);
  assert.deepEqual(week.days[0].nutrients, [{ code: "iodine", amountG: "0.0000003125", mealsWithAmount: 1 }]);
  assert.deepEqual(week.days[1].nutrients, [{ code: "iron", amountG: "0", mealsWithAmount: 1 }]);
  assert.equal(week.days[2].mealCount, 1);
  assert.deepEqual(week.days[2].nutrients, []);
  assert.equal(week.days[3].mealCount, 0);
  assert.deepEqual(week.days[3].nutrients, []);
  const request = { cache: "no-store", credentials: "omit", redirect: "error", signal,
    headers: { Authorization: "Bearer " + session.accessToken } };
  assert.deepEqual(calls, [
    ["/v1/nutrition/report/" + to + "?days=7", request],
    ["/v1/nutrition/report/" + to + "?days=30", request],
  ]);
});

test("rejects invalid report periods before making a request", async (t) => {
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json(nutrientReportResponse()));
  const { signal } = new AbortController();
  assert.equal(nutritionReportStart("2024-03-01", 7), "2024-02-24");
  assert.equal(nutritionReportStart("2024-03-01", 30), "2024-02-01");
  assert.equal(nutritionReportStart("0001-01-30", 30), "0001-01-01");
  for (const [endDate, days] of [["0001-01-29", 30], ["2025-02-29", 7], [to, 14]]) {
    assert.equal(nutritionReportStart(endDate, days), null);
    await assert.rejects(getNutrientReport(session, endDate, days, signal), /Invalid nutrient report period/);
  }
  assert.equal(fetch.mock.callCount(), 0);
});

test("rejects malformed report dates, amounts and coverage and propagates session expiry", async (t) => {
  const { signal } = new AbortController();
  const mutationCases = [
    ["wrong window start", (report) => { report.from = to; }, /Invalid nutrient report response/],
    ["wrong window length", (report) => { report.days.pop(); }, /Invalid nutrient report response/],
    ["repeated date", (report) => { report.days[1].date = from; }, /Invalid nutrition week date/],
    ["missing nutrients", (report) => { delete report.days[0].nutrients; }, /Invalid nutrient report amounts/],
    ["duplicate nutrient", (report) => { report.days[0].nutrients.push(report.days[0].nutrients[0]); },
      /Invalid nutrient report amount/],
    ...[
      { nutrient_code: "Iron" }, { nutrient_code: "protein" }, { known_amount_g: 0 }, { known_amount_g: "1e-7" },
      { known_amount_g: "0.0000000000001" }, { meals_with_amount: 0 }, { meals_with_amount: 3 },
    ].map((invalid) => [JSON.stringify(invalid), (report) => Object.assign(report.days[0].nutrients[0], invalid),
      /Invalid nutrient report amount/]),
  ];
  const replies = mutationCases.map(([, mutate]) => {
    const report = nutrientReportResponse();
    mutate(report);
    return Response.json(report);
  });
  replies.push(new Response(null, { status: 401 }));
  t.mock.method(globalThis, "fetch", async () => replies.shift());
  for (const [problem, , error] of mutationCases) {
    await assert.rejects(getNutrientReport(session, to, 7, signal), error, problem);
  }
  await assert.rejects(getNutrientReport(session, to, 7, signal), SessionRequired);
});

test("reads contributions for the requested day and distinguishes empty lists from session expiry", async (t) => {
  const calls = [];
  const replies = [
    Response.json({ date: from, meals: [
      { id: knownMealId, name: "Известный вклад", energy_kcal: "0", protein_mg: 0, estimated_protein_mg: null },
      { id: unknownMealId, name: "Оценка белка", energy_kcal: null, protein_mg: null, estimated_protein_mg: { min: 800, max: 1000 } },
    ] }),
    Response.json({ date: from, meals: [] }),
    Response.json({ date: to, meals: [] }),
    new Response(null, { status: 401 }),
  ];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return replies.shift();
  });

  const { signal } = new AbortController();
  const read = () => getNutritionDayMeals(session, from, signal);
  const { date, meals } = await read();
  assert.equal(date, from);
  assert.deepEqual(meals[0], {
    id: knownMealId, name: "Известный вклад", energyKcal: "0", proteinMg: 0, estimatedProteinMg: null,
  });
  assert.deepEqual(meals[1], {
    id: unknownMealId, name: "Оценка белка", energyKcal: null, proteinMg: null, estimatedProteinMg: { min: 800, max: 1000 },
  });
  assert.deepEqual((await read()).meals, []);
  await assert.rejects(read(), /Invalid nutrition day response/);
  await assert.rejects(read(), SessionRequired);
  assert.deepEqual(calls[0], ["/v1/nutrition/days/" + from + "/meals", {
    cache: "no-store", credentials: "omit", redirect: "error", headers: { Authorization: "Bearer " + session.accessToken },
    signal,
  }]);
});

test("keeps the day total and meal history in sync across a meal's revisions and removal", async (t) => {
  const lifecycleDays = [18, 19, 20, 21, 22, 23, 24].map((day) => "2026-11-" + day);
  const date = lifecycleDays.at(-1);
  const firstDay = lifecycleDays[0];
  const dayPath = "/v1/nutrition/days/" + date + "/meals";
  const weekPath = "/v1/nutrition/weeks/" + date;
  const control = { id: knownMealId, name: "Контрольный приём", date, grams: 100, revision: 1 };
  const created = { id: "306d0853-f15f-45d7-b5cc-33236dc4474b", name: "Тестовый приём", date, grams: 50, revision: 1 };
  const corrected = { ...created, grams: 75, revision: 2 };
  const { signal } = new AbortController();

  let state;
  t.mock.method(globalThis, "fetch", async (path, init) => {
    assert.equal(init.cache, "no-store");
    if (path === "/v1/sync/snapshot") return Response.json({ cursor: state.cursor, meals: state.history });
    if (path === dayPath) return Response.json({ date, meals: state.contributions });
    if (path === weekPath) {
      const empty = { meal_count: 0, meals_with_energy: 0, known_energy_kcal: null, meals_with_protein: 0,
        meals_with_estimated_protein: 0, known_protein_mg: null };
      const days = lifecycleDays.map((date) => ({ date, ...empty }));
      Object.assign(days.at(-1), {
        meal_count: state.history.length,
        meals_with_protein: state.history.length,
        known_protein_mg: state.total,
        total_protein_mg: { min: state.total, max: state.total },
      });
      return Response.json({ from: firstDay, to: date, days });
    }
    assert.fail("Unexpected request: " + path);
  });

  const contribution = (meal, protein) => ({
    id: meal.id, name: meal.name, energy_kcal: null, protein_mg: protein, estimated_protein_mg: null,
  });
  const steps = [
    { cursor: "1", target: null, protein: null, total: 10_000 },
    { cursor: "2", target: created, protein: 5_000, total: 15_000 },
    { cursor: "3", target: corrected, protein: 7_500, total: 17_500 },
    { cursor: "4", target: null, protein: null, total: 10_000 },
  ];
  for (const { cursor, target, protein, total } of steps) {
    const history = [control];
    const contributions = [contribution(control, 10_000)];
    if (target !== null) {
      history.push(target);
      contributions.push(contribution(target, protein));
    }
    state = { cursor, history, contributions, total };
    for (let attempt = 0; attempt < 2; attempt++) {
      const historyRows = await getHistory(session, signal);
      const dayMeals = await getNutritionDayMeals(session, date, signal);
      const dayTotal = (await getNutritionWeek(session, date, signal)).days.at(-1);
      assert.deepEqual(historyRows, history.map((meal) => ({ ...meal, prepared: false })));
      assert.deepEqual(dayMeals.meals.map((meal) => [meal.id, meal.proteinMg]),
        contributions.map((item) => [item.id, item.protein_mg]));
      assert.equal(dayTotal.date, date);
      assert.equal(dayTotal.mealCount, history.length);
      assert.equal(dayTotal.mealsWithProtein, history.length);
      assert.deepEqual(dayTotal.proteinMg, { min: total, max: total });
    }
  }
});
