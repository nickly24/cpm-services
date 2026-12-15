import http from "node:http";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { priorTest, collectSubmissions, wantsTable } from "./test-results.mjs";
import { storage } from "./storage.mjs";
import { answer } from "./agent.mjs";
import { adminFirstName, studioTools } from "./tools.mjs";

const production = {
  origin: "https://cpm-lms.ru",
  host: "back1.cpm-lms.ru",
  prefix: "/bff/studio",
  cookie: "cpm_bff",
  bff: "http://bff:8001/bff",
};
const development = {
  origin: "http://localhost:3012",
  host: "localhost:3014",
  prefix: "/cpm-live/bff/studio",
  cookie: "cpm_admin_live",
  bff: "http://localhost:3013/cpm-live/bff",
};
const httpError = (status, message) => Object.assign(new Error(message), { status });
const publicRows = (rows) => rows.map(({ name, score, status, at }) => ({ name, score, status, at }));
export function adminScope(identity, revision) {
  const u = identity?.user;
  if (
    !revision ||
    revision !== identity?.context_revision ||
    u?.role !== "admin" ||
    ![u.account_id, u.organization_id, u.division_id].every((id) => Number.isSafeInteger(id) && id > 0)
  )
    throw httpError(403, "Нужен кабинет администратора с выбранным подразделением.");
  return [u.organization_id, u.division_id, u.account_id].join("/");
}
export function server(db, settings) {
  const running = new Set();
  const { host, origin, prefix, cookie, bff } = settings.production ? production : development;
  const sessionCookie = new RegExp("(?:^|;\\s*)" + cookie + "=([^;\\s]+)");
  const limits = new Map();
  function allowWrite(scope, action) {
    const now = Date.now();
    for (const [key, record] of limits) if (record.until <= now) limits.delete(key);
    const key = scope + "/" + action;
    if (!limits.has(key)) limits.set(key, { count: 0, until: now + 60000 });
    return ++limits.get(key).count <= (action === "send" ? 12 : 30);
  }
  return http.createServer(async (req, res) => {
    const h = req.headers;
    const send = (code, obj) => {
      res.writeHead(code, { "Content-Type": "application/json; charset=utf-8" });
      res.end(JSON.stringify(obj));
    };
    res.setHeader("Cache-Control", "no-store");
    res.setHeader("X-Content-Type-Options", "nosniff");
    if (req.method === "GET" && req.url === "/health/live") return send(200, { ok: true });
    if (req.method === "GET" && req.url === "/health/ready") {
      try {
        db.ready();
        return send(200, { ok: true });
      } catch {
        return send(503, { ok: false });
      }
    }
    if (h.host !== host || h.origin !== origin || !req.url.startsWith(prefix + "/"))
      return send(403, { error: "Доступ закрыт" });
    res.setHeader("Access-Control-Allow-Origin", origin);
    res.setHeader("Access-Control-Allow-Credentials", "true");
    res.setHeader("Access-Control-Allow-Headers", "Content-Type,X-CPM-Context,X-CPM-Request");
    res.setHeader("Access-Control-Allow-Methods", "POST, GET, OPTIONS");
    res.setHeader("Access-Control-Max-Age", "600");
    if (req.method === "OPTIONS") {
      res.writeHead(204);
      return res.end();
    }
    const session = h.cookie?.match(sessionCookie)?.[1];
    const revision = h["x-cpm-context"];
    if (!session || !revision || h["x-cpm-request"] !== "1")
      return send(401, { error: "Войдите в кабинет заново." });
    const controller = new AbortController();
    res.on("close", () => controller.abort());
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(105000)]);
    const event = (data) => {
      if (!res.destroyed) res.write(JSON.stringify(data) + "\n");
    };
    async function read(path) {
      const response = await fetch(bff + path, {
        headers: {
          Origin: origin,
          Cookie: cookie + "=" + session,
          "X-CPM-Request": "1",
          "X-CPM-Context": revision,
        },
        redirect: "error",
        signal: AbortSignal.any([signal, AbortSignal.timeout(24000)]),
      });
      if ([401, 403, 409].includes(response.status))
        throw httpError(response.status, "Проверьте доступ и обновите кабинет.");
      if (!response.ok) throw Error("bff unavailable");
      const data = await response.json();
      return data.data ?? data;
    }
    let lock;
    try {
      const identity = await read("/auth/me");
      const scope = adminScope(identity, revision);
      const url = new URL(req.url, origin);
      const route = url.pathname.slice(prefix.length);
      if (route === "/chats" && req.method === "GET")
        return send(200, {
          chats: db.list(scope),
          firstName: adminFirstName(identity.user),
        });
      let body = {};
      if (req.method === "POST") {
        let raw = "";
        req.setEncoding("utf8");
        for await (const chunk of req) {
          raw += chunk;
          if (raw.length > 12000) throw httpError(413, "Слишком длинный запрос");
        }
        try {
          body = JSON.parse(raw || "{}");
        } catch {
          throw httpError(400, "Неверный запрос");
        }
        if (route === "/chats") {
          if (!allowWrite(scope, "create"))
            return send(429, { error: "Слишком много чатов. Подождите минуту." });
          return send(201, db.create(scope));
        }
      }
      const [, id, action] = route.match(/^\/chats\/([a-f0-9-]{36})\/(messages|pin|send|submissions)$/) ?? [];
      if (!id || !db.chat(scope, id)) return send(404, { error: "Чат не найден" });
      if (req.method === "GET" && action === "submissions") {
        const message = Number(url.searchParams.get("message"));
        if (!Number.isSafeInteger(message) || message < 1)
          return send(400, { error: "Некорректное сообщение" });
        const test = db.testForMessage(scope, id, message);
        if (!test) return send(404, { error: "Для этого сообщения нет таблицы" });
        const { rows } = await collectSubmissions(read, test);
        return send(200, { rows: publicRows(rows) });
      }
      if (req.method === "GET" && action === "messages") {
        const before = Number(url.searchParams.get("before") ?? Number.MAX_SAFE_INTEGER);
        if (!Number.isSafeInteger(before) || before < 1) return send(400, { error: "Некорректная страница" });
        return send(200, db.page(scope, id, before));
      }
      if (req.method === "POST" && action === "pin" && typeof body?.pinned === "boolean")
        return send(200, db.pin(scope, id, body.pinned));
      if (
        req.method !== "POST" ||
        action !== "send" ||
        typeof body?.text !== "string" ||
        !body.text.trim() ||
        body.text.length > 3500
      )
        return send(400, { error: "Проверьте текст сообщения." });
      if (running.has(scope)) return send(409, { error: "Дождитесь ответа в текущем кабинете." });
      if (running.size >= 6 || !allowWrite(scope, "send"))
        return send(429, { error: "Много запросов. Повторите через минуту." });
      if (/sk-[\w-]{12,}/i.test(body.text)) return send(400, { error: "Уберите ключ доступа из сообщения." });
      lock = scope;
      running.add(scope);
      res.writeHead(200, {
        "Content-Type": "application/x-ndjson; charset=utf-8",
        "X-Accel-Buffering": "no",
      });
      const status = (label) => event({ status: label });
      status("Разбираю запрос");
      const text = body.text.trim();
      const past = db.history(scope, id);
      const tools = studioTools({ read, status, chat: id, admin: identity.user, previous: priorTest(past) });
      const masked = await tools.mask(text, past);
      signal.throwIfAborted();
      const user = db.save(scope, id, "user", text, masked);
      event({ user, chat: db.chat(scope, id) });
      const output = await answer({
        settings,
        tools,
        past,
        masked,
        status,
        signal,
        write: (delta) => event({ delta }),
      });
      signal.throwIfAborted();
      const focus = tools.focus(output.masked);
      const result = db.save(scope, id, "assistant", output.text, output.masked, [...tools.sources], focus);
      if (focus && (focus.full || wantsTable(masked))) result.rows = publicRows(tools.report(focus.test));
      event({ done: result, chat: db.chat(scope, id) });
      res.end();
    } catch (error) {
      const message = error.status
        ? error.message
        : signal.aborted
          ? "Запрос остановлен или истекло время ожидания."
          : error.publicMessage || "Не удалось получить данные. Повторите запрос.";
      if (!res.destroyed) {
        if (res.headersSent) {
          event({ error: message });
          res.end();
        } else send(error.status || 502, { error: message });
      }
    } finally {
      if (lock) running.delete(lock);
    }
  });
}
if (import.meta.main) {
  process.umask(0o077);
  const prod = process.env.NODE_ENV === "production";
  const base = new URL("../../dev/local/ai-studio/runtime/", import.meta.url);
  const read = (name) => readFileSync(new URL(name, base), "utf8").trim();
  const key = prod ? readFileSync("/run/secrets/aitunnel", "utf8").trim() : read("key");
  const model = prod ? process.env.STUDIO_MODEL : read("model");
  if (!key || !model) throw Error("Missing studio configuration");
  const db = storage(prod ? "/data/studio.sqlite" : fileURLToPath(new URL("studio.sqlite", base)));
  const app = server(db, { key, model, production: prod });
  app.listen(prod ? 8015 : 3014, prod ? "0.0.0.0" : "::1", () => console.log("AI студия готова"));
  process.on("SIGTERM", () => app.close(() => db.close()));
}
