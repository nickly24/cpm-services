import test from "node:test";
import assert from "node:assert/strict";
import { once } from "node:events";
import { server } from "./server.mjs";
import { storage } from "./storage.mjs";
import http from "node:http";

test("production origin, session cookie, admin context and isolation", async (t) => {
  const db = storage(":memory:");
  const app = server(db, { production: true });
  app.listen(0, "127.0.0.1");
  await once(app, "listening");
  t.after(() => {
    app.close();
    db.close();
  });
  const path = "/bff/studio/chats";
  const headers = {
    host: "back1.cpm-lms.ru",
    origin: "https://cpm-lms.ru",
    cookie: "other=private; cpm_bff=demo",
    "x-cpm-context": "revision",
    "x-cpm-request": "1",
  };
  async function request(method = "GET", changes = {}, route = path) {
    const req = http.request({
      hostname: "127.0.0.1",
      port: app.address().port,
      path: route,
      method,
      headers: { ...headers, ...changes },
    });
    req.end();
    const [response] = await once(req, "response");
    let raw = "";
    for await (const chunk of response) raw += chunk;
    return [response.statusCode, raw ? JSON.parse(raw) : null];
  }
  let role = "student",
    account = 1;
  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url, "http://bff:8001/bff/auth/me");
    assert.equal(options.headers.Cookie, "cpm_bff=demo");
    assert.equal(options.headers.Origin, headers.origin);
    return Response.json({
      context_revision: "revision",
      user: { role, account_id: account, organization_id: 2, division_id: 4, first_name: "Демо" },
    });
  });
  assert.equal((await request("GET", {}, "/health/ready"))[0], 200);
  assert.equal((await request("OPTIONS"))[0], 204);
  assert.equal((await request("GET", { origin: "http://localhost:3012" }))[0], 403);
  assert.equal((await request("GET", { cookie: "cpm_admin_live=demo" }))[0], 401);
  assert.equal((await request())[0], 403);
  role = "staff_admin";
  assert.equal((await request())[0], 403);
  role = "admin";
  assert.equal((await request("GET", { "x-cpm-context": "old" }))[0], 403);
  assert.equal((await request("POST"))[0], 201);
  assert.equal((await request())[1].chats.length, 1);
  account++;
  assert.deepEqual((await request())[1].chats, []);
});
