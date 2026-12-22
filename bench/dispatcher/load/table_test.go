package load

import (
	"encoding/json"
	"strings"
	"testing"
)

func jsonl(t *testing.T, results ...Result) string {
	t.Helper()
	var b strings.Builder
	for _, r := range results {
		if err := json.NewEncoder(&b).Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

func oneRun(impl string, run int, memLimit, loadFails, loadRejected int64) []Result {
	var out []Result
	for _, p := range []string{"idle", "conc1000", "conc10000", "load"} {
		var f, r int64
		if p == "load" {
			f, r = loadFails, loadRejected
		}
		out = append(out, Result{Impl: impl, Run: run, Phase: p, GoMemLimit: memLimit, Fails: &f, Rejected: &r, RSSKB: int64(run) * 1024})
	}
	return out
}

func TestTableShowsEveryFailAndReject(t *testing.T) {
	in := append(oneRun("go", 1, 0, 0, 0), oneRun("go", 2, 0, 3, 5)...)
	in = append(in, oneRun("go", 3, 0, 0, 0)...)
	in = append(in, oneRun("go", 1, 4096, 0, 0)...)
	got, err := Table(strings.NewReader(jsonl(t, in...)))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| 부하 실패 (건) | 0 · 3 · 0 (합 3) | 0 (합 0) | |",
		"| 부하 거절 (건) | 0 · 5 · 0 (합 5) | 0 (합 0) | |",
		"| 유휴 RSS (MB) | 1.0 · 2.0 · 3.0 (중앙값 2.0) | 1.0 (중앙값 1.0) | |",
		"GOMEMLIMIT = 4096바이트",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("없음: %s\n%s", want, got)
		}
	}
}

func TestTableRejectsBadInput(t *testing.T) {
	run := oneRun("rust", 1, 0, 0, 0)
	if _, err := Table(strings.NewReader(jsonl(t, run...))); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]string{
		// 나머지가 온전한 결과에서 키 하나만 뺀다.
		"fails 없음":         strings.Replace(jsonl(t, run...), `"fails":0,`, "", 1),
		"rejected 없음":      strings.Replace(jsonl(t, run...), `"rejected":0,`, "", 1),
		"단계 빠짐":            jsonl(t, run[:3]...),
		"같은 결과 두 번":        jsonl(t, append(run, run[0])...),
		"모르는 impl":         jsonl(t, oneRun("zig", 1, 0, 0, 0)...),
		"GOMEMLIMIT 값이 섞임": jsonl(t, append(oneRun("go", 1, 1, 0, 0), oneRun("go", 2, 2, 0, 0)...)...),
		"깨진 줄":             `{`,
	} {
		if _, err := Table(strings.NewReader(in)); err == nil {
			t.Errorf("%s: 오류 없음", name)
		}
	}
}

func TestEmptyInputLeavesCellsEmpty(t *testing.T) {
	got, err := Table(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"| 유휴 RSS (MB) | | | |", "| 부하 실패 (건) | | | |", "| 부하 거절 (건) | | | |"} {
		if !strings.Contains(got, want) {
			t.Errorf("없음: %s\n%s", want, got)
		}
	}
}
