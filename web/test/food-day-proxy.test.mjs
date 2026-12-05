import assert from "node:assert/strict";
import test from "node:test";
import viteConfig from "../vite.config.mjs";

function proxyFor(path) {
  return Object.entries(viteConfig.server.proxy)
    .find(([pattern]) => new RegExp(pattern).test(path))?.[1];
}

test("proxies only the exact food day overview GET route", () => {
  const route = proxyFor("/v1/nutrition/food-days/2026-12-04/overview");
  assert.ok(route, "The overview request must reach the API");
  assert.equal(route.bypass({ method: "GET" }), undefined);
  assert.equal(route.bypass({ method: "POST" }), false);
  assert.equal(route.bypass({ method: "PUT" }), false);
  assert.equal(route.bypass({ method: "DELETE" }), false);

  assert.equal(proxyFor("/v1/nutrition/food-days/2026-12-4/overview"), undefined);
  assert.equal(proxyFor("/v1/nutrition/food-days/2026-12-04"), undefined);
  assert.equal(proxyFor("/v1/nutrition/food-days/2026-12-04/overview?other=true"), undefined);
});

test("keeps the existing week, calendar day and nutrient report GET routes", () => {
  const paths = [
    "/v1/nutrition/weeks/2026-12-04",
    "/v1/nutrition/days/2026-12-04/meals",
    "/v1/nutrition/report/2026-12-04?days=7",
    "/v1/nutrition/report/2026-12-04?days=30",
  ];
  for (const path of paths) {
    const route = proxyFor(path);
    assert.ok(route, path);
    assert.equal(route.bypass({ method: "GET" }), undefined);
    assert.equal(route.bypass({ method: "POST" }), false);
  }
  assert.equal(proxyFor("/v1/nutrition/report/2026-12-04?days=6"), undefined);
});

test("proxies only first-party reads and saves for the exact preferences route", () => {
  const path = "/v1/nutrition/food-day-preferences";
  const route = proxyFor(path);
  assert.ok(route);
  assert.equal(route.bypass({ method: "GET" }), undefined);
  assert.equal(route.bypass({ method: "PUT" }), undefined);
  assert.equal(route.bypass({ method: "POST" }), false);
  assert.equal(route.bypass({ method: "DELETE" }), false);
  assert.equal(proxyFor(path + "/other"), undefined);
  assert.equal(proxyFor(path + "?account=other"), undefined);
});
