import assert from "node:assert/strict";
import test from "node:test";
import { getImportedHistory, SessionRequired } from "../src/api.ts";
import viteConfig from "../vite.config.mjs";

const session = { accessToken: "x".repeat(43), accountId: "fixture" };
const fixture = {
  id: "archive-fixture-1",
  date: "2026-01-03",
  name: "Тестовая порция",
  portion: "150 г",
  time: null,
  calories: 32.5,
  protein_g: null,
  fat_g: 0,
  carbs_g: 8,
};

test("reads imported history with session authorization, preserving zeros and unknown values", async t => {
  const { signal } = new AbortController();
  t.mock.method(globalThis, "fetch", async (path, init) => {
    assert.equal(path, "/v1/history/imported");
    assert.equal(init.method ?? "GET", "GET");
    assert.deepEqual(init.headers, { Authorization: "Bearer " + session.accessToken });
    assert.equal(init.signal, signal);
    assert.equal(init.cache, "no-store");
    assert.equal(init.credentials, "omit");
    return Response.json({ meals: [fixture] });
  });
  assert.deepEqual(await getImportedHistory(session, signal), [fixture]);
});

test("preserves an undated meal alongside a dated meal", async t => {
  const undatedMeal = { ...fixture, id: "archive-fixture-2", date: null };
  t.mock.method(globalThis, "fetch", async () => Response.json({ meals: [undatedMeal, fixture] }));
  assert.deepEqual(await getImportedHistory(session, new AbortController().signal), [undatedMeal, fixture]);
});

test("handles empty archive and expired session", async t => {
  const responses = [Response.json({ meals: [] }), new Response(null, { status: 401 })];
  t.mock.method(globalThis, "fetch", async () => responses.shift());
  const { signal } = new AbortController();
  assert.deepEqual(await getImportedHistory(session, signal), []);
  await assert.rejects(getImportedHistory(session, signal), SessionRequired);
});

test("rejects malformed or duplicate imported meal rows", async t => {
  const responses = [
    { meals: [{ ...fixture, date: "2026-02-31" }] },
    { meals: [{ ...fixture, date: undefined }] },
    { meals: [{ ...fixture, calories: "32.5" }] },
    { meals: [{ ...fixture, fat_g: -1 }] },
    { meals: [{ ...fixture, protein_g: undefined }] },
    { meals: [fixture, fixture] },
  ];
  t.mock.method(globalThis, "fetch", async () => Response.json(responses.shift()));
  const { signal } = new AbortController();
  for (let attempt = 0; attempt < 6; attempt++) {
    await assert.rejects(getImportedHistory(session, signal), /Invalid imported meal response/);
  }
});

test("proxies only the exact imported history GET route", () => {
  const proxyFor = path => Object.entries(viteConfig.server.proxy)
    .find(([pattern]) => new RegExp(pattern).test(path))?.[1];
  const route = proxyFor("/v1/history/imported");
  assert.ok(route);
  assert.equal(route.bypass({ method: "GET" }), undefined);
  for (const method of ["POST", "PUT", "DELETE", "PATCH"]) {
    assert.equal(route.bypass({ method }), false);
  }
  assert.equal(proxyFor("/v1/history/imported?account=other"), undefined);
  assert.equal(proxyFor("/v1/history/imported/other"), undefined);
});
