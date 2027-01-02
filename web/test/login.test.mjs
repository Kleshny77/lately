import { test } from "node:test";
import assert from "node:assert/strict";
import { loginClient, isLoginCallback } from "../src/login.ts";
import { signIn } from "../src/api.ts";

const issuer = "https://identity.example/";
const nonce = "n".repeat(43);
const signal = new AbortController().signal;
const encode = value => Buffer.from(JSON.stringify(value)).toString("base64url");
const keys = await crypto.subtle.generateKey({
  name: "RSASSA-PKCS1-v1_5", modulusLength: 2048, publicExponent: new Uint8Array([1,0,1]), hash: "SHA-256",
}, false, ["sign", "verify"]);

for (const scenario of ["success", "wrong nonce", "wrong state", "expired", "invalid signature"]) {
  test("server challenge and Auth0 callback: " + scenario, async t => {
    const store = new Map();
    const client = loginClient("identity.example", "synthetic", "https://app.example", {
      getItem: key => store.get(key), setItem: (key, value) => store.set(key, value), removeItem: key => store.delete(key),
    });
    let query, credential, sessions = 0, grants = 0;
    t.mock.method(globalThis, "fetch", async (url, init) => {
      switch (String(url)) {
        case "/v1/auth/challenges":
          assert.equal(init.method, "POST");
          assert.equal(init.body, undefined);
          return Response.json({ nonce, expires_at: new Date(Date.now() + (scenario === "expired" ? -1000 : 300000)) }, { status: 201 });
        case issuer + "oauth/token": {
          grants++;
          const verifier = new URLSearchParams(init.body).get("code_verifier");
          const digest = await crypto.subtle.digest("SHA-256", Buffer.from(verifier));
          assert.equal(Buffer.from(digest).toString("base64url"), query.get("code_challenge"));
          const iat = Math.floor(Date.now()/1000);
          const input = encode({ alg: "RS256" }) + "." + encode({
            iss: issuer, aud: "synthetic", sub: "example", iat, exp: iat + 600,
            nonce: scenario === "wrong nonce" ? "other" : nonce,
          });
          const signature = await crypto.subtle.sign("RSASSA-PKCS1-v1_5", keys.privateKey, Buffer.from(input));
          if (scenario === "invalid signature") new Uint8Array(signature)[0] ^= 1;
          credential = input + "." + Buffer.from(signature).toString("base64url");
          return Response.json({ access_token: "unused", token_type: "Bearer", id_token: credential });
        }
        case issuer + ".well-known/jwks.json":
          return Response.json({ keys: [await crypto.subtle.exportKey("jwk", keys.publicKey)] });
        case "/v1/auth/sessions":
          sessions++;
          assert.deepEqual(JSON.parse(init.body), { credential });
          return Response.json({ access_token: "a".repeat(43), account_id: "example" }, { status: 201 });
        default: assert.fail("Unexpected request");
      }
    });
    if (scenario === "expired") {
      await assert.rejects(client.begin(null, signal), /Invalid challenge/);
      assert.equal(store.size, 0);
      return;
    }
    query = (await client.begin(null, signal)).searchParams;
    assert.equal(query.get("nonce"), nonce);
    assert.equal(query.get("prompt"), "login");
    assert.equal(query.get("redirect_uri"), "https://app.example/");
    assert.equal(query.get("code_challenge_method"), "S256");
    const state = scenario === "wrong state" ? "other" : query.get("state");
    const callback = "https://app.example/?code=synthetic&state=" + state;
    assert.ok(isLoginCallback(new URL(callback)));
    const exchange = async () => signIn((await client.finish(callback, signal)).credential, signal);
    if (scenario === "success") assert.equal((await exchange()).accountId, "example");
    else await assert.rejects(exchange(), scenario === "wrong nonce" ? /Токен/ : scenario === "wrong state" ? /state/i : /подпись/);
    assert.equal(grants, scenario === "wrong state" ? 0 : 1);
    assert.equal(sessions, scenario === "success" ? 1 : 0);
    assert.equal(store.size, 0);
    await assert.rejects(exchange(), /не найдена/);
  });
}

for (const scenario of ["missing", "state", "expired", "provider", "exchange", "network"]) {
  test("one explicit retry only after matching state: " + scenario, async t => {
    const store = new Map();
    const client = loginClient("identity.example", "synthetic", "https://app.example", {
      getItem: key => store.get(key), setItem: (key, value) => store.set(key, value), removeItem: key => store.delete(key),
    });
    let count = 0;
    t.mock.method(globalThis, "fetch", async url => {
      if (String(url) === issuer + "oauth/token") {
        if (scenario === "network") throw new TypeError("private");
        return Response.json({ error: "invalid_grant", error_description: "private" }, { status: 400 });
      }
      assert.equal(url, "/v1/auth/challenges");
      return Response.json({ nonce: String(++count).repeat(43), expires_at: new Date(Date.now() + 300000) }, { status: 201 });
    });
    const first = (await client.begin(null, signal)).searchParams;
    if (scenario === "missing") store.clear();
    if (scenario === "expired") {
      for (const [k,v] of store) store.set(k, JSON.stringify({ ...JSON.parse(v), expires: Date.now() - 1 }));
    }
    const state = scenario === "state" ? "invalid" : first.get("state");
    const path = scenario === "provider" ? "error=access_denied&error_description=private" : "code=private";
    const failure = await client.finish("https://app.example/?" + path + "&state=" + state, signal).catch(e => e);
    assert.match(failure.message, { missing: /не найдена/, state: /state/, expired: /истекло/,
      provider: /не подтвердил/, exchange: /обменять/, network: /сети/ }[scenario]);
    assert.doesNotMatch(failure.message, /private/);
    assert.equal(count, 1);
    if (["missing", "state"].includes(scenario)) return assert.equal(failure.retry, undefined);
    const second = (await failure.retry(signal)).searchParams;
    assert.equal(second.get("prompt"), "login");
    for (const key of ["nonce", "state", "code_challenge"]) assert.notEqual(first.get(key), second.get(key));
    await assert.rejects(failure.retry(signal), /уже использован/);
    const again = await client.finish("https://app.example/?error=login_required&state=" + second.get("state"), signal).catch(e => e);
    assert.match(again.message, /не подтвердил/);
    assert.equal(again.retry, undefined);
    assert.equal(count, 2);
    assert.equal((await client.begin(null, signal)).searchParams.get("prompt"), "login");
  });
}
