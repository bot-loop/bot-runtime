import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { cpSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { judge, readJSON } from "./judge.mjs";

const dir = fileURLToPath(new URL("../../task/testdata", import.meta.url));
const cases = () => readJSON(join(dir, "cases.json"));

// 고친 목록에서 실패한 사례의 이름.
function failed(change) {
  const c = cases();
  change(c);
  return judge(c, dir).failures.map((failure) => failure.slice(0, failure.indexOf(": 판정")));
}

test("사례가 모두 기대값과 같다", () => {
  assert.deepEqual(failed(() => {}), []);
});

test("schema의 기대값을 하나 뒤집으면 그 사례가 실패한다", () => {
  cases().schema.forEach(({ name }, i) => {
    assert.deepEqual(failed((c) => (c.schema[i].valid = !c.schema[i].valid)), [`schema ${name}`]);
  });
});

test("match의 기대값을 하나 바꾸면 그 사례가 실패한다", () => {
  cases().match.forEach(({ name, mismatch }, i) => {
    assert.deepEqual(failed((c) => (c.match[i].mismatch = mismatch ? "" : "target")), [`match ${name}`]);
  });
});

test("required에서 필드를 하나 빼거나 더하면 그 필드가 실패한다", () => {
  for (const [file, paths] of Object.entries(cases().required)) {
    paths.forEach((path, i) => {
      assert.deepEqual(failed((c) => c.required[file].splice(i, 1)), [`required ${file}${path}`]);
    });
  }
  const file = "slack-mention.task.json";
  assert.deepEqual(failed((c) => c.required[file].push("/reply_to")), [`required ${file}/reply_to`]);
});

test("기대값이 없는 사례는 실패한다", () => {
  assert.equal(failed((c) => delete c.schema[0].valid).length, 1);
  assert.equal(failed((c) => delete c.match[0].mismatch).length, 1);
});

test("match의 출력이 스키마를 어기면 실패한다", () => {
  const { name } = cases().match[0];
  const patch = [{ op: "add", path: "/added_later", value: 1 }, { op: "remove", path: "/evidence_refs" }];
  assert.deepEqual(failed((c) => (c.match[0].patch = patch)), [`match ${name}의 스키마`]);
});

test("판정할 수 없는 목록은 거부한다", () => {
  const file = "slack-mention.task.json";
  for (const [change, message] of [
    [(c) => (c.added = []), /모르는 목록/],
    [(c) => (c.schema = []), /빈 목록/],
    [(c) => (c.match = []), /빈 목록/],
    [(c) => delete c.required[file], /required의 파일과 골든 파일이 다름/],
    [(c) => c.required[file].push("/typo"), /필드 \/typo가 없음/],
    [(c) => (c.schema[0].patch = [{ op: "remove", path: "/typo" }]), /지울 필드 \/typo가 없음/],
    [(c) => (c.schema[0].patch = [{ op: "replace", path: "/task_id", value: "a" }]), /모르는 연산/],
  ]) {
    assert.throws(() => failed(change), message);
  }
});

test("check.mjs는 기대값이나 골든 파일이 어긋나면 종료 코드 1로 끝난다", (t) => {
  const copy = mkdtempSync(join(tmpdir(), "ajvcases-"));
  t.after(() => rmSync(copy, { recursive: true }));
  cpSync(dir, copy, { recursive: true });
  const run = () => spawnSync(process.execPath, ["check.mjs", copy], { cwd: import.meta.dirname, encoding: "utf8" });
  const write = (name, value) => writeFileSync(join(copy, name), JSON.stringify(value));

  const same = run();
  assert.equal(same.status, 0, same.stderr);

  const flipped = cases();
  flipped.schema[0].valid = !flipped.schema[0].valid;
  write("cases.json", flipped);
  const different = run();
  assert.equal(different.status, 1);
  assert.match(different.stderr, new RegExp(`^schema ${flipped.schema[0].name}: 판정 true, 기대값 false`));

  write("cases.json", cases());
  write("slack-mention.output.json", { ...readJSON(join(dir, "slack-mention.output.json")), body_role: "email" });
  const broken = run();
  assert.equal(broken.status, 1);
  assert.match(broken.stderr, /^slack-mention\.output\.json: 판정 false, 기대값 true/);
});
