export type Session = Readonly<{ accessToken: string }>;

export type Meal = Readonly<{
  id: string;
  name: string;
  date: string;
  grams: number | null;
  revision: number;
}>;

export class SessionRequired extends Error {}

function object(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function parseMeal(value: unknown): Meal {
  if (!object(value)) throw new Error("Invalid meal response");
  const { id, name, date, revision } = value;
  const grams = value.grams ?? null;
  if (
    typeof id !== "string" ||
    !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(id) ||
    typeof name !== "string" ||
    typeof date !== "string" ||
    !/^[0-9]{4}-[0-9]{2}-[0-9]{2}$/.test(date) ||
    typeof revision !== "number" ||
    !Number.isSafeInteger(revision) ||
    revision < 1 ||
    (grams !== null && (typeof grams !== "number" || !Number.isSafeInteger(grams) || grams < 1))
  ) {
    throw new Error("Invalid meal response");
  }
  return { id, name, date, grams, revision };
}

async function request(path: string, status: number, init: RequestInit): Promise<Response> {
  const response = await fetch(path, {
    cache: "no-store",
    credentials: "omit",
    redirect: "error",
    ...init,
  });
  if (response.status === 401) throw new SessionRequired();
  if (response.status !== status) throw new Error("Unexpected API response");
  return response;
}

function bearer(session: Session): HeadersInit {
  return { Authorization: "Bearer " + session.accessToken };
}

export async function signIn(credential: string, signal: AbortSignal): Promise<Session> {
  const response = await request("/v1/auth/sessions", 201, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ credential }),
    signal,
  });
  const data: unknown = await response.json();
  if (!object(data) || typeof data.access_token !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(data.access_token)) {
    throw new Error("Invalid session response");
  }
  return { accessToken: data.access_token };
}

export async function getHistory(session: Session, signal: AbortSignal): Promise<Meal[]> {
  const response = await request("/v1/sync/snapshot", 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data) || !Array.isArray(data.meals)) throw new Error("Invalid history response");
  return data.meals.map(parseMeal);
}

export async function getMeal(session: Session, id: string, signal: AbortSignal): Promise<Meal> {
  const response = await request("/v1/meals/" + encodeURIComponent(id), 200, { headers: bearer(session), signal });
  const meal = parseMeal(await response.json());
  if (meal.id.toLowerCase() !== id.toLowerCase()) throw new Error("Unexpected meal ID");
  return meal;
}

export async function revokeSession(session: Session, signal: AbortSignal): Promise<void> {
  await request("/v1/auth/session", 204, { method: "DELETE", headers: bearer(session), signal });
}
