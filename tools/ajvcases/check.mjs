// node check.mjs <task/testdata 경로>. 기대값과 다른 사례가 있으면 종료 코드 1이다.
import { join } from "node:path";
import { judge, readJSON } from "./judge.mjs";

const dir = process.argv[2];
const { count, failures } = judge(readJSON(join(dir, "cases.json")), dir);
for (const failure of failures) console.error(failure);
console.log(`${count}건 가운데 ${failures.length}건이 기대값과 다름`);
if (failures.length > 0) process.exitCode = 1;
