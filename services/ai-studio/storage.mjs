import { DatabaseSync } from "node:sqlite";
import { randomUUID } from "node:crypto";

export function storage(path) {
  const db = new DatabaseSync(path);
  db.exec(`PRAGMA foreign_keys=ON;
    CREATE TABLE IF NOT EXISTS chats (
      id TEXT PRIMARY KEY, scope TEXT NOT NULL, title TEXT NOT NULL, pinned INTEGER DEFAULT 0, updated INTEGER NOT NULL);
    CREATE INDEX IF NOT EXISTS sidebar ON chats(scope,pinned DESC,updated DESC);
    CREATE TABLE IF NOT EXISTS messages (
      id INTEGER PRIMARY KEY, chat TEXT REFERENCES chats ON DELETE CASCADE, role TEXT NOT NULL,
      content TEXT NOT NULL, masked TEXT NOT NULL, sources TEXT NOT NULL, created INTEGER NOT NULL);
    CREATE INDEX IF NOT EXISTS history ON messages(chat,id DESC);
    CREATE TABLE IF NOT EXISTS message_test (
      message_id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
      test_id TEXT NOT NULL, title TEXT NOT NULL, row_limit INTEGER NOT NULL);`);
  const prepare = (sql) => db.prepare(sql);
  const chat = (scope, id) =>
    prepare("SELECT id,title,pinned,updated FROM chats WHERE scope=? AND id=?").get(scope, id);
  return {
    chat,
    ready() {
      prepare("SELECT id FROM chats LIMIT 1").get();
    },
    list(scope) {
      return prepare(
        "SELECT id,title,pinned,updated FROM chats WHERE scope=? ORDER BY pinned DESC,updated DESC",
      ).all(scope);
    },
    create(scope) {
      const id = randomUUID();
      prepare("INSERT INTO chats(id,scope,title,updated) VALUES(?,?,?,?)").run(
        id,
        scope,
        "Новый чат",
        Date.now(),
      );
      return chat(scope, id);
    },
    pin(scope, id, pinned) {
      prepare("UPDATE chats SET pinned=? WHERE scope=? AND id=?").run(+pinned, scope, id);
      return chat(scope, id);
    },
    testForMessage(scope, id, message) {
      return prepare(`SELECT t.test_id FROM message_test t JOIN messages m ON m.id=t.message_id
        JOIN chats c ON c.id=m.chat WHERE c.scope=? AND c.id=? AND t.message_id=?`).get(scope, id, message)
        ?.test_id;
    },
    page(scope, id, before = Number.MAX_SAFE_INTEGER) {
      const rows =
        prepare(`SELECT id,role,content,sources,created, EXISTS(SELECT 1 FROM message_test WHERE message_id=messages.id) AS hasReport FROM messages WHERE chat IN
        (SELECT id FROM chats WHERE scope=? AND id=?) AND id<? ORDER BY id DESC LIMIT 25`).all(
          scope,
          id,
          before,
        );
      return {
        more: rows.length > 24,
        messages: rows
          .slice(0, 24)
          .reverse()
          .map((m) => ({ ...m, sources: JSON.parse(m.sources) })),
      };
    },
    history(scope, id) {
      return prepare(`SELECT role,masked AS content,sources,test_id,
        message_test.title AS test_title,row_limit FROM messages
        LEFT JOIN message_test ON message_test.message_id=messages.id WHERE chat IN
       (SELECT id FROM chats WHERE scope=? AND id=?) AND masked<>'' ORDER BY id DESC LIMIT 12`)
        .all(scope, id)
        .reverse()
        .map(({ role, content, sources, test_id, test_title, row_limit }) => ({
          role,
          content,
          sources: JSON.parse(sources),
          ...(test_id ? { testFocus: { test: test_id, title: test_title, limit: row_limit } } : {}),
        }));
    },
    save(scope, id, role, content, masked, sources = [], testFocus = null) {
      if (!chat(scope, id)) throw Error("scope");
      const now = Date.now();
      db.exec("BEGIN IMMEDIATE");
      try {
        const row = prepare(
          "INSERT INTO messages(chat,role,content,masked,sources,created) VALUES(?,?,?,?,?,?)",
        ).run(id, role, content, masked, JSON.stringify(sources), now);
        if (role === "assistant" && testFocus?.test) {
          prepare("INSERT INTO message_test(message_id,test_id,title,row_limit) VALUES(?,?,?,?)").run(
            row.lastInsertRowid,
            testFocus.test,
            testFocus.title ?? "",
            testFocus.limit ?? 10,
          );
        }
        prepare(`UPDATE chats SET updated=?, title=CASE WHEN title='Новый чат' AND ?='user'
          THEN ? ELSE title END WHERE scope=? AND id=?`).run(
          now,
          role,
          content.replace(/\s+/g, " ").slice(0, 74),
          scope,
          id,
        );
        db.exec("COMMIT");
        return {
          id: row.lastInsertRowid,
          role,
          content,
          sources,
          created: now,
          hasReport: !!testFocus?.test,
        };
      } catch (err) {
        db.exec("ROLLBACK");
        throw err;
      }
    },
    close() {
      db.close();
    },
  };
}
