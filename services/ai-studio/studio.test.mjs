import test from "node:test";
import assert from "node:assert/strict";
import { storage } from "./storage.mjs";
import { adminScope } from "./server.mjs";
import { answer } from "./agent.mjs";
import { adminFirstName, studioTools } from "./tools.mjs";

const admin = {
  role: "admin",
  full_name: "Ильин Николай",
  organization_id: 22,
  division_id: 51,
  account_id: 8,
};
const identity = { user: admin, context_revision: "context" };
const person = { account_id: 74, full_name: "Иванов Иван", class: 10, is_active: true };
const scope = adminScope(identity, "context");
const make = (read) => studioTools({ read, admin, status: () => {}, chat: "aaa" });

test("use the given name for both display orders and the first chat reply", async () => {
  const profile = { ...admin, full_name: "  Алекс   Смирнов " };
  assert.equal(adminFirstName(profile), "Алекс");
  assert.equal(adminFirstName({ full_name: "Смирнов Алекс" }), "Алекс");
  assert.equal(adminFirstName({ full_name: "Алекс" }), "Алекс");
  assert.equal(adminFirstName({ full_name: "Смирнов Алекс Павлович" }), "Алекс");
  assert.equal(adminFirstName({ ...profile, first_name: "Александр" }), "Александр");
  const tools = studioTools({ admin: profile, read: async () => ({}), status: () => {}, chat: "test" });
  const reply = await answer({
    tools, past: [], masked: "Дай краткую сводку по подразделению", status: () => {}, write: () => {},
  });
  assert.match(reply.text, /^Алекс, /);
});

test("admin only, matching revision, numeric scope", () => {
  assert.equal(scope, "22/51/8");
  for (const patch of [
    { role: "staff_admin" },
    { role: "student" },
    { division_id: null },
    { account_id: 0 },
  ]) {
    assert.throws(() => adminScope({ ...identity, user: { ...admin, ...patch } }, "context"), {
      status: 403,
    });
  }
  assert.throws(() => adminScope(identity, "other"), { status: 403 });
});
test("chat isolation, pinning and cursor pagination", () => {
  const db = storage(":memory:");
  const { id } = db.create(scope);
  db.pin(scope, id, true);
  for (let n = 1; n <= 60; n++) db.save(scope, id, "user", "Важно " + n, "скрыто");
  const page = db.page(scope, id);
  assert.equal(page.messages.length, 24);
  assert.equal(page.messages.at(0).content, "Важно 37");
  assert.equal(page.more, true);
  assert.equal(db.page(scope, id, 13).more, false);
  const next = db.page(scope, id, page.messages[0].id);
  assert.equal(next.messages.at(-1).content, "Важно 36");
  assert.equal(db.history(scope, id).length, 12);
  assert.equal(db.history(scope, id).at(-1).content, "скрыто");
  for (const other of ["11/51/8", "22/50/8", "22/51/9"]) {
    assert.equal(db.pin(other, id, false), undefined);
    assert.equal(db.chat(other, id), undefined);
    assert.equal(db.page(other, id).messages.length, 0);
    assert.equal(db.history(other, id).length, 0);
    assert.throws(() => db.save(other, id, "user", "abc", "abc"));
  }
  assert.equal(db.list(scope)[0].pinned, 1);
  assert.equal(db.pin(scope, id, false).pinned, 0);
  db.close();
});
test("name masking, local restoration, no login or raw grades in tool input", async () => {
  const tools = make(async () => [{ ...person, login: "do_not_share" }]);
  const query = await tools.mask("Иванов Иван, почта example@cpm.ru", []);
  assert.match(query, /^S[\da-f]{8}, почта \[скрыто\]$/);
  const alias = query.split(",")[0];
  assert.equal(await tools.mask("Покажи Иванова", []), "Покажи " + alias);
  assert.equal(tools.restore(alias), person.full_name);
  const out = JSON.stringify(await tools.call("students", { student: alias }));
  assert.ok(!out.includes("Иванов") && !out.includes("do_not_share"));
  assert.equal(tools.first, "Николай");
});
test("movement uses common students and the same publication IDs", async () => {
  const student = (place, score) => ({
    profile: person,
    place,
    rating: { final_rating: score, tests: { rating: 50 }, homework: { rating: 10 }, exams: { rating: 4 } },
  });
  const tools = make(async (path) => {
    if (path === "/ratings/versions")
      return {
        versions: [
          { id: "a", revision: 1 },
          { id: "b", revision: 2 },
        ],
      };
    const before = path.endsWith("=a");
    return {
      publication: { version_id: before ? "a" : "b" },
      students: [before ? student(1, 50) : student(7, 52)],
    };
  });
  const result = await tools.call("changes");
  assert.equal(result.largest[0].places_gained, -6);
  assert.equal(result.largest[0].score_now, 52);
  assert.ok(!JSON.stringify(result).includes("Иванов"));
});
test("student submission list never uses compact without test_id, pending is not zero", async () => {
  const tools = make(async (path) => {
    if (path.startsWith("/core/")) return [person];
    if (path.startsWith("/ratings/")) return { rating: null };
    if (path.startsWith("/tests/submissions/stats")) return { ready: 1, accepted: 2, average_score: 0 };
    assert.ok(path.includes("account_id=74") && !path.includes("view=compact"));
    return {
      items: [
        { ...person, calculation_status: "queued", result: { score: 0 } },
        { ...person, calculation_status: "ready", result: { score: 0 } },
      ],
    };
  });
  const result = await tools.call("performance", { student: await tools.mask("Иванов", []) });
  assert.deepEqual(
    result.submissions.sample.map((s) => s.percent),
    [null, 0],
  );
});
test("SSE: tool call fragments, UTF-8 boundaries, private alias and reasoning", async (t) => {
  const tools = make(async () => [person]);
  const alias = await tools.mask("Иванов", []);
  let step = 0,
    visible = "";
  t.mock.method(globalThis, "fetch", async (url, request) => {
    const sent = JSON.parse(request.body);
    assert.equal(sent.model, "gpt-6.2-sol");
    assert.ok(!request.body.includes("Иванов"));
    const deltas =
      step++ === 0
        ? [
            {
              tool_calls: [
                { id: "one", index: 0, function: { name: "students", arguments: '{"student":"' } },
              ],
            },
            { tool_calls: [{ index: 0, function: { arguments: alias + '"}' } }] },
          ]
        : [
            { reasoning_content: "never show" },
            { content: "Ученик " + alias.slice(0, 4) },
            { content: alias.slice(4) },
          ];
    const s =
      deltas.map((delta) => "data: " + JSON.stringify({ choices: [{ delta }] }) + "\n\n").join("") +
      "data: [DONE]\n\n";
    return new Response(
      new ReadableStream({
        start(c) {
          for (const byte of new TextEncoder().encode(s)) c.enqueue(Uint8Array.of(byte));
          c.close();
        },
      }),
    );
  });
  const out = await answer({
    settings: { model: "gpt-6.2-sol", key: "fake" },
    tools,
    past: [],
    masked: alias,
    status: () => {},
    signal: AbortSignal.timeout(2000),
    write: (v) => (visible += v),
  });
  assert.equal(visible, "Николай, ученик Иванов Иван");
  assert.equal(out.text, visible);
  assert.equal(out.masked, "Ученик " + alias);
});

test("instant overview keeps every count when the division has no publication", async () => {
  const tools = make(async (path) =>
    path.startsWith("/core")
      ? { totals: { students: 502, groups: 1 } }
      : path.startsWith("/tests")
        ? { total: 15, items: [] }
        : { total: 0, ratings: [], publication: null },
  );
  const out = await answer({
    tools,
    past: [],
    masked: "Дай краткую сводку по подразделению",
    status: () => {},
    write: () => {},
  });
  assert.match(out.text, /Николай, вот/);
  assert.match(out.text, /502.*15/);
  assert.match(out.text, /Рейтинг ещё не опубликован/);
  assert.doesNotMatch(out.text, /оценок нет/);
});
