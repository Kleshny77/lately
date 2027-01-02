export type Session = Readonly<{ accessToken: string; accountId: string }>;

export type DiaryAccess = "off" | "events" | "transcript";

export type Meal = Readonly<{
  id: string;
  name: string;
  date: string;
  grams: number | null;
  revision: number;
  prepared: boolean;
}>;

export type ImportedMeal = Readonly<{
  id: string;
  date: string | null;
  name: string;
  portion: string | null;
  time: string | null;
  calories: number | null;
  protein_g: number | null;
  fat_g: number | null;
  carbs_g: number | null;
}>;

export type WeightMeasurement = Readonly<{
  kilograms: number;
  measuredAt: string;
}>;

type ProteinRange = Readonly<{ min: number; max: number }>;

export type NutritionWeekDay = Readonly<{
  date: string;
  mealCount: number;
  energyKcal: string | null;
  mealsWithEnergy: number;
  proteinMg: ProteinRange | null;
  proteinEstimated: boolean;
  mealsWithProtein: number;
}>;

export type NutritionWeek = Readonly<{
  from: string;
  to: string;
  days: NutritionWeekDay[];
}>;

export type NutrientReportDays = 7 | 30;

export type NutrientReportAmount = Readonly<{
  code: string;
  amountG: string;
  mealsWithAmount: number;
}>;

export type NutrientReportDay = NutritionWeekDay & Readonly<{
  nutrients: readonly NutrientReportAmount[];
}>;

export type NutrientReport = Readonly<{
  from: string;
  to: string;
  days: NutrientReportDay[];
}>;

type NutritionDayMeal = Readonly<{
  id: string;
  name: string;
  energyKcal: string | null;
  proteinMg: number | null;
  estimatedProteinMg: ProteinRange | null;
}>;

export type NutritionDayMeals = Readonly<{ date: string; meals: NutritionDayMeal[] }>;

type FoodDayMeal = NutritionDayMeal & Readonly<{
  recordedDate: string;
  consumedAt: string | null;
  basis: "confirmed_wake" | "recorded_date" | "configured_bedtime" | "default_boundary";
}>;

export type FoodDayPreferences = Readonly<{ timeZone: string | null; bedtime: string | null }>;
export type FoodDayOverview = Readonly<{ summary: NutritionWeekDay; meals: FoodDayMeal[]; preferences: FoodDayPreferences }>;

export type PortionCorrection = Readonly<{
  mealId: string;
  grams: number;
  revision: number;
  idempotencyKey: string;
}>;

type PortionRejection = "invalid-request" | "not-found" | "operation-key-reused" | "prepared-portion";

export type PortionCorrectionOutcome =
  | { kind: "accepted"; meal: Meal }
  | { kind: "conflict"; current: Meal }
  | { kind: "rejected"; reason: PortionRejection };

const mealIdPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const mealFragmentPrefix = "#meal=";
const offsetTimestampPattern = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
const calendarDatePattern = /^(?!0000)\d{4}-\d{2}-\d{2}$/;
const energyKcalPattern = /^(0|[1-9][0-9]*)(\.[0-9]{1,6})?$/;
const nutrientCodePattern = /^[a-z][a-z0-9_]{0,63}$/;
const nutrientMassPattern = /^(0|[1-9][0-9]*)(\.[0-9]{1,12})?$/;
const nutritionWeekDays = 7;

export function mealIdFromFragment(fragment: string): string | null {
  if (!fragment.startsWith(mealFragmentPrefix)) return null;
  const mealId = fragment.slice(mealFragmentPrefix.length);
  return mealIdPattern.test(mealId) ? mealId.toLowerCase() : null;
}

export function validPortionGrams(grams: number): boolean {
  return Number.isSafeInteger(grams) && grams >= 1 && grams <= 100_000;
}

export function validCorrectionRevision(revision: number): boolean {
  return Number.isSafeInteger(revision) && revision >= 1 && revision < Number.MAX_SAFE_INTEGER;
}

export class SessionRequired extends Error {}

function object(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function portionCorrectionKey(accountId: string, mealId: string): string {
  return "lately:portion-correction:" + JSON.stringify([accountId, mealId.toLowerCase()]);
}

export function readPendingPortionCorrection(accountId: string, mealId: string): PortionCorrection | null {
  try {
    const raw = sessionStorage.getItem(portionCorrectionKey(accountId, mealId));
    if (raw === null) return null;
    const command: unknown = JSON.parse(raw);
    if (!object(command) || Object.keys(command).length !== 4 ||
      typeof command.mealId !== "string" || !mealIdPattern.test(command.mealId) ||
      command.mealId.toLowerCase() !== mealId.toLowerCase() ||
      typeof command.grams !== "number" || !validPortionGrams(command.grams) ||
      typeof command.revision !== "number" || !validCorrectionRevision(command.revision) ||
      typeof command.idempotencyKey !== "string" || !mealIdPattern.test(command.idempotencyKey)) return null;
    return { mealId: command.mealId, grams: command.grams, revision: command.revision, idempotencyKey: command.idempotencyKey };
  } catch {
    return null;
  }
}

export function rememberPendingPortionCorrection(accountId: string, command: PortionCorrection): PortionCorrection {
  const pending = readPendingPortionCorrection(accountId, command.mealId);
  if (pending !== null) {
    const sameCommand = pending.idempotencyKey === command.idempotencyKey &&
      pending.grams === command.grams && pending.revision === command.revision;
    return sameCommand ? command : pending;
  }
  try {
    const { mealId, grams, revision, idempotencyKey } = command;
    sessionStorage.setItem(portionCorrectionKey(accountId, mealId), JSON.stringify({ mealId, grams, revision, idempotencyKey }));
  } catch {
    // The open page can still retry the command if the browser blocks storage.
  }
  return command;
}

export function forgetPendingPortionCorrection(accountId: string, command: PortionCorrection): void {
  if (readPendingPortionCorrection(accountId, command.mealId)?.idempotencyKey !== command.idempotencyKey) return;
  try {
    sessionStorage.removeItem(portionCorrectionKey(accountId, command.mealId));
  } catch {
    // A later retry is safe even if the browser blocks removal.
  }
}

export function mostRecentMeal(loaded: Meal, outcome: Meal): Meal {
  return loaded.revision > outcome.revision ? loaded : outcome;
}

function nonnegativeInteger(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

function isEnergyKcal(value: unknown): value is string | null {
  return value === null || (typeof value === "string" && energyKcalPattern.test(value));
}

function calendarDateOffset(input: string, offset: number): string | null {
  if (!calendarDatePattern.test(input)) return null;
  const date = new Date(input + "T00:00:00Z");
  if (!Number.isFinite(date.getTime()) || date.toISOString().slice(0, 10) !== input) return null;
  date.setUTCDate(date.getUTCDate() + offset);
  const result = date.toISOString().split("T", 1)[0];
  return calendarDatePattern.test(result) ? result : null;
}

export function nutritionWeekStart(endDate: string): string | null {
  return calendarDateOffset(endDate, 1 - nutritionWeekDays);
}

export function nutritionReportStart(endDate: string, days: NutrientReportDays): string | null {
  return days === 7 || days === 30 ? calendarDateOffset(endDate, 1 - days) : null;
}

function parseProteinRange(value: unknown): ProteinRange | null {
  if (value === null) return null;
  if (!object(value) || !nonnegativeInteger(value.min) || !nonnegativeInteger(value.max) || value.min > value.max) {
    throw new Error("Invalid protein range");
  }
  return { min: value.min, max: value.max };
}

function parseNutritionWeekDay(value: unknown, date: string | null): NutritionWeekDay {
  if (!object(value) || date === null || value.date !== date) throw new Error("Invalid nutrition week date");
  const {
    meal_count: mealCount,
    known_energy_kcal: energyKcal,
    meals_with_energy: mealsWithEnergy,
    meals_with_protein: exactProtein,
    meals_with_estimated_protein: estimatedProtein,
    total_protein_mg,
  } = value;
  if (
    !nonnegativeInteger(mealCount) || !nonnegativeInteger(mealsWithEnergy) ||
    !nonnegativeInteger(exactProtein) || !nonnegativeInteger(estimatedProtein) ||
    !isEnergyKcal(energyKcal) || mealsWithEnergy > mealCount || (energyKcal === null) !== (mealsWithEnergy === 0)
  ) {
    throw new Error("Invalid nutrition coverage");
  }
  const mealsWithProtein = exactProtein + estimatedProtein;
  const proteinMg = parseProteinRange(total_protein_mg ?? null);
  if (mealsWithProtein > mealCount || (proteinMg === null) !== (mealsWithProtein === 0)) {
    throw new Error("Invalid protein coverage");
  }
  return { date, mealCount, energyKcal, mealsWithEnergy, proteinMg, proteinEstimated: estimatedProtein > 0, mealsWithProtein };
}

function parseNutrientReportDay(value: unknown, date: string | null): NutrientReportDay {
  const day = parseNutritionWeekDay(value, date);
  if (!object(value) || !Array.isArray(value.nutrients)) throw new Error("Invalid nutrient report amounts");
  const seenCodes = new Set(["energy", "protein"]);
  const nutrients = value.nutrients.map((amount: unknown): NutrientReportAmount => {
    if (!object(amount)) throw new Error("Invalid nutrient report amount");
    const { nutrient_code: code, known_amount_g: amountG, meals_with_amount: mealsWithAmount } = amount;
    if (
      typeof code !== "string" || !nutrientCodePattern.test(code) || seenCodes.has(code) ||
      typeof amountG !== "string" || !nutrientMassPattern.test(amountG) ||
      !nonnegativeInteger(mealsWithAmount) || mealsWithAmount < 1 || mealsWithAmount > day.mealCount
    ) {
      throw new Error("Invalid nutrient report amount");
    }
    seenCodes.add(code);
    return { code, amountG, mealsWithAmount };
  });
  return { ...day, nutrients };
}

function parseNutritionDayMeal(value: unknown): NutritionDayMeal {
  if (!object(value)) throw new Error("Invalid nutrition day meal");
  const { id, name, energy_kcal: energyKcal, protein_mg: proteinMg, estimated_protein_mg } = value;
  if (
    typeof id !== "string" || !mealIdPattern.test(id) || typeof name !== "string" ||
    !isEnergyKcal(energyKcal) || (proteinMg !== null && !nonnegativeInteger(proteinMg))
  ) {
    throw new Error("Invalid nutrition day meal");
  }
  return { id, name, energyKcal, proteinMg, estimatedProteinMg: parseProteinRange(estimated_protein_mg) };
}

function parseFoodDayMeal(value: unknown, date: string): FoodDayMeal {
  if (!object(value)) throw new Error("Invalid food day meal");
  const { recorded_date: recordedDate, consumed_at: consumedAt, basis } = value;
  if (
    typeof recordedDate !== "string" || calendarDateOffset(recordedDate, 0) === null ||
    (consumedAt !== null &&
      (typeof consumedAt !== "string" || !offsetTimestampPattern.test(consumedAt) || !Number.isFinite(Date.parse(consumedAt)))) ||
    (basis !== "confirmed_wake" && basis !== "recorded_date" && basis !== "configured_bedtime" && basis !== "default_boundary") ||
    (basis !== "recorded_date" && consumedAt === null) ||
    (basis === "recorded_date" && recordedDate !== date)
  ) {
    throw new Error("Invalid food day meal basis");
  }
  return { ...parseNutritionDayMeal(value), recordedDate, consumedAt, basis };
}

function parseFoodDayPreferences(value: unknown): FoodDayPreferences {
  if (!object(value)) throw new Error("Invalid food day preferences");
  const { time_zone: timeZone, bedtime } = value;
  if (timeZone !== null && (typeof timeZone !== "string" || timeZone.length === 0) ||
      bedtime !== null && (timeZone === null || typeof bedtime !== "string" || !/^([01]\d|2[0-3]):[0-5]\d$/.test(bedtime))) {
    throw new Error("Invalid food day preferences");
  }
  return { timeZone, bedtime };
}

function parseMeal(value: unknown): Meal {
  if (!object(value)) throw new Error("Invalid meal response");
  const { id, name, date, revision } = value;
  const grams = value.grams ?? null;
  if (
    typeof id !== "string" ||
    !mealIdPattern.test(id) ||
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
  return { id, name, date, grams, revision, prepared: object(value.prepared_portion) };
}

async function request(path: string, status: number | readonly number[], init: RequestInit): Promise<Response> {
  const response = await fetch(path, {
    cache: "no-store",
    credentials: "omit",
    redirect: "error",
    ...init,
  });
  if (response.status === 401) throw new SessionRequired();
  const expected = typeof status === "number" ? response.status === status : status.includes(response.status);
  if (!expected) throw new Error("Unexpected API response");
  return response;
}

function bearer(session: Session) {
  return { Authorization: "Bearer " + session.accessToken };
}

async function readDiaryAccessResponse(response: Response): Promise<DiaryAccess | null> {
  if (response.status === 403 || response.status === 404) return null;
  const data: unknown = await response.json();
  if (object(data) && Object.keys(data).length === 1 &&
      (data.access === "off" || data.access === "events" || data.access === "transcript")) {
    return data.access;
  }
  throw new Error("Invalid diary access response");
}

export async function getMCPConnectionIds(session: Session, signal: AbortSignal): Promise<string[]> {
  const response = await request("/v1/mcp/connections", [200, 403, 404], { headers: bearer(session), signal });
  if (response.status === 403 || response.status === 404) return [];

  const data: unknown = await response.json();
  if (!object(data) || Object.keys(data).length !== 1 || !Array.isArray(data.connections)) {
    throw new Error("Invalid MCP connections response");
  }
  const clientIds = new Set<string>();
  for (const connection of data.connections) {
    if (!object(connection) || Object.keys(connection).length !== 1 || typeof connection.client_id !== "string" ||
        connection.client_id.length === 0 || /[^!-~]/.test(connection.client_id) || clientIds.has(connection.client_id)) {
      throw new Error("Invalid MCP connection response");
    }
    clientIds.add(connection.client_id);
  }
  return [...clientIds];
}

function diaryAccessPath(clientId: string): string {
  return "/v1/mcp/connections/diary?" + new URLSearchParams({ client_id: clientId });
}

export async function getDiaryAccess(session: Session, clientId: string, signal: AbortSignal): Promise<DiaryAccess | null> {
  const response = await request(diaryAccessPath(clientId), [200, 403, 404], { headers: bearer(session), signal });
  return readDiaryAccessResponse(response);
}

export async function setDiaryAccess(
  session: Session,
  clientId: string,
  access: DiaryAccess,
  signal: AbortSignal,
): Promise<DiaryAccess | null> {
  const response = await request(diaryAccessPath(clientId), [200, 403, 404], {
    method: "PUT",
    headers: { ...bearer(session), "Content-Type": "application/json" },
    body: JSON.stringify({ access }),
    signal,
  });
  const confirmed = await readDiaryAccessResponse(response);
  if (confirmed !== null && confirmed !== access) throw new Error("Unexpected saved diary access");
  return confirmed;
}

const grantSwitchPaths = {
  habit: "/v1/mcp/grant/habits",
  weight: "/v1/mcp/grant/weight",
} as const;

type GrantSwitch = keyof typeof grantSwitchPaths;

async function readGrantSwitchResponse(response: Response, grant: GrantSwitch): Promise<boolean | null> {
  if (response.status === 403 || response.status === 404) return null;
  const data: unknown = await response.json();
  if (object(data) && Object.keys(data).length === 1 && typeof data.enabled === "boolean") {
    return data.enabled;
  }
  throw new Error(`Invalid ${grant} access response`);
}

async function getGrantSwitch(grant: GrantSwitch, session: Session, signal: AbortSignal): Promise<boolean | null> {
  const response = await request(grantSwitchPaths[grant], [200, 403, 404], { headers: bearer(session), signal });
  return readGrantSwitchResponse(response, grant);
}

async function setGrantSwitch(grant: GrantSwitch, session: Session, enabled: boolean, signal: AbortSignal): Promise<boolean | null> {
  const response = await request(grantSwitchPaths[grant], [200, 403, 404], {
    method: "PUT",
    headers: { ...bearer(session), "Content-Type": "application/json" },
    body: JSON.stringify({ enabled }),
    signal,
  });
  const confirmed = await readGrantSwitchResponse(response, grant);
  if (confirmed !== null && confirmed !== enabled) throw new Error(`Unexpected saved ${grant} access`);
  return confirmed;
}

export function getHabitAccess(session: Session, signal: AbortSignal): Promise<boolean | null> {
  return getGrantSwitch("habit", session, signal);
}

export function setHabitAccess(session: Session, enabled: boolean, signal: AbortSignal): Promise<boolean | null> {
  return setGrantSwitch("habit", session, enabled, signal);
}

export function getWeightAccess(session: Session, signal: AbortSignal): Promise<boolean | null> {
  return getGrantSwitch("weight", session, signal);
}

export function setWeightAccess(session: Session, enabled: boolean, signal: AbortSignal): Promise<boolean | null> {
  return setGrantSwitch("weight", session, enabled, signal);
}

export async function signIn(credential: string, signal: AbortSignal): Promise<Session> {
  const response = await request("/v1/auth/sessions", 201, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ credential }),
    signal,
  });
  const data: unknown = await response.json();
  if (!object(data) || typeof data.access_token !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(data.access_token) ||
    typeof data.account_id !== "string" || data.account_id.trim().length === 0) {
    throw new Error("Invalid session response");
  }
  return { accessToken: data.access_token, accountId: data.account_id };
}

export async function getHistory(session: Session, signal: AbortSignal): Promise<Meal[]> {
  const response = await request("/v1/sync/snapshot", 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data) || !Array.isArray(data.meals)) throw new Error("Invalid history response");
  return data.meals.map(parseMeal);
}

function nullableString(value: unknown): value is string | null {
  return value === null || typeof value === "string";
}

function nullableNutrient(value: unknown): value is number | null {
  return value === null || (typeof value === "number" && Number.isFinite(value) && value >= 0);
}

export async function getImportedHistory(session: Session, signal: AbortSignal): Promise<ImportedMeal[]> {
  const response = await request("/v1/history/imported", 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data) || !Array.isArray(data.meals)) throw new Error("Invalid imported history response");
  const ids = new Set<string>();
  return data.meals.map((value: unknown) => {
    if (!object(value)) throw new Error("Invalid imported meal response");
    const { id, date, name, portion, time, calories, protein_g, fat_g, carbs_g } = value;
    if (
      typeof id !== "string" || id.length === 0 || ids.has(id) ||
      date !== null && (typeof date !== "string" || calendarDateOffset(date, 0) === null) ||
      typeof name !== "string" || !nullableString(portion) || !nullableString(time) ||
      !nullableNutrient(calories) || !nullableNutrient(protein_g) ||
      !nullableNutrient(fat_g) || !nullableNutrient(carbs_g)
    ) throw new Error("Invalid imported meal response");
    ids.add(id);
    return { id, date, name, portion, time, calories, protein_g, fat_g, carbs_g };
  });
}

export async function getNutritionWeek(session: Session, endDate: string, signal: AbortSignal): Promise<NutritionWeek> {
  const from = nutritionWeekStart(endDate);
  if (from === null) throw new Error("Invalid nutrition week end date");
  const response = await request("/v1/nutrition/weeks/" + endDate, 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data) || data.from !== from || data.to !== endDate ||
      !Array.isArray(data.days) || data.days.length !== nutritionWeekDays) {
    throw new Error("Invalid nutrition week response");
  }
  return {
    from,
    to: endDate,
    days: data.days.map((day, offset) => parseNutritionWeekDay(day, calendarDateOffset(from, offset))),
  };
}

export async function getNutrientReport(
  session: Session, endDate: string, days: NutrientReportDays, signal: AbortSignal,
): Promise<NutrientReport> {
  const from = nutritionReportStart(endDate, days);
  if (from === null) throw new Error("Invalid nutrient report period");
  const response = await request("/v1/nutrition/report/" + endDate + "?days=" + days, 200, {
    headers: bearer(session), signal,
  });
  const data: unknown = await response.json();
  if (!object(data) || data.from !== from || data.to !== endDate || !Array.isArray(data.days) || data.days.length !== days) {
    throw new Error("Invalid nutrient report response");
  }
  return {
    from,
    to: endDate,
    days: data.days.map((day, offset) => parseNutrientReportDay(day, calendarDateOffset(from, offset))),
  };
}

export async function getNutritionDayMeals(session: Session, date: string, signal: AbortSignal): Promise<NutritionDayMeals> {
  if (calendarDateOffset(date, 0) === null) throw new Error("Invalid nutrition day date");
  const response = await request("/v1/nutrition/days/" + date + "/meals", 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data) || data.date !== date || !Array.isArray(data.meals)) {
    throw new Error("Invalid nutrition day response");
  }
  return { date, meals: data.meals.map(parseNutritionDayMeal) };
}

export async function getFoodDayOverview(session: Session, date: string, signal: AbortSignal): Promise<FoodDayOverview> {
  if (calendarDateOffset(date, 0) === null) throw new Error("Invalid food day date");
  const response = await request("/v1/nutrition/food-days/" + date + "/overview", 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data) || !Array.isArray(data.meals)) throw new Error("Invalid food day response");
  const summary = parseNutritionWeekDay(data.summary, date);
  const meals = data.meals.map((value) => parseFoodDayMeal(value, date));
  if (
    summary.mealCount !== meals.length ||
    new Set(meals.map(({ id }) => id.toLowerCase())).size !== meals.length ||
    summary.mealsWithEnergy !== meals.filter(({ energyKcal }) => energyKcal !== null).length ||
    summary.mealsWithProtein !== meals.filter(({ proteinMg, estimatedProteinMg }) => proteinMg !== null || estimatedProteinMg !== null).length
  ) {
    throw new Error("Invalid food day coverage");
  }
  const preferences = data.preferences === undefined ? { timeZone: null, bedtime: null } : parseFoodDayPreferences(data.preferences);
  if (meals.some(({ basis }) =>
    basis === "configured_bedtime" && preferences.bedtime === null ||
    basis === "default_boundary" && (preferences.timeZone === null || preferences.bedtime !== null)
  )) throw new Error("Invalid food day fallback basis");
  return { summary, meals, preferences };
}

export async function setFoodDayPreferences(
  session: Session, timeZone: string, bedtime: string | null, signal: AbortSignal,
): Promise<FoodDayPreferences> {
  const response = await request("/v1/nutrition/food-day-preferences", 200, {
    method: "PUT",
    headers: { ...bearer(session), "Content-Type": "application/json" },
    body: JSON.stringify({ time_zone: timeZone, bedtime }),
    signal,
  });
  const saved = parseFoodDayPreferences(await response.json());
  if (saved.timeZone !== timeZone || saved.bedtime !== bedtime) throw new Error("Unexpected saved food day preferences");
  return saved;
}

export async function getLatestWeight(session: Session, signal: AbortSignal): Promise<WeightMeasurement | null> {
  const response = await request("/v1/health/weight?limit=1", 200, { headers: bearer(session), signal });
  const data: unknown = await response.json();
  if (!object(data)) throw new Error("Invalid weight response");
  if (data.latest === null) return null;
  if (!object(data.latest)) throw new Error("Invalid latest weight");

  const { kilograms, measured_at: measuredAt } = data.latest;
  if (
    typeof kilograms !== "number" || !Number.isFinite(kilograms) || kilograms <= 0 ||
    typeof measuredAt !== "string" || !offsetTimestampPattern.test(measuredAt) ||
    !Number.isFinite(Date.parse(measuredAt))
  ) {
    throw new Error("Invalid latest weight");
  }
  return { kilograms, measuredAt };
}

export async function getMealExport(
  session: Session,
  from: string,
  to: string,
  signal: AbortSignal,
): Promise<Blob> {
  const query = new URLSearchParams({ from, to });
  const response = await request("/v1/meals/export.csv?" + query, 200, { headers: bearer(session), signal });
  const mediaType = response.headers.get("Content-Type")?.split(";", 1)[0].trim().toLowerCase();
  if (mediaType !== "text/csv") throw new Error("Invalid meal export response");
  return response.blob();
}

export async function getMeal(session: Session, id: string, signal: AbortSignal): Promise<Meal> {
  const response = await request("/v1/meals/" + encodeURIComponent(id), 200, { headers: bearer(session), signal });
  const meal = parseMeal(await response.json());
  if (meal.id.toLowerCase() !== id.toLowerCase()) throw new Error("Unexpected meal ID");
  return meal;
}

export async function correctPortion(
  session: Session,
  command: PortionCorrection,
  signal: AbortSignal,
): Promise<PortionCorrectionOutcome> {
  if (!validPortionGrams(command.grams) || !validCorrectionRevision(command.revision)) {
    return { kind: "rejected", reason: "invalid-request" };
  }

  const response = await request("/v1/meals/" + encodeURIComponent(command.mealId) + "/portion", [200, 400, 404, 409], {
    method: "PATCH",
    headers: {
      ...bearer(session),
      "Content-Type": "application/json",
      "Idempotency-Key": command.idempotencyKey,
    },
    body: JSON.stringify({ grams: command.grams, revision: command.revision }),
    signal,
  });
  if (response.status === 400) return { kind: "rejected", reason: "invalid-request" };
  if (response.status === 404) return { kind: "rejected", reason: "not-found" };
  const body: unknown = await response.json();
  if (response.status === 409) {
    if (!object(body)) throw new Error("Invalid correction conflict");
    if (body.code === "operation_id_reused") return { kind: "rejected", reason: "operation-key-reused" };
    if (body.code === "prepared_portion_requires_fraction") return { kind: "rejected", reason: "prepared-portion" };
    if (body.code !== "revision_conflict") throw new Error("Unknown correction conflict");
    const current = parseMeal(body.current);
    if (current.id.toLowerCase() !== command.mealId.toLowerCase() || current.revision <= command.revision) {
      throw new Error("Invalid current meal revision");
    }
    return { kind: "conflict", current };
  }

  const meal = parseMeal(body);
  if (
    meal.id.toLowerCase() !== command.mealId.toLowerCase() ||
    meal.grams !== command.grams ||
    meal.revision !== command.revision + 1
  ) {
    throw new Error("Invalid correction receipt");
  }
  return { kind: "accepted", meal };
}

export async function revokeSession(session: Session, signal: AbortSignal): Promise<void> {
  await request("/v1/auth/session", 204, { method: "DELETE", headers: bearer(session), signal });
}
