import assert from "node:assert/strict";
import test from "node:test";
import { getHistory, getMeal, revokeSession, SessionRequired, signIn } from "../src/api.ts";

const id = "0e4694f6-7d0a-40f1-95d5-998c720d631d";
const token = "x".repeat(43);
const oldMeal = { id, name: "Тестовый йогурт", date: "2026-11-24", grams: 56, revision: 1 };

test("logs in and fetches the current revision independently of the history snapshot", async (t) => {
  const currentMeal = { ...oldMeal, grams: 28, revision: 2 };
  const calls = [];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    if (path === "/v1/auth/sessions") return Response.json({ access_token: token }, { status: 201 });
    if (path === "/v1/sync/snapshot") return Response.json({ cursor: "1", meals: [oldMeal] });
    if (path === "/v1/meals/" + id) return Response.json(currentMeal);
    if (path === "/v1/auth/session") return new Response(null, { status: 204 });
    assert.fail("Unexpected request");
  });

  const { signal } = new AbortController();
  const session = await signIn("fixture-key", signal);
  assert.deepEqual(await getHistory(session, signal), [oldMeal]);
  assert.deepEqual(await getMeal(session, id, signal), currentMeal);
  await revokeSession(session, signal);

  assert.deepEqual(calls.map(([path, init]) => [init.method ?? "GET", path]), [
    ["POST", "/v1/auth/sessions"],
    ["GET", "/v1/sync/snapshot"],
    ["GET", "/v1/meals/" + id],
    ["DELETE", "/v1/auth/session"],
  ]);
  assert.deepEqual(JSON.parse(calls[0][1].body), { credential: "fixture-key" });
  assert.deepEqual(calls[0][1].headers, { "Content-Type": "application/json" });
  for (const [, init] of calls) {
    assert.equal(init.signal, signal);
    assert.equal(init.cache, "no-store");
    assert.equal(init.credentials, "omit");
    assert.equal(init.redirect, "error");
  }
  for (const [, init] of calls.slice(1)) assert.equal(init.headers.Authorization, "Bearer " + token);
});

test("handles empty history, missing weight, and an expired session", async (t) => {
  const mealWithoutGrams = { ...oldMeal };
  delete mealWithoutGrams.grams;
  const responses = [
    Response.json({ cursor: "0", meals: [] }),
    Response.json(mealWithoutGrams),
    new Response(null, { status: 401 }),
  ];
  t.mock.method(globalThis, "fetch", async () => responses.shift());

  const { signal } = new AbortController();
  const session = { accessToken: token };
  assert.deepEqual(await getHistory(session, signal), []);
  assert.deepEqual(await getMeal(session, id, signal), { ...oldMeal, grams: null });
  await assert.rejects(getHistory(session, signal), SessionRequired);
});
