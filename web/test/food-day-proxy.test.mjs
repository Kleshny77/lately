import assert from "node:assert/strict";
import test from "node:test";
import viteConfig from "../vite.config.mjs";

test("proxies only the exact food day overview GET route", () => {
  function proxyFor(path) {
    return Object.entries(viteConfig.server.proxy)
      .find(([pattern]) => new RegExp(pattern).test(path))?.[1];
  }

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
