// task/testdata/cases.json에서 approval을 뺀 사례를 Ajv로 판정해 기대값과 비교한다.
// Go의 판정은 task/task_test.go가 같은 파일로 확인한다.
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { isDeepStrictEqual } from "node:util";
import { Ajv2020 } from "ajv/dist/2020.js";

export const readJSON = (path) => JSON.parse(readFileSync(path, "utf8"));

// 스키마는 if·then 안에서 type을 생략한다. strictTypes는 이를 로그로만 알리므로 끈다.
const ajv = new Ajv2020({ strictTypes: false });
const [taskV1, outputV1] = ["task", "output"].map((name) =>
  ajv.compile(readJSON(new URL(`../../schema/${name}.v1.json`, import.meta.url))),
);
const accepts = (file, doc) => (file.endsWith(".task.json") ? taskV1 : outputV1)(doc);

// RFC 6902의 add와 remove. 경로는 객체 필드만 가리킨다.
function apply(doc, patch) {
  const copy = structuredClone(doc);
  for (const { op, path, value } of patch) {
    const tokens = path.split("/").slice(1);
    const last = tokens.pop();
    const parent = tokens.reduce((at, token) => at[token], copy);
    if (op === "add") {
      parent[last] = value;
    } else {
      assert.equal(op, "remove", "모르는 연산");
      assert.ok(Object.hasOwn(parent, last), `지울 필드 ${path}가 없음`);
      delete parent[last];
    }
  }
  return copy;
}

const pointers = (doc, prefix = "") =>
  Object.entries(doc).flatMap(([key, value]) => {
    const path = `${prefix}/${key}`;
    const nested = value !== null && typeof value === "object" && !Array.isArray(value);
    return nested ? [path, ...pointers(value, path)] : [path];
  });

// 처음 어긋난 필드의 이름. 맞으면 빈 문자열이다.
function mismatch(task, output) {
  for (const [field, want] of [
    ["task_id", task.task_id],
    ["bot_id", task.bot_id],
    ["bot_version", task.bot_version],
    ["target", task.reply_to],
  ]) {
    if (!isDeepStrictEqual(output[field], want)) return field;
  }
  return task.input && !output.body_origins.includes(task.input.body_origin) ? "body_origins" : "";
}

// 판정이 기대값과 다른 사례를 failures로 돌려준다. 읽을 수 없는 목록은 예외다.
export function judge(cases, dir) {
  const { required, schema, match } = cases;
  assert.deepEqual(Object.keys(cases).sort(), ["approval", "match", "required", "schema"], "모르는 목록");
  assert.ok(schema.length > 0 && match.length > 0, "빈 목록");
  const files = readdirSync(dir).filter((name) => /\.(task|output)\.json$/.test(name));
  assert.deepEqual(Object.keys(required).sort(), files.sort(), "required의 파일과 골든 파일이 다름");
  const golden = Object.fromEntries(files.map((file) => [file, readJSON(join(dir, file))]));

  let count = 0;
  const failures = [];
  const compare = (name, got, want) => {
    count++;
    if (got !== want) failures.push(`${name}: 판정 ${JSON.stringify(got)}, 기대값 ${JSON.stringify(want)}`);
  };

  for (const [file, doc] of Object.entries(golden)) {
    compare(file, accepts(file, doc), true);
    const paths = pointers(doc);
    for (const path of required[file]) assert.ok(paths.includes(path), `${file}: 필드 ${path}가 없음`);
    // 목록에 없는 필드는 빼도 통과해야 한다.
    for (const path of paths) {
      compare(`required ${file}${path}`, accepts(file, apply(doc, [{ op: "remove", path }])), !required[file].includes(path));
    }
  }
  for (const { name, base, patch, valid } of schema) {
    compare(`schema ${name}`, accepts(base, apply(golden[base], patch)), valid);
  }
  for (const c of match) {
    const output = apply(golden[c.output], c.patch);
    compare(`match ${c.name}의 스키마`, accepts(c.output, output), true);
    compare(`match ${c.name}`, mismatch(golden[c.task], output), c.mismatch);
  }
  return { count, failures };
}
