import * as oauth from "oauth4webapi";

export type ContinueLogin = (signal: AbortSignal) => Promise<URL>;

export class LoginFailure extends Error {
  retry?: ContinueLogin;
}

export function isLoginCallback(url: URL) {
  return url.pathname === "/" && (url.searchParams.has("code") || url.searchParams.has("error"));
}

export function loginClient(domain: string, clientId: string, origin: string, storage: Storage) {
  if (!/^[a-z0-9.-]+$/i.test(domain) || !clientId) throw new Error("Invalid login configuration");
  const issuer = "https://" + domain + "/";
  const server = { issuer, token_endpoint: issuer + "oauth/token", jwks_uri: issuer + ".well-known/jwks.json" };
  const client = { client_id: clientId, id_token_signed_response_alg: "RS256" };
  const redirect = origin + "/";
  const key = "lately.login." + domain + "." + clientId;

  async function start(mealId: string | null, signal: AbortSignal, continued: boolean) {
    const response = await fetch("/v1/auth/challenges", {
      method: "POST", cache: "no-store", credentials: "omit", redirect: "error", signal,
    });
    if (response.status !== 201) throw new Error("Challenge unavailable");
    const { nonce, expires_at } = await response.json();
    const expires = Date.parse(expires_at);
    if (typeof nonce !== "string" || !/^[\w-]{43}$/.test(nonce) ||
        typeof expires_at !== "string" || !(expires > Date.now())) throw new Error("Invalid challenge");
    const state = oauth.generateRandomState();
    const verifier = oauth.generateRandomCodeVerifier();
    const url = new URL("authorize", issuer);
    url.search = new URLSearchParams({
      client_id: clientId, response_type: "code", prompt: "login", redirect_uri: redirect, scope: "openid profile email",
      nonce, state, code_challenge_method: "S256", code_challenge: await oauth.calculatePKCECodeChallenge(verifier),
    }).toString();
    signal.throwIfAborted();
    storage.setItem(key, JSON.stringify({ nonce, expires, state, verifier, mealId, continued }));
    return url;
  }

  async function finish(callback: string, signal: AbortSignal) {
    const saved = storage.getItem(key);
    storage.removeItem(key);
    if (!saved) throw new LoginFailure("Попытка входа не найдена в этой вкладке. Войдите заново.");
    const { nonce, expires, state, verifier, mealId, continued } = JSON.parse(saved);
    const url = new URL(callback);
    const states = url.searchParams.getAll("state");
    if (url.origin !== origin || !isLoginCallback(url) || states.length !== 1 || states[0] !== state ||
        !Number.isFinite(expires) ||
        ![nonce, state, verifier].every(value => typeof value === "string" && /^[\w-]{43}$/.test(value))) {
      throw new LoginFailure("Не удалось подтвердить попытку входа (state). Войдите заново.");
    }
    const selected = typeof mealId === "string" ? mealId : null;
    let message = "Auth0 не подтвердил вход.";
    const expired = "Время входа истекло. Начните вход заново.";
    try {
      const params = oauth.validateAuthResponse(server, client, url, state);
      if (expires <= Date.now()) throw new LoginFailure(expired);
      message = "Не удалось обменять код Auth0 на токен.";
      const response = await oauth.authorizationCodeGrantRequest(server, client, oauth.None(), params, redirect, verifier, { signal });
      if (response.ok) message = "Токен Auth0 не прошёл проверку.";
      const tokens = await oauth.processAuthorizationCodeResponse(server, client, response, {
        expectedNonce: nonce, requireIdToken: true,
      });
      if (!tokens.id_token) throw new LoginFailure(message);
      message = "Не удалось проверить подпись токена Auth0.";
      await oauth.validateApplicationLevelSignature(server, response, { signal });
      if (expires <= Date.now()) throw new LoginFailure(expired);
      return { credential: tokens.id_token, mealId: selected };
    } catch (error) {
      const failure = error instanceof LoginFailure ? error : new LoginFailure(
        error instanceof TypeError ? "Ошибка сети при обращении к Auth0." : message);
      if (continued === false) {
        let used = false;
        failure.retry = async signal => {
          if (used) throw new LoginFailure("Повтор уже использован. Войдите заново.");
          used = true;
          return start(selected, signal, true);
        };
      }
      throw failure;
    }
  }

  return { begin: (mealId: string | null, signal: AbortSignal) => start(mealId, signal, false), finish };
}
