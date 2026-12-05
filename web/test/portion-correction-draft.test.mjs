import assert from "node:assert/strict";
import test from "node:test";
import {
  forgetPendingPortionCorrection, mostRecentMeal, readPendingPortionCorrection, rememberPendingPortionCorrection,
} from "../src/api.ts";

const accountId = "fixture-account";
const secondAccountId = "other-fixture-account";
const otherMealId = "52ea90f2-683b-4ccd-be42-0a471cf1f70f";
const command = {
  mealId: "0e4694f6-7d0a-40f1-95d5-998c720d631d",
  grams: 100,
  revision: 1,
  idempotencyKey: "06a93334-6c8c-4959-9162-b48b16838683",
};

function replaceSessionStorage(t, descriptor) {
  const original = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");
  Object.defineProperty(globalThis, "sessionStorage", { configurable: true, ...descriptor });
  t.after(() => {
    if (original === undefined) {
      Reflect.deleteProperty(globalThis, "sessionStorage");
    } else {
      Object.defineProperty(globalThis, "sessionStorage", original);
    }
  });
}

function mockSessionStorage(t) {
  const values = new Map();
  replaceSessionStorage(t, {
    value: {
      getItem: (key) => values.get(key) ?? null,
      setItem: (key, value) => values.set(key, value),
      removeItem: (key) => values.delete(key),
    },
  });
  return values;
}

test("restores only durable correction fields for the same account and meal", (t) => {
  const storage = mockSessionStorage(t);
  const extraFields = { ...command, accessToken: "fixture-token", name: "Тестовое блюдо" };
  assert.equal(rememberPendingPortionCorrection(accountId, extraFields), extraFields);
  assert.deepEqual(Array.from(storage.values(), JSON.parse), [command]);
  assert.deepEqual(readPendingPortionCorrection(accountId, command.mealId.toUpperCase()), command);
  assert.equal(readPendingPortionCorrection(secondAccountId, command.mealId), null);
  assert.equal(readPendingPortionCorrection(accountId, otherMealId), null);
});

test("keeps the first pending command and only clears a matching account, meal and key", (t) => {
  const storage = mockSessionStorage(t);
  const newer = { ...command, grams: 120, idempotencyKey: "dcc02efb-c682-483a-92e9-ef9a610d7b3b" };
  rememberPendingPortionCorrection(accountId, command);

  assert.equal(rememberPendingPortionCorrection(accountId, command), command);
  assert.deepEqual(rememberPendingPortionCorrection(accountId, newer), command);
  assert.deepEqual(rememberPendingPortionCorrection(accountId, { ...command, grams: 120 }), command);
  forgetPendingPortionCorrection(secondAccountId, command);
  forgetPendingPortionCorrection(accountId, { ...command, mealId: otherMealId });
  forgetPendingPortionCorrection(accountId, newer);
  assert.deepEqual(readPendingPortionCorrection(accountId, command.mealId), command);

  forgetPendingPortionCorrection(accountId, command);
  assert.equal(storage.size, 0);
});

test("ignores corrupted or mismatched entries", (t) => {
  const storage = mockSessionStorage(t);
  rememberPendingPortionCorrection(accountId, command);
  const [key] = storage.keys();
  const invalidRecords = [
    { ...command, credential: "unexpected" },
    { ...command, mealId: otherMealId },
    { ...command, grams: 0 },
    { ...command, grams: "100" },
    { ...command, revision: Number.MAX_SAFE_INTEGER },
    { ...command, idempotencyKey: "invalid" },
  ];
  for (const raw of ["{", ...invalidRecords.map((record) => JSON.stringify(record))]) {
    storage.set(key, raw);
    assert.equal(readPendingPortionCorrection(accountId, command.mealId), null);
  }
});

test("allows in-memory correction when the browser blocks storage", (t) => {
  replaceSessionStorage(t, {
    get() { throw new Error("storage is blocked"); },
  });
  assert.equal(readPendingPortionCorrection(accountId, command.mealId), null);
  assert.equal(rememberPendingPortionCorrection(accountId, command), command);
  assert.doesNotThrow(() => forgetPendingPortionCorrection(accountId, command));
});

test("allows in-memory correction when there is no remaining storage quota", (t) => {
  replaceSessionStorage(t, {
    value: {
      getItem: () => null,
      setItem() { throw new Error("storage is full"); },
    },
  });
  assert.equal(rememberPendingPortionCorrection(accountId, command), command);
  assert.equal(readPendingPortionCorrection(accountId, command.mealId), null);
});

test("acknowledges an old receipt without replacing a newer loaded meal", () => {
  const original = { id: command.mealId, grams: 150, revision: 1 };
  const receipt = { ...original, grams: 100, revision: 2 };
  const latest = { ...original, grams: 120, revision: 3 };
  assert.equal(mostRecentMeal(latest, receipt), latest);
  assert.equal(mostRecentMeal(original, receipt), receipt);
});
