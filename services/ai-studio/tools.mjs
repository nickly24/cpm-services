import { collectSubmissions, analyzeSubmissions } from "./test-results.mjs";
import { createHash } from "node:crypto";

const definitions = {
  overview: [
    "Собираю сводку",
    "Количество учеников, групп, школ, внутренних тестов и опубликованный рейтинг подразделения.",
  ],
  ranking: [
    "Изучаю рейтинг",
    "Топ или нижние места из последней публикации. limit 1–30, bottom для последних мест.",
    { limit: "integer", bottom: "boolean" },
  ],
  changes: [
    "Сравниваю публикации",
    "Кто потерял или набрал места между двумя последними публикациями. growth=true для роста.",
    { growth: "boolean" },
  ],
  students: [
    "Ищу учеников",
    "Профиль по коду Sxxxxxxxx или фильтр по классу. Без фильтра возвращает численность и первые 12.",
    { student: "string", grade: "integer" },
  ],
  performance: [
    "Проверяю баллы ученика",
    "Рейтинг ученика, направления, ДЗ, экзамены, официальные сдачи. student — точный код Sxxxxxxxx.",
    { student: "string" },
  ],
  tests: [
    "Ищу в каталоге тестов",
    "Внутренние тесты. q — фрагмент названия без кавычек. Пустая строка для обзора.",
    { q: "string" },
  ],
  results: [
    "Проверяю сдачи теста",
    "Загружает ВСЕ официальные сдачи одного теста. test — ID из каталога или контекста. Сводка по всему тесту, matches — число работ после фильтров. min_score, max_score включительно, bottom=true от низких баллов. status: ready по умолчанию, all, ungraded, queued, failed. sample — страница, limit 1–100, offset=next_offset. student — код отдельного ученика. Для таблицы всех сдач вызови один раз без student: интерфейс покажет полный список самостоятельно.",
    {
      test: "string",
      student: "string",
      bottom: "boolean",
      limit: "integer",
      offset: "integer",
      min_score: "number",
      max_score: "number",
      status: "string",
    },
  ],
};
export const schemas = Object.entries(definitions).map(([name, [, description, fields = {}]]) => ({
  type: "function",
  function: {
    name,
    description,
    parameters: {
      type: "object",
      properties: Object.fromEntries(Object.entries(fields).map(([key, type]) => [key, { type }])),
      additionalProperties: false,
    },
  },
}));
const rounded = (n) => (Number.isFinite(n) ? Math.round(100 * n) / 100 : null);
const simple = (s) => String(s).toLowerCase().replaceAll("ё", "е");
const period = (p) => p && { revision: p.revision, from: p.date_from, to: p.date_to, as_of: p.as_of };
const shortcut =
  /^(Дай краткую сводку по подразделению|Покажи топ-10 учеников последнего рейтинга|Кто потерял больше всего мест в рейтинге|Покажи последние тесты из каталога)[.?!]?$/i;
export function adminFirstName(admin) {
  const given = admin.first_name?.trim();
  if (given) return given;
  const [first, second, third] = (admin.full_name ?? "").trim().split(/\s+/);
  if (!second) return first;
  // CPM also has legacy surname-first records. Default to given name first.
  const surname = /(?:ов|ев|ёв|ин|ын|ский|цкий|ова|ева|ёва|ина|ына|ская|цкая)$/iu;
  if (third && /(?:ович|евич|овна|евна|ична)$/iu.test(third)) return second;
  return surname.test(first) && !surname.test(second) ? second : first;
}

export function studioTools({ read, status, chat, admin, previous }) {
  const titles = new Map(),
    consulted = new Map(),
    reports = new Map();
  if (previous?.test) titles.set(previous.test, previous.title);
  function focus(content) {
    const candidates = [...consulted.values()];
    if (candidates.length === 1) return candidates[0];
    const named = candidates.filter((c) => c.title && content.includes("«" + c.title + "»"));
    return named.length === 1 ? named[0] : null;
  }
  const sources = new Set(),
    people = new Map(),
    names = new Map();
  let all;
  const code = (id, name) => {
    if (!Number.isSafeInteger(id) || id <= 0) return null;
    const key =
      "S" +
      createHash("sha256")
        .update(chat + "/" + id)
        .digest("hex")
        .slice(0, 8);
    if (!people.has(key)) people.set(key, { account_id: id, full_name: name });
    return key;
  };
  async function roster() {
    if (all) return all;
    const list = [];
    for (let offset = 0; offset < 10000; offset += 200) {
      const rows = await read("/core/students?limit=200&offset=" + offset);
      if (!Array.isArray(rows)) throw Error("students");
      for (const { account_id, full_name, class: grade, is_active } of rows) {
        const key = code(account_id, full_name);
        people.set(key, { account_id, full_name, grade, active: !!is_active });
        list.push(key);
        for (const token of simple(full_name).match(/[\p{L}-]{3,}/gu) ?? []) {
          if (!names.has(token)) names.set(token, new Set());
          names.get(token).add(key);
        }
      }
      if (rows.length < 200) return (all = list);
    }
    throw Error("roster limit");
  }
  async function mask(text, past) {
    const clean = text.replace(
      /sk-[\w-]{12,}|[\w.-]+@[\w.-]+\.[a-z]+|\+?[78][\d ()-]{9,17}\d|@[\w_]{4,}/gi,
      "[скрыто]",
    );
    if (shortcut.test(clean) && !past.length) return clean;
    status("Сверяю список учеников");
    await roster();
    const tokens = [...clean.matchAll(/[\p{L}-]{3,}|\d+/gu)];
    const groups = [];
    for (const t of tokens) {
      const word = simple(t[0]);
      let matches = names.get(word);
      if (!matches && word.length >= 5) {
        const stem = word.replace(/(ов|ев|ин)(а|у|ым|ой|у|е)$/u, "$1");
        const forms = [
          stem,
          stem + "а",
          word.replace(/(ого|ому|им|ом)$/u, "ий"),
          word.replace(/(у|ы|е)$/u, "а"),
        ];
        const ids = forms.flatMap((f) => Array.from(names.get(f) ?? []));
        if (ids.length) matches = new Set(ids);
      }
      if (
        !matches &&
        /^\d+$/.test(word) &&
        word.length >= 3 &&
        !/[\p{L}\d]/u.test(clean[t.index - 1] || "") &&
        !/[\p{L}\d]/u.test(clean[t.index + word.length] || "")
      ) {
        const key = all.find((k) => people.get(k).account_id === Number(word));
        if (key) matches = new Set([key]);
      }
      if (!matches) continue;
      const prev = groups.at(-1),
        end = t.index + t[0].length;
      if (prev && /^\s+$/.test(clean.slice(prev.end, t.index))) {
        const same = prev.keys.filter((k) => matches.has(k));
        if (same.length) {
          prev.keys = same;
          prev.end = end;
          continue;
        }
      }
      groups.push({ start: t.index, end, keys: [...matches] });
    }
    let safe = clean;
    for (const g of groups.reverse()) {
      const ref =
        g.keys.length === 1
          ? g.keys[0]
          : "[несколько учеников: " +
            g.keys.slice(0, 6).join(", ") +
            (g.keys.length > 6 ? " и другие" : "") +
            "]";
      safe = safe.slice(0, g.start) + ref + safe.slice(g.end);
    }
    return safe;
  }
  const restore = (text) =>
    text.replace(/S[0-9a-f]{8}/gi, (k) => people.get("S" + k.slice(1).toLowerCase())?.full_name || "ученик");
  const row = ({ profile: p, rating: r, place }) => ({
    student: code(p.account_id, p.full_name),
    grade: p.class,
    place,
    score: rounded(r.final_rating),
    homework: rounded(r.homework.rating),
    exams: rounded(r.exams.rating),
    tests: rounded(r.tests.rating),
  });
  const table = async (limit, offset = 0, v = "") =>
    read(
      "/ratings/table?limit=" + limit + "&offset=" + offset + (v ? "&version=" + encodeURIComponent(v) : ""),
    );
  const catalog = (q) =>
    read(
      "/tests/catalog?view=admin&include_external=false&offset=0&limit=12&q=" +
        encodeURIComponent(String(q || "").slice(0, 120)),
    );
  async function results(test, student, options = {}) {
    if (test && !/^[0-9a-f]{24}$/.test(test)) return { error: "Нужен ID из каталога" };
    if (!student && test) {
      let report = reports.get(test);
      if (!report) {
        report = await collectSubmissions(read, test, status);
        reports.set(test, report);
      }
      const limit = Number.isInteger(options.limit) ? Math.max(1, Math.min(100, options.limit)) : 10;
      consulted.set(test, {
        test,
        title: titles.get(test) || "",
        limit: options.full ? 10 : limit,
        full: options.full === true,
      });
      sources.add("Тесты");
      return { test, title: titles.get(test), ...analyzeSubmissions(report, options, code) };
    }
    const p = people.get(student);
    if (!p) return { error: "Уточните ученика" };
    const params = new URLSearchParams({ account_id: String(p.account_id) });
    if (test) params.set("test_id", test);
    const [stats, page] = await Promise.all([
      read("/tests/submissions/stats?" + params),
      read("/tests/submissions?" + (test ? "view=compact&" : "") + "limit=10&offset=0&" + params),
    ]);
    sources.add("Тесты");
    return {
      accepted: stats.accepted,
      ready: stats.ready,
      queued: stats.queued,
      failed: stats.failed,
      average_percent: rounded(stats.average_score),
      attempts_in_progress: stats.attempts_in_progress,
      attempts_expired: stats.attempts_expired,
      sample: page.items.map((s) => ({
        student: code(s.account_id, s.full_name),
        test: s.test_id,
        status: s.calculation_status,
        percent: s.calculation_status === "ready" ? s.result?.score : null,
        accepted_at: s.accepted_at,
      })),
    };
  }
  async function optional(p) {
    try {
      return await p;
    } catch (err) {
      if (err.status || err.publicMessage) throw err;
      return { unavailable: true };
    }
  }
  const handlers = {
    async overview() {
      const [core, tests, rating] = await Promise.all([
        optional(read("/core/dashboard")),
        optional(catalog("")),
        optional(table(1)),
      ]);
      if (core.totals) sources.add("Пользователи");
      if (tests.items) sources.add("Тесты");
      if (rating.ratings) sources.add("Рейтинг");
      return {
        totals: core.totals ?? null,
        internal_tests: tests.total ?? null,
        students_in_published_ranking: rating.publication ? rating.total : null,
        ranking: rating.unavailable
          ? "источник недоступен"
          : (period(rating.publication) ?? "рейтинг ещё не опубликован"),
      };
    },
    async ranking({ limit, bottom }) {
      const n = Number.isInteger(limit) ? Math.max(1, Math.min(limit, 30)) : 10;
      let t = await table(n);
      if (bottom && t.total > n) t = await table(n, t.total - n, t.publication.version_id);
      sources.add("Рейтинг");
      const fresh = t.publication
        ? await optional(read("/ratings/freshness?version=" + encodeURIComponent(t.publication.version_id)))
        : null;
      return {
        total: t.total,
        publication: period(t.publication),
        stale: fresh?.freshness?.is_stale ?? null,
        rows: t.ratings.map(row),
      };
    },
    async changes({ growth }) {
      const { versions } = await read("/ratings/versions");
      sources.add("Рейтинг");
      const [latest, previous] = versions.sort((a, b) => b.revision - a.revision);
      if (!previous) return { publications: versions.length, comparison: false };
      async function report(version) {
        const d = await read("/ratings/report?view=compact&version=" + encodeURIComponent(version.id));
        if (d.publication?.version_id !== version.id) throw Error("version");
        return d.students.map(row);
      }
      const a = await report(previous),
        b = await report(latest);
      const byStudent = new Map(a.map((r) => [r.student, r]));
      const common = b.filter((r) => byStudent.has(r.student));
      const changes = common
        .map((r) => {
          const old = byStudent.get(r.student);
          return {
            student: r.student,
            from: old.place,
            to: r.place,
            places_gained: old.place - r.place,
            score_was: old.score,
            score_now: r.score,
            homework_delta: rounded(r.homework - old.homework),
            tests_delta: rounded(r.tests - old.tests),
            exams_delta: rounded(r.exams - old.exams),
          };
        })
        .filter((x) => (growth ? x.places_gained > 0 : x.places_gained < 0))
        .sort((x, y) => Math.abs(y.places_gained) - Math.abs(x.places_gained));
      return {
        previous: period(previous),
        latest: period(latest),
        common: common.length,
        count: changes.length,
        largest: changes.slice(0, 12),
      };
    },
    async students({ student, grade }) {
      const keys = (await roster()).filter(
        (k) => (!student || k === student) && (!grade || people.get(k).grade === grade),
      );
      sources.add("Пользователи");
      return {
        total: keys.length,
        sample: keys.slice(0, 12).map((student) => ({
          student,
          grade: people.get(student).grade,
          active: people.get(student).active,
        })),
      };
    },
    async performance({ student }) {
      const p = people.get(student);
      if (!p) return { error: "Уточните ученика" };
      const [d, submissions] = await Promise.all([
        optional(read("/ratings/accounts/" + p.account_id)),
        optional(results(null, student)),
      ]);
      if (!d.unavailable) sources.add("Рейтинг");
      const r = d.rating?.rating;
      return {
        student,
        grade: p.grade,
        submissions,
        publication: d.freshness?.as_of,
        stale: d.freshness?.is_stale,
        rating: !r
          ? d.unavailable
            ? "недоступен"
            : null
          : {
              ...row(d.rating),
              directions: r.tests.directions,
              tests: r.tests.details.slice(0, 45).map((t) => [t.title, t.score, t.calculation_status]),
              homework: r.homework.details.slice(0, 25).map((t) => [t.name, t.score, t.status]),
              exams: r.exams.details.slice(0, 20).map((t) => [t.exam_name, t.score, t.status]),
            },
      };
    },
    async tests({ q }) {
      const d = await catalog(q);
      for (const { test } of d.items) titles.set(test.id, test.title);
      sources.add("Тесты");
      return {
        total: d.total,
        items: d.items.map(({ test: t }) => ({
          test: t.id,
          title: t.title,
          direction: t.direction_name,
          questions: t.question_count,
        })),
      };
    },
    results: ({ test = previous?.test, student, ...options }) =>
      test ? results(test, student, options) : { error: "Сначала найдите тест" },
  };
  async function call(name, args = {}) {
    if (!Object.hasOwn(handlers, name)) return { error: "Нет такого инструмента" };
    status(name === "results" && args?.bottom ? "Ищу самые низкие баллы" : definitions[name][0]);
    return optional(handlers[name](args ?? {}));
  }
  return {
    mask,
    restore,
    sources,
    call,
    focus,
    report: (test) => reports.get(test)?.rows,
    first: adminFirstName(admin),
  };
}
