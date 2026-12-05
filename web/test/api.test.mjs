import assert from "node:assert/strict";
import test from "node:test";
import {
  correctPortion, getDiaryAccess, getHabitAccess, getHistory, getLatestWeight, getMCPConnectionIds, getMeal, getMealExport,
  getWeightAccess, mealIdFromFragment, revokeSession, SessionRequired, setDiaryAccess, setHabitAccess, setWeightAccess,
  signIn, validCorrectionRevision, validPortionGrams,
} from "../src/api.ts";

const id = "0e4694f6-7d0a-40f1-95d5-998c720d631d";
const token = "x".repeat(43);
const oldMeal = { id, name: "Тестовый йогурт", date: "2026-11-24", grams: 56, revision: 1 };

test("accepts only a full meal UUID in a meal fragment", () => {
  assert.equal(mealIdFromFragment("#meal=" + id), id);
  assert.equal(mealIdFromFragment("#meal=" + id.toUpperCase()), id);
  for (const fragment of ["", "#" + id, "#meal=", "#meal=../../", "#meal=" + id + "&token=x"]) {
    assert.equal(mealIdFromFragment(fragment), null);
  }
});

test("logs in and fetches the current revision independently of the history snapshot", async (t) => {
  const currentMeal = { ...oldMeal, grams: 28, revision: 2 };
  const accountId = "fixture-account";
  const calls = [];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    if (path === "/v1/auth/sessions") return Response.json({ account_id: accountId, access_token: token }, { status: 201 });
    if (path === "/v1/sync/snapshot") return Response.json({ cursor: "1", meals: [oldMeal] });
    if (path === "/v1/meals/" + id) return Response.json(currentMeal);
    if (path === "/v1/auth/session") return new Response(null, { status: 204 });
    assert.fail("Unexpected request");
  });

  const { signal } = new AbortController();
  const session = await signIn("fixture-key", signal);
  assert.deepEqual(session, { accessToken: token, accountId });
  assert.deepEqual(await getHistory(session, signal), [{ ...oldMeal, prepared: false }]);
  assert.deepEqual(await getMeal(session, id, signal), { ...currentMeal, prepared: false });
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

test("requires a stable nonblank account identifier in the issued session", async (t) => {
  const accountIds = [undefined, "", "  ", 42];
  t.mock.method(globalThis, "fetch", async () =>
    Response.json({ account_id: accountIds.shift(), access_token: token }, { status: 201 }));

  const { signal } = new AbortController();
  for (let attempt = 0; attempt < 4; attempt++) {
    await assert.rejects(signIn("fixture-key", signal), /Invalid session response/);
  }
});

test("handles empty history, a prepared portion without weight, and an expired session", async (t) => {
  const mealWithoutGrams = {
    ...oldMeal,
    prepared_portion: { batch_id: "d0ad2985-b1fb-4e19-84cf-2db050d3184b", fraction: { numerator: 1, denominator: 4 } },
  };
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
  assert.deepEqual(await getMeal(session, id, signal), { ...oldMeal, grams: null, prepared: true });
  await assert.rejects(getHistory(session, signal), SessionRequired);
});

test("reads the account's latest weight through an authenticated, abortable request", async (t) => {
  const measuredAt = "2026-11-24T07:12:34.123456+03:00";
  const latest = { id, measured_at: measuredAt, kilograms: 74.25 };
  const calls = [];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return Response.json({
      latest,
      measurements: [{ ...latest, kilograms: 73 }],
      sync: { enabled: false },
    });
  });

  const { signal } = new AbortController();
  assert.deepEqual(await getLatestWeight({ accessToken: token }, signal), { kilograms: 74.25, measuredAt });
  assert.deepEqual(calls, [["/v1/health/weight?limit=1", {
    cache: "no-store",
    credentials: "omit",
    redirect: "error",
    headers: { Authorization: "Bearer " + token },
    signal,
  }]]);
});

test("distinguishes no weight measurements from expired sessions and invalid replies", async (t) => {
  const replies = [
    Response.json({ latest: null, measurements: [] }),
    new Response(null, { status: 401 }),
    new Response(null, { status: 503 }),
    Response.json({ measurements: [] }),
    Response.json({ latest: { kilograms: "74.25", measured_at: "2026-11-24T07:12:34Z" } }),
    Response.json({ latest: { kilograms: 0, measured_at: "2026-11-24T07:12:34Z" } }),
    Response.json({ latest: { kilograms: 74.25, measured_at: "2026-11-24T07:12:34" } }),
    Response.json({ latest: { kilograms: 74.25, measured_at: "2026-19-24T07:12:34Z" } }),
  ];
  t.mock.method(globalThis, "fetch", async () => replies.shift());

  const { signal } = new AbortController();
  const read = () => getLatestWeight({ accessToken: token }, signal);
  assert.equal(await read(), null);
  await assert.rejects(read(), SessionRequired);
  await assert.rejects(read(), /Unexpected API response/);
  for (let attempt = 0; attempt < 5; attempt++) {
    await assert.rejects(read(), /Invalid latest weight/);
  }
});

test("downloads only CSV through the authenticated history route", async (t) => {
  const csv = "date,name\n2026-11-24,Тестовый йогурт\n";
  const responses = [
    new Response(csv, { headers: { "Content-Type": "text/csv; charset=utf-8" } }),
    new Response("<html>Unexpected success</html>", { headers: { "Content-Type": "text/html" } }),
    new Response(null, { status: 401 }),
  ];
  const calls = [];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return responses.shift();
  });

  const { signal } = new AbortController();
  const session = { accessToken: token };
  const download = () => getMealExport(session, "2026-11-24", "2026-11-30", signal);
  assert.equal(await (await download()).text(), csv);
  await assert.rejects(download(), /Invalid meal export response/);
  await assert.rejects(download(), SessionRequired);
  assert.deepEqual(calls, Array.from({ length: 3 }, () => [
    "/v1/meals/export.csv?from=2026-11-24&to=2026-11-30",
    { cache: "no-store", credentials: "omit", redirect: "error", headers: { Authorization: "Bearer " + token }, signal },
  ]));
});

test("reads configured MCP connections in order with the application session", async (t) => {
  const { signal } = new AbortController();
  const session = { accessToken: token };
  const mockedFetch = t.mock.method(globalThis, "fetch", async () => Response.json({
    connections: [{ client_id: "z-primary" }, { client_id: "a-secondary/+?#&%=;" }],
  }));
  assert.deepEqual(await getMCPConnectionIds(session, signal), ["z-primary", "a-secondary/+?#&%=;"]);
  assert.deepEqual(mockedFetch.mock.calls[0].arguments, ["/v1/mcp/connections", {
    cache: "no-store", credentials: "omit", redirect: "error", headers: { Authorization: "Bearer " + token }, signal,
  }]);
});

test("distinguishes an unavailable MCP catalog from invalid client lists and expired sessions", async (t) => {
  const { signal } = new AbortController();
  const session = { accessToken: token };
  const replies = [
    new Response(null, { status: 403 }),
    new Response(null, { status: 404 }),
    new Response(null, { status: 401 }),
    Response.json({ connections: {} }),
    Response.json({ connections: [{ client_id: "" }] }),
    Response.json({ connections: [{ client_id: "name\n" }] }),
    Response.json({ connections: [{ client_id: "same" }, { client_id: "same" }] }),
  ];
  t.mock.method(globalThis, "fetch", async () => replies.shift());
  assert.deepEqual(await getMCPConnectionIds(session, signal), []);
  assert.deepEqual(await getMCPConnectionIds(session, signal), []);
  await assert.rejects(getMCPConnectionIds(session, signal), SessionRequired);
  await assert.rejects(getMCPConnectionIds(session, signal), /Invalid MCP connections response/);
  for (let i = 0; i < 3; i++) {
    await assert.rejects(getMCPConnectionIds(session, signal), /Invalid MCP connection response/);
  }
});

test("reads and explicitly saves the diary level for the selected client", async (t) => {
  const calls = [];
  const replies = ["off", "events", "transcript", "transcript"];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return Response.json({ access: replies.shift() });
  });
  const { signal } = new AbortController();
  const session = { accessToken: token };
  const primary = "primary";
  const secondary = "other/+?#&%=;";
  assert.equal(await getDiaryAccess(session, primary, signal), "off");
  assert.equal(await getDiaryAccess(session, secondary, signal), "events");
  assert.equal(await setDiaryAccess(session, secondary, "transcript", signal), "transcript");
  assert.equal(await getDiaryAccess(session, secondary, signal), "transcript");
  const common = { cache: "no-store", credentials: "omit", redirect: "error", signal };
  const headers = { Authorization: "Bearer " + token };
  const secondaryPath = "/v1/mcp/connections/diary?client_id=other%2F%2B%3F%23%26%25%3D%3B";
  const readSecondary = [secondaryPath, { ...common, headers }];
  assert.deepEqual(calls, [["/v1/mcp/connections/diary?client_id=primary", { ...common, headers }], readSecondary, [
    secondaryPath,
    { ...common, method: "PUT", headers: { ...headers, "Content-Type": "application/json" }, body: '{"access":"transcript"}' },
  ], readSecondary]);
});

test("distinguishes inaccessible diary settings from an expired session and an unconfirmed save", async (t) => {
  const replies = [
    () => new Response(null, { status: 403 }),
    () => new Response("route not found", { status: 404 }),
    () => new Response(null, { status: 401 }),
    () => Response.json({ access: "unknown" }),
    () => Response.json({ access: "off", extra: 1 }),
    () => new Response("broken JSON"),
    () => Response.json({ access: "events" }),
    () => { throw new TypeError("Response lost"); },
    () => Response.json({ access: "transcript" }),
    () => new Response(null, { status: 403 }),
    () => new Response(null, { status: 401 }),
  ];
  t.mock.method(globalThis, "fetch", async () => replies.shift()());
  const { signal } = new AbortController();
  const session = { accessToken: token };
  const clientId = "secondary";
  assert.equal(await getDiaryAccess(session, clientId, signal), null);
  assert.equal(await getDiaryAccess(session, clientId, signal), null);
  await assert.rejects(getDiaryAccess(session, clientId, signal), SessionRequired);
  await assert.rejects(getDiaryAccess(session, clientId, signal), /Invalid diary access response/);
  await assert.rejects(getDiaryAccess(session, clientId, signal), /Invalid diary access response/);
  await assert.rejects(getDiaryAccess(session, clientId, signal), SyntaxError);
  await assert.rejects(setDiaryAccess(session, clientId, "transcript", signal), /Unexpected saved diary access/);
  await assert.rejects(setDiaryAccess(session, clientId, "transcript", signal), TypeError);
  assert.equal(await getDiaryAccess(session, clientId, signal), "transcript");
  assert.equal(await setDiaryAccess(session, clientId, "off", signal), null);
  await assert.rejects(setDiaryAccess(session, clientId, "off", signal), SessionRequired);
});

const grantSwitches = [
  { grant: "habit", path: "/v1/mcp/grant/habits", getAccess: getHabitAccess, setAccess: setHabitAccess },
  { grant: "weight", path: "/v1/mcp/grant/weight", getAccess: getWeightAccess, setAccess: setWeightAccess },
];

for (const { grant, path, getAccess, setAccess } of grantSwitches) {
  test(`reads and changes ${grant} access using only its own grant route`, async (t) => {
    const calls = [];
    const replies = [false, true, false];
    t.mock.method(globalThis, "fetch", async (path, init) => {
      calls.push([path, init]);
      return Response.json({ enabled: replies.shift() });
    });
    const { signal } = new AbortController();
    const session = { accessToken: token };
    assert.equal(await getAccess(session, signal), false);
    assert.equal(await setAccess(session, true, signal), true);
    assert.equal(await setAccess(session, false, signal), false);
    const common = { cache: "no-store", credentials: "omit", redirect: "error", signal };
    const headers = { Authorization: "Bearer " + token };
    assert.deepEqual(calls, [
      [path, { ...common, headers }],
      [path, {
        ...common, method: "PUT", headers: { ...headers, "Content-Type": "application/json" }, body: '{"enabled":true}',
      }],
      [path, {
        ...common, method: "PUT", headers: { ...headers, "Content-Type": "application/json" }, body: '{"enabled":false}',
      }],
    ]);
  });

  test(`distinguishes unavailable ${grant} access, expired sessions, and unconfirmed saves`, async (t) => {
    const replies = [
      new Response(null, { status: 403 }),
      new Response("route not found", { status: 404 }),
      new Response(null, { status: 401 }),
      Response.json({ enabled: null }),
      Response.json({ enabled: "false" }),
      Response.json({ enabled: false, extra: true }),
      Response.json({ enabled: false }),
      new Response(null, { status: 403 }),
      new Response(null, { status: 401 }),
    ];
    t.mock.method(globalThis, "fetch", async () => replies.shift());
    const { signal } = new AbortController();
    const session = { accessToken: token };
    assert.equal(await getAccess(session, signal), null);
    assert.equal(await getAccess(session, signal), null);
    await assert.rejects(getAccess(session, signal), SessionRequired);
    for (let attempt = 0; attempt < 3; attempt++) {
      await assert.rejects(getAccess(session, signal), { message: `Invalid ${grant} access response` });
    }
    await assert.rejects(setAccess(session, true, signal), { message: `Unexpected saved ${grant} access` });
    assert.equal(await setAccess(session, true, signal), null);
    await assert.rejects(setAccess(session, true, signal), SessionRequired);
  });
}

const correction = Object.freeze({ mealId: id, grams: 28, revision: 1, idempotencyKey: "test-correction-1" });
const correctedMeal = { ...oldMeal, grams: correction.grams, revision: 2 };

test("retries a lost or malformed reply with exactly the same correction command", async (t) => {
  const calls = [];
  const replies = [
    () => { throw new TypeError("Response lost"); },
    () => Response.json({ ...correctedMeal, grams: 60 }),
    () => Response.json({ ...correctedMeal, revision: 3 }),
    () => Response.json({ ...correctedMeal, id: "4c6cb61b-e122-48f4-afc2-c43d4c65efde" }),
    () => Response.json(correctedMeal),
  ];
  t.mock.method(globalThis, "fetch", async (path, init) => {
    calls.push([path, init]);
    return replies.shift()();
  });

  const { signal } = new AbortController();
  const session = { accessToken: token };
  await assert.rejects(correctPortion(session, correction, signal), TypeError);
  for (let attempt = 0; attempt < 3; attempt++) {
    await assert.rejects(correctPortion(session, correction, signal), /Invalid correction receipt/);
  }
  assert.deepEqual(await correctPortion(session, correction, signal), {
    kind: "accepted", meal: { ...correctedMeal, prepared: false },
  });
  assert.deepEqual(calls, Array.from({ length: 5 }, () => ["/v1/meals/" + id + "/portion", {
    method: "PATCH",
    cache: "no-store",
    credentials: "omit",
    redirect: "error",
    headers: {
      Authorization: "Bearer " + token,
      "Content-Type": "application/json",
      "Idempotency-Key": correction.idempotencyKey,
    },
    body: '{"grams":28,"revision":1}',
    signal,
  }]));
});

test("distinguishes a conflict with current data from rejection and expired session", async (t) => {
  const current = { ...oldMeal, grams: 46, revision: 3 };
  const replies = [
    Response.json({ code: "revision_conflict", current }, { status: 409 }),
    new Response(null, { status: 400 }),
    new Response(null, { status: 404 }),
    Response.json({ code: "operation_id_reused" }, { status: 409 }),
    Response.json({ code: "prepared_portion_requires_fraction" }, { status: 409 }),
    Response.json({ code: "revision_conflict" }, { status: 409 }),
    new Response(null, { status: 401 }),
  ];
  t.mock.method(globalThis, "fetch", async () => replies.shift());
  const { signal } = new AbortController();
  const session = { accessToken: token };
  assert.deepEqual(await correctPortion(session, correction, signal), {
    kind: "conflict", current: { ...current, prepared: false },
  });
  for (const reason of ["invalid-request", "not-found", "operation-key-reused", "prepared-portion"]) {
    assert.deepEqual(await correctPortion(session, correction, signal), { kind: "rejected", reason });
  }
  await assert.rejects(correctPortion(session, correction, signal), /Invalid meal response/);
  await assert.rejects(correctPortion(session, correction, signal), SessionRequired);
});

test("rejects invalid grams or a revision without a safe successor before a request", async (t) => {
  t.mock.method(globalThis, "fetch", async () => assert.fail("Invalid corrections must not reach HTTP"));
  assert.equal(validPortionGrams(1), true);
  assert.equal(validPortionGrams(100_000), true);
  assert.equal(validCorrectionRevision(1), true);
  assert.equal(validCorrectionRevision(Number.MAX_SAFE_INTEGER - 1), true);
  const session = { accessToken: token };
  const { signal } = new AbortController();
  for (const invalid of [
    ...[0, 1.5, 100_001, Number.NaN].map((grams) => ({ ...correction, grams })),
    ...[0, 1.5, Number.MAX_SAFE_INTEGER].map((revision) => ({ ...correction, revision })),
  ]) {
    assert.deepEqual(await correctPortion(session, invalid, signal), { kind: "rejected", reason: "invalid-request" });
  }
});
