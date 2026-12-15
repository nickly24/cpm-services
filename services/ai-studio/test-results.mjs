// One test, one division. The compact API sorts confirmed scores descending,
// followed by ungraded submissions. Never return a partial list as complete.
export async function collectSubmissions(read, test, progress = () => {}) {
  if (!/^[0-9a-f]{24}$/.test(test)) throw Error("test id");
  const size = 100;
  const params = new URLSearchParams({ test_id: test, view: "compact", limit: String(size) });
  for (let attempt = 0; attempt < 2; attempt++) {
    const stats = await read("/tests/submissions/stats?test_id=" + test);
    if (!Number.isSafeInteger(stats.accepted) || stats.accepted < 0) throw Error("invalid total");
    const rows = [],
      ids = new Set();
    let changed = false,
      last = Infinity,
      sum = 0,
      ready = 0,
      failed = 0;
    for (let offset = 0; offset < stats.accepted || offset === 0; offset += size) {
      progress("Загружаю сдачи · " + offset + " из " + stats.accepted);
      params.set("offset", String(offset));
      const page = await read("/tests/submissions?" + params);
      if (
        page.total !== stats.accepted ||
        page.offset !== offset ||
        page.items.length !== Math.min(size, page.total - offset)
      ) {
        changed = true;
        break;
      }
      for (const r of page.items) {
        if (
          r.test_id !== test ||
          !r.submission_id ||
          !Number.isSafeInteger(r.account_id) ||
          r.account_id <= 0
        )
          throw Error("invalid submission");
        if (ids.has(r.submission_id)) {
          changed = true;
          break;
        }
        ids.add(r.submission_id);
        const state = r.calculation_status;
        const score = state === "ready" ? r.result?.score : null;
        if (state === "ready") {
          if (!Number.isFinite(score)) throw Error("missing score");
          if (score > last) {
            changed = true;
            break;
          }
          last = score;
          sum += score;
          ready++;
        } else {
          last = -Infinity;
          if (state === "failed") failed++;
        }
        rows.push({
          account: r.account_id,
          name: r.full_name || "Аккаунт " + r.account_id,
          score,
          status: state,
          at: r.accepted_at ?? null,
        });
      }
      if (changed) break;
    }
    if (
      changed ||
      rows.length !== stats.accepted ||
      ready !== stats.ready ||
      failed !== stats.failed ||
      (ready &&
        (!Number.isFinite(stats.average_score) || Math.abs(stats.average_score - sum / ready) > 0.00001))
    )
      continue;
    progress("Проверены все сдачи · " + rows.length);
    return { stats, rows };
  }
  throw Object.assign(Error("inconsistent submissions"), {
    publicMessage: "Список сдач менялся во время загрузки. Повторите запрос.",
  });
}

export function analyzeSubmissions({ stats, rows }, options, alias) {
  const { bottom = false, min_score, max_score, status = "ready" } = options;
  const n = Number.isSafeInteger(options.limit) ? Math.max(1, Math.min(100, options.limit)) : 10;
  const start = Number.isSafeInteger(options.offset) ? Math.max(0, options.offset) : 0;
  const ready = rows.filter((r) => r.score !== null);
  const middle = Math.floor(ready.length / 2);
  const median = ready.length
    ? (ready[middle].score + ready[Math.floor((ready.length - 1) / 2)].score) / 2
    : null;
  const selected = rows.filter((r) => {
    if (status === "ungraded" && r.score !== null) return false;
    if (status === "queued" && (r.score !== null || r.status === "failed")) return false;
    if (!["ungraded", "queued", "all"].includes(status) && status !== r.status) return false;
    if (min_score !== undefined && (r.score === null || r.score < min_score)) return false;
    if (max_score !== undefined && (r.score === null || r.score > max_score)) return false;
    return true;
  });
  if (bottom) selected.sort((a, b) => (a.score ?? Infinity) - (b.score ?? Infinity));
  const sample = selected.slice(start, start + n);
  const next = selected[start + sample.length];
  return {
    accepted: stats.accepted,
    ready: stats.ready,
    queued: stats.queued,
    failed: stats.failed,
    attempts_in_progress: stats.attempts_in_progress,
    attempts_expired: stats.attempts_expired,
    unique_students: new Set(rows.map((r) => r.account)).size,
    average_percent: ready.length ? Math.round(stats.average_score * 100) / 100 : null,
    median_percent: median,
    min_percent: ready.at(-1)?.score ?? null,
    max_percent: ready[0]?.score ?? null,
    matches: selected.length,
    order: bottom ? "lowest_first" : "highest_first",
    offset: start,
    next_offset: next ? start + sample.length : null,
    boundary_tie: !!next && next.score !== null && next.score === sample.at(-1)?.score,
    sample: sample.map((r) => ({
      student: alias(r.account, r.name),
      status: r.status,
      percent: r.score,
      accepted_at: r.at,
    })),
  };
}

const normalize = (value) => value.trim().replace(/\s+/g, " ").toLowerCase().replaceAll("ё", "е");

export function priorTest(past) {
  const reply = past.findLast((m) => m.role === "assistant");
  if (reply?.testFocus) return reply.testFocus;
  if (!reply?.sources?.includes("Тесты")) return null;
  // Older messages lack an ID. Resolve only an unambiguous exact catalog title.
  const titles = [...new Set(Array.from(reply.content.matchAll(/«([^»\n]+)»/gu), (m) => m[1]))];
  return titles.length === 1 && /тест|сдач/iu.test(reply.content) ? { title: titles[0] } : null;
}

export function wantsTable(text) {
  return /таблиц|полны[йе] список|все (?:\d+ )?(?:сдач|работ|результат)|всех (?:сдавших|учеников)|целиком|без ограничений/iu.test(
    normalize(text),
  );
}

// Short unqualified requests reuse the test; other filters go through the model.
function choice(text, previous) {
  const q = normalize(text)
    .replace(/[?.,!…–—-]+/gu, " ")
    .trim();
  if (!q || q.length > 110) return null;
  const low =
    /(?:худш|слабейш|низк|наименьш|минимальн|ниже всех|хуже всех|меньше всех|с конца|антитоп)/u.test(q);
  const high = /(?:лучш|высок|наибольш|максимальн|выше всех|лучше всех|больше всех|^топ)/u.test(q);
  const full = wantsTable(q) || /^(?:а |покажи |дай )?все(?:х)?(?: полностью)?$/.test(q);
  if ((low && high) || (!low && !high && !full)) return null;
  const rest = q.replace(
    /(?:ниже всех|хуже всех|меньше всех|выше всех|лучше всех|больше всех|с конца|без ограничений)/gu,
    " ",
  );
  const words = new Set(
    "а и ну теперь еще кто кого у по в на из с за этот этом этому него там мне же тогда какие какой покажи покажите дай дайте выведи назови пожалуйста самые самый самых самым всех все набрал набрала набрали сдал сдали сдавших написал написали топ антитоп список целиком полностью полный полную вообще".split(
      " ",
    ),
  );
  const tokens = rest.trim().split(/\s+/).filter(Boolean);
  if (
    !tokens.every(
      (w) =>
        words.has(w) ||
        /^\d+$/.test(w) ||
        /^(?:таблиц|сдач|тест|ученик|студент|результат|балл|процент|работ|худш|слабейш|низк|наименьш|минимальн|лучш|высок|наибольш|максимальн)[а-я]*$/u.test(
          w,
        ),
    )
  )
    return null;
  const numbers = tokens.filter((w) => /^\d+$/.test(w));
  if (numbers.length > 1 || (numbers.length && Number(numbers[0]) < 1)) return null;
  return { bottom: low, limit: Number(numbers[0]) || previous.limit || 10, full: full && !low && !high };
}

export async function testFollowup(text, prior, tools) {
  if (!prior) return null;
  const request = choice(text, prior);
  if (!request) return null;
  let { test, title } = prior;
  if (!test) {
    const catalog = await tools.call("tests", { q: title });
    if (catalog.unavailable) return "Не удалось открыть каталог тестов. Попробуйте ещё раз.";
    const found = catalog.items.filter((t) => normalize(t.title) === normalize(title));
    if (found.length !== 1 || catalog.items.length < catalog.total)
      return "Уточните тест и направление. По названию из переписки не удалось однозначно выбрать тест.";
    test = found[0].test;
    title = found[0].title;
  }
  const data = await tools.call("results", { test, ...request });
  if (!data.sample) return "Не удалось проверить все сдачи. Повторите запрос, когда данные обновятся.";
  const label = title ? "по тесту «" + title.replace(/[\r\n|]/g, " ") + "»" : "по этому тесту";
  if (!data.accepted) return "Сдач " + label + " пока нет.";
  if (request.full) {
    const lines = [
      "Все сдачи " +
        label +
        ". Работ — **" +
        data.accepted +
        "**, учеников — **" +
        data.unique_students +
        "**.",
    ];
    if (data.ready)
      lines.push(
        "Средний балл по " +
          data.ready +
          " проверенным работам — **" +
          data.average_percent.toLocaleString("ru-RU") +
          "%**. Диапазон — от " +
          data.min_percent +
          "% до " +
          data.max_percent +
          "%.",
      );
    if (data.ready < data.accepted) lines.push("Без готовой оценки — " + (data.accepted - data.ready) + ".");
    return lines.join("\n");
  }
  if (!data.ready)
    return "Пока нет рассчитанных результатов " + label + ". Принято работ — " + data.accepted + ".";
  const lines = [
    (request.bottom ? "Самые низкие" : "Самые высокие") +
      " результаты " +
      label +
      ". Показано **" +
      data.sample.length +
      " из " +
      data.ready +
      "** проверенных работ.",
    "",
    "| Ученик | Результат |",
    "| --- | --- |",
    ...data.sample.map((r) => "| " + r.student + " | **" + r.percent + "%** |"),
  ];
  if (data.boundary_tie) lines.push("", "Есть и другие работы с таким же баллом, как в последней строке.");
  if (data.accepted > data.ready)
    lines.push(
      "",
      "Без готовой оценки — " + (data.accepted - data.ready) + ". Эти работы в таблицу не вошли.",
    );
  return lines.join("\n");
}
