import assert from "node:assert/strict";
import test from "node:test";
import { getNutritionDayMeals, getNutritionWeek, nutritionWeekStart, SessionRequired } from "../src/api.ts";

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
