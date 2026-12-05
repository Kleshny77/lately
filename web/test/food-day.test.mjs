import assert from "node:assert/strict";
import test from "node:test";
import { getFoodDayOverview, SessionRequired, setFoodDayPreferences } from "../src/api.ts";

const session = { accessToken: "x".repeat(43) };
const date = "2026-11-24";
const previousDate = "2026-11-23";
const untimed = {
  id: "5c24d091-4cf0-4b56-886b-58fd41753f29", name: "Приём без времени",
  recorded_date: date, consumed_at: null, basis: "recorded_date",
  energy_kcal: null, protein_mg: null, estimated_protein_mg: null,
};
const fallback = {
  summary: { date, meal_count: 1, meals_with_energy: 0, known_energy_kcal: null,
    meals_with_protein: 0, meals_with_estimated_protein: 0, known_protein_mg: null },
  meals: [untimed],
};

test("refreshes the food day across confirmation, correction and revocation", async (t) => {
  const shifted = {
    id: "0e4694f6-7d0a-40f1-95d5-998c720d631d", name: "Ночной перекус", recorded_date: previousDate,
    consumed_at: "2026-11-24T02:00:00Z", basis: "confirmed_wake",
    energy_kcal: "120.125", protein_mg: 7500, estimated_protein_mg: null,
  };
  const knownZero = {
    id: "00bedb78-a7f9-48fc-b8ea-395f29eab6e2", name: "Вода", recorded_date: previousDate,
    consumed_at: "2026-11-24T04:30:00Z", basis: "confirmed_wake",
    energy_kcal: "0", protein_mg: 0, estimated_protein_mg: null,
  };
  const confirmed = {
    summary: { date, meal_count: 3, meals_with_energy: 2, known_energy_kcal: "120.125",
      meals_with_protein: 2, meals_with_estimated_protein: 0, known_protein_mg: 7500,
      total_protein_mg: { min: 7500, max: 7500 } },
    meals: [shifted, knownZero, untimed],
  };
  const corrected = {
    summary: { date, meal_count: 2, meals_with_energy: 1, known_energy_kcal: "0",
      meals_with_protein: 1, meals_with_estimated_protein: 0, known_protein_mg: 0,
      total_protein_mg: { min: 0, max: 0 } },
    meals: [knownZero, untimed],
  };
  const replies = [fallback, confirmed, corrected, fallback];
  const calls = [];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return Response.json(replies.shift());
  });

  const { signal } = new AbortController();
  const refresh = () => getFoodDayOverview(session, date, signal);
  const before = await refresh();
  assert.equal(before.summary.energyKcal, null);
  assert.equal(before.summary.proteinMg, null);
  assert.deepEqual(before.meals[0], {
    id: untimed.id, name: untimed.name, recordedDate: date, consumedAt: null, basis: "recorded_date",
    energyKcal: null, proteinMg: null, estimatedProteinMg: null,
  });
  const afterConfirmation = await refresh();
  assert.deepEqual(afterConfirmation.meals.map(({ id }) => id), [shifted.id, knownZero.id, untimed.id]);
  assert.equal(afterConfirmation.meals[0].basis, "confirmed_wake");
  assert.equal(afterConfirmation.meals[0].recordedDate, previousDate);
  assert.equal(afterConfirmation.meals[0].consumedAt, shifted.consumed_at);
  assert.equal(afterConfirmation.summary.energyKcal, "120.125");
  assert.deepEqual(afterConfirmation.summary.proteinMg, { min: 7500, max: 7500 });
  const afterCorrection = await refresh();
  assert.deepEqual(afterCorrection.meals.map(({ id }) => id), [knownZero.id, untimed.id]);
  assert.equal(afterCorrection.summary.energyKcal, "0");
  assert.deepEqual(afterCorrection.summary.proteinMg, { min: 0, max: 0 });
  assert.equal(afterCorrection.summary.mealsWithProtein, 1);
  assert.deepEqual(await refresh(), before);
  assert.deepEqual(calls, Array.from({ length: 4 }, () => ["/v1/nutrition/food-days/" + date + "/overview", {
    cache: "no-store", credentials: "omit", redirect: "error", headers: { Authorization: "Bearer " + session.accessToken },
    signal,
  }]));
});

test("rejects inconsistent food day responses and reports session expiry", async (t) => {
  const { summary } = fallback;
  const replies = [
    Response.json({ summary: { ...summary, date: "2026-11-25" }, meals: [untimed] }),
    Response.json({ summary, meals: [{ ...untimed, basis: "confirmed_wake" }] }),
    Response.json({ summary, meals: [] }),
    Response.json({ summary: { ...summary, meal_count: 2 }, meals: [untimed, untimed] }),
    new Response(null, { status: 401 }),
  ];
  const fetch = t.mock.method(globalThis, "fetch", async () => replies.shift());
  const { signal } = new AbortController();
  const read = () => getFoodDayOverview(session, date, signal);
  await assert.rejects(getFoodDayOverview(session, "2026-02-29", signal), /Invalid food day date/);
  assert.equal(fetch.mock.callCount(), 0);
  await assert.rejects(read(), /Invalid nutrition week date/);
  await assert.rejects(read(), /Invalid food day meal basis/);
  await assert.rejects(read(), /Invalid food day coverage/);
  await assert.rejects(read(), /Invalid food day coverage/);
  await assert.rejects(read(), SessionRequired);
});

test("takes the fallback basis and boundary settings from the server", async (t) => {
  const timed = { ...untimed, recorded_date: previousDate, consumed_at: "2026-11-24T00:00:00Z" };
  const replies = [
    { ...fallback, meals: [{ ...timed, basis: "default_boundary" }], preferences: { time_zone: "Europe/Moscow", bedtime: null } },
    { time_zone: "Europe/Moscow", bedtime: "02:30" },
    { ...fallback, meals: [{ ...timed, basis: "configured_bedtime" }], preferences: { time_zone: "Europe/Moscow", bedtime: "02:30" } },
    { ...fallback, meals: [{ ...timed, basis: "configured_bedtime" }], preferences: { time_zone: "Europe/Moscow", bedtime: null } },
  ];
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json(replies.shift()));
  const { signal } = new AbortController();
  const defaults = await getFoodDayOverview(session, date, signal);
  assert.equal(defaults.meals[0].basis, "default_boundary");
  assert.deepEqual(defaults.preferences, { timeZone: "Europe/Moscow", bedtime: null });

  assert.deepEqual(await setFoodDayPreferences(session, "Europe/Moscow", "02:30", signal), {
    timeZone: "Europe/Moscow", bedtime: "02:30",
  });
  const [path, request] = fetch.mock.calls[1].arguments;
  assert.equal(path, "/v1/nutrition/food-day-preferences");
  assert.equal(request.method, "PUT");
  assert.equal(request.headers.Authorization, "Bearer " + session.accessToken);
  assert.deepEqual(JSON.parse(request.body), { time_zone: "Europe/Moscow", bedtime: "02:30" });

  const configured = await getFoodDayOverview(session, date, signal);
  assert.equal(configured.meals[0].basis, "configured_bedtime");
  assert.equal(configured.preferences.bedtime, "02:30");
  await assert.rejects(getFoodDayOverview(session, date, signal), /Invalid food day fallback basis/);
});
