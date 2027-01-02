import { defineConfig } from "vite";

const apiPort = process.env.LATELY_WEB_API_PORT ?? "8080";
if (!/^[1-9][0-9]{0,4}$/.test(apiPort) || Number(apiPort) > 65535) {
  throw new Error("LATELY_WEB_API_PORT должен быть номером порта от 1 до 65535");
}

const mealId = "[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}";
const calendarDate = "[0-9]{4}-[0-9]{2}-[0-9]{2}";
const historyApiRoutes = "^/v1/(?:auth/(?:sessions?|challenges)|sync/snapshot|mcp/grant/(?:diary|habits|weight)|meals/" + mealId +
  "(?:/portion)?|meals/export\\.csv(?:\\?.*)?)$";
const nutritionReadRoutes = "^/v1/nutrition/(?:weeks/" + calendarDate + "|days/" + calendarDate + "/meals|" +
  "food-days/" + calendarDate + "/overview|report/" + calendarDate + "\\?days=(?:7|30))$";

export default defineConfig({
  server: {
    host: "127.0.0.1",
    port: 5173,
    strictPort: true,
    cors: false,
    proxy: {
      [historyApiRoutes]: {
        target: "http://127.0.0.1:" + apiPort,
      },
      "^/v1/history/imported$": {
        target: "http://127.0.0.1:" + apiPort,
        bypass: (request) => request.method === "GET" ? undefined : false,
      },
      "^/v1/mcp/connections$": {
        target: "http://127.0.0.1:" + apiPort,
        bypass: (request) => request.method === "GET" ? undefined : false,
      },
      "^/v1/mcp/connections/diary\\?client_id=(?:[A-Za-z0-9._*-]|%[0-9A-Fa-f]{2})+$": {
        target: "http://127.0.0.1:" + apiPort,
        bypass: (request) => request.method === "GET" || request.method === "PUT" ? undefined : false,
      },
      "^/v1/health/weight\\?limit=1$": {
        target: "http://127.0.0.1:" + apiPort,
        bypass: (request) => request.method === "GET" ? undefined : false,
      },
      [nutritionReadRoutes]: {
        target: "http://127.0.0.1:" + apiPort,
        bypass: (request) => request.method === "GET" ? undefined : false,
      },
      "^/v1/nutrition/food-day-preferences$": {
        target: "http://127.0.0.1:" + apiPort,
        bypass: (request) => request.method === "GET" || request.method === "PUT" ? undefined : false,
      },
    },
  },
  preview: {
    host: "127.0.0.1",
    proxy: {},
  },
});
