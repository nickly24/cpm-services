import test from "node:test";
import assert from "node:assert/strict";
import { collectSubmissions, priorTest, testFollowup } from "./test-results.mjs";
import { studioTools } from "./tools.mjs";
import { storage } from "./storage.mjs";

const id = "ab".repeat(12);
const title = "Проверка знаний";
const noop = () => {};
function fixture() {
  const rows = Array.from({ length: 268 }, (_, i) => ({
    test_id: id,
    submission_id: "work-" + i,
    account_id: i === 1 ? 1 : i + 1,
    full_name: "Ученик " + (i + 1),
    calculation_status: i === 266 ? "processing" : i === 267 ? "failed" : "ready",
    result: { score: i < 266 ? Math.round(100 - (i * 100) / 265) : 99 },
  }));
  const offsets = [];
  const read = async (path) => {
    const url = new URL(path, "http://localhost");
    if (url.pathname === "/tests/catalog") return { total: 1, items: [{ test: { id, title } }] };
    assert.equal(url.searchParams.get("test_id"), id);
    if (url.pathname.endsWith("/stats"))
      return { accepted: 268, ready: 266, queued: 1, failed: 1, average_score: 50 };
    assert.equal(url.searchParams.get("view"), "compact");
    assert.equal(url.searchParams.get("limit"), "100");
    const offset = Number(url.searchParams.get("offset"));
    offsets.push(offset);
    return { total: 268, offset, items: rows.slice(offset, offset + 100) };
  };
  const tools = studioTools({ read, admin: {}, status: noop, chat: "demo" });
  return { read, offsets, rows, tools };
}

test("268 submissions: paginate without dropping attempts, filter the full set, reuse one snapshot", async () => {
  const { tools, offsets } = fixture();
  const all = [];
  let offset = 0;
  do {
    const page = await tools.call("results", { test: id, limit: 100, status: "all", offset });
    all.push(...page.sample);
    offset = page.next_offset;
  } while (offset !== null);
  assert.equal(all.length, 268);
  assert.equal(all[0].percent, 100);
  assert.equal(all[265].percent, 0);
  assert.equal(all[267].percent, null);
  assert.doesNotMatch(JSON.stringify(all), /Ученик/);
  const low = await tools.call("results", { test: id, bottom: true, max_score: 1, limit: 1 });
  assert.equal(low.matches, 4);
  assert.equal(low.boundary_tie, true);
  assert.equal(low.sample[0].percent, 0);
  assert.equal(low.unique_students, 267);
  assert.equal(low.median_percent, 50);
  assert.equal(low.min_percent, 0);
  assert.equal(low.max_percent, 100);
  assert.equal((await tools.call("results", { test: id, status: "queued" })).matches, 1);
  assert.equal((await tools.call("results", { test: id, status: "ungraded" })).matches, 2);
  assert.equal(tools.report(id).length, 268);
  assert.deepEqual(offsets, [0, 100, 200]);
});

test("retry changing pages, fail closed on persistent duplicates and wrong test IDs", async () => {
  const { read, offsets, rows } = fixture();
  let once = true;
  const report = await collectSubmissions(async (path) => {
    const page = await read(path);
    if (once && page.offset === 100) {
      page.items[0] = rows[99];
      once = false;
    }
    return page;
  }, id);
  assert.equal(report.rows.length, 268);
  assert.deepEqual(offsets, [0, 100, 0, 100, 200]);
  rows[100] = rows[99];
  await assert.rejects(collectSubmissions(read, id), /inconsistent/);
  rows[0].test_id = "cd".repeat(12);
  await assert.rejects(collectSubmissions(read, id), /invalid submission/);
});

test("an empty internal test has no confirmed zeroes", async () => {
  const empty = await collectSubmissions(
    async (path) =>
      path.includes("/stats")
        ? { accepted: 0, ready: 0, failed: 0, average_score: null }
        : { items: [], total: 0, offset: 0 },
    id,
  );
  assert.deepEqual(empty.rows, []);
});

test("legacy test title, real minima, full follow-up and message access isolation", async () => {
  const { tools } = fixture();
  const db = storage(":memory:");
  try {
    const scope = "1/1/1",
      chat = db.create(scope).id;
    const msg = "Только 10 лучших сдач по тесту «" + title + "».";
    db.save(scope, chat, "assistant", msg, msg, ["Тесты"]);
    const old = priorTest(db.history(scope, chat));
    assert.deepEqual(old, { title });
    const low = await testFollowup("а худшие кто?", old, tools);
    assert.match(low, /10 из 266/);
    assert.match(tools.restore(low), /Ученик 265 \| \*\*0%/);
    assert.doesNotMatch(tools.restore(low), /Ученик 267 /);
    const answer = db.save(scope, chat, "assistant", tools.restore(low), low, ["Тесты"], tools.focus(low));
    const current = priorTest(db.history(scope, chat));
    assert.equal(current.test, id);
    assert.equal(db.testForMessage(scope, chat, answer.id), id);
    assert.equal(db.testForMessage(scope, db.create(scope).id, answer.id), undefined);
    assert.equal(db.testForMessage("1/2/1", chat, answer.id), undefined);
    assert.equal(db.page(scope, chat).messages.at(-1).hasReport, 1);
    for (const prompt of ["дай мне таблицу сдачь", "покажи все сдачи", "а все 268 сдач?"]) {
      const reply = await testFollowup(prompt, current, tools);
      assert.match(reply, /Работ — \*\*268\*\*/);
      assert.equal(tools.focus(reply).full, true);
    }
    assert.equal(await testFollowup("А худшие по другому тесту?", current, tools), null);
    assert.equal(priorTest([{ role: "assistant", content: msg + " Или «Иной»", sources: ["Тесты"] }]), null);
  } finally {
    db.close();
  }
});
