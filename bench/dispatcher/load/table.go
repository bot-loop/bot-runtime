package load

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

var variants = []struct{ key, title string }{
	{"go", "Go 기본 GC"}, {"go-memlimit", "Go GOMEMLIMIT"}, {"rust", "Rust"},
}

type row struct {
	phase, label string
	digits       int
	count        bool // 건수는 중앙값 대신 합을 적는다. 중앙값은 한 회차의 실패를 가린다
	value        func(Result) float64
}

func rows() []row {
	mb := func(r Result) float64 { return float64(r.RSSKB) / 1024 }
	rs := []row{
		{phase: "idle", label: "유휴 RSS (MB)", digits: 1, value: mb},
		{phase: "conc1000", label: "동시 작업 1,000 RSS (MB)", digits: 1, value: mb},
		{phase: "conc10000", label: "동시 작업 10,000 RSS (MB)", digits: 1, value: mb},
		{phase: "conc10000", label: "동시 작업 10,000 실제 최대 (건)", value: func(r Result) float64 { return float64(r.PeakInflight) }},
		{phase: "conc10000", label: "10,000건 접수·처리 CPU (ms)", value: func(r Result) float64 { return r.CPUMs }},
		{phase: "load", label: "초당 ack (건/s)", value: func(r Result) float64 { return r.AckPerS }},
		{phase: "load", label: "ack p50 (ms)", digits: 2, value: func(r Result) float64 { return r.P50Ms }},
		{phase: "load", label: "ack p99 (ms)", digits: 2, value: func(r Result) float64 { return r.P99Ms }},
		{phase: "load", label: "ack 최대 (ms)", digits: 1, value: func(r Result) float64 { return r.MaxMs }},
		{phase: "load", label: "부하 중 서버 CPU (코어)", digits: 2, value: func(r Result) float64 { return r.CPUCores }},
		{phase: "load", label: "부하 중 최대 RSS (MB)", digits: 1, value: mb},
		{phase: "load", label: "부하 끝 큐 대기 (건)", value: func(r Result) float64 { return float64(r.JobsQueued) }},
	}
	for _, p := range []struct{ phase, label string }{{"conc1000", "동시 작업 1,000"}, {"conc10000", "동시 작업 10,000"}, {"load", "부하"}} {
		rs = append(rs,
			row{phase: p.phase, label: p.label + " 실패 (건)", count: true, value: func(r Result) float64 { return float64(*r.Fails) }},
			row{phase: p.phase, label: p.label + " 거절 (건)", count: true, value: func(r Result) float64 { return float64(*r.Rejected) }})
	}
	return rs
}

// Table은 JSON Lines 결과를 Markdown 표로 만든다. 결과가 없는 칸은 비운다.
func Table(in io.Reader) (string, error) {
	type key struct{ variant, phase string }
	got := map[key]map[int]Result{}
	runs := map[string]map[int]bool{}
	memLimit := int64(0)
	dec := json.NewDecoder(in)
	for {
		var r Result
		if err := dec.Decode(&r); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return "", err
		}
		if r.Fails == nil || r.Rejected == nil {
			return "", fmt.Errorf("%s %d회 %s: fails 또는 rejected 없음", r.Impl, r.Run, r.Phase)
		}
		v := r.Impl
		if v == "go" && r.GoMemLimit > 0 {
			if memLimit != 0 && memLimit != r.GoMemLimit {
				return "", fmt.Errorf("GOMEMLIMIT 값이 섞임: %d, %d", memLimit, r.GoMemLimit)
			}
			memLimit, v = r.GoMemLimit, "go-memlimit"
		}
		if !slices.ContainsFunc(variants, func(x struct{ key, title string }) bool { return x.key == v }) {
			return "", fmt.Errorf("모르는 impl: %q", r.Impl)
		}
		k := key{v, r.Phase}
		if got[k] == nil {
			got[k] = map[int]Result{}
		}
		if _, dup := got[k][r.Run]; dup {
			return "", fmt.Errorf("%s %d회 %s: 결과가 두 번", v, r.Run, r.Phase)
		}
		got[k][r.Run] = r
		if runs[v] == nil {
			runs[v] = map[int]bool{}
		}
		runs[v][r.Run] = true
	}

	var b strings.Builder
	b.WriteString("| 항목 |")
	for _, v := range variants {
		b.WriteString(" " + v.title + " |")
	}
	b.WriteString("\n|---|---|---|---|\n")
	for _, row := range rows() {
		b.WriteString("| " + row.label + " |")
		for _, v := range variants {
			var vals []float64
			for _, run := range slices.Sorted(maps.Keys(runs[v.key])) {
				r, ok := got[key{v.key, row.phase}][run]
				if !ok {
					return "", fmt.Errorf("%s %d회: %s 단계 없음", v.key, run, row.phase)
				}
				vals = append(vals, row.value(r))
			}
			b.WriteString(cell(vals, row) + "|")
		}
		b.WriteString("\n")
	}
	if memLimit > 0 {
		fmt.Fprintf(&b, "\nGOMEMLIMIT = %d바이트\n", memLimit)
	}
	return b.String(), nil
}

func cell(vals []float64, r row) string {
	if len(vals) == 0 {
		return " "
	}
	format := func(v float64) string { return strconv.FormatFloat(v, 'f', r.digits, 64) }
	each := make([]string, len(vals))
	sum := 0.0
	for i, v := range vals {
		each[i] = format(v)
		sum += v
	}
	name, total := "합", sum
	if !r.count {
		s := slices.Sorted(slices.Values(vals))
		name, total = "중앙값", (s[(len(s)-1)/2]+s[len(s)/2])/2
	}
	return fmt.Sprintf(" %s (%s %s) ", strings.Join(each, " · "), name, format(total))
}
