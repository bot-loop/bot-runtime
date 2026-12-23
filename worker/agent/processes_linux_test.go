package agent

import (
	"os"
	"testing"
)

// comm에 공백과 괄호가 있으면 앞에서부터 센 열이 밀린다.
func TestParseStat(t *testing.T) {
	const line = "42 (a) S 9 (b) S 7 42 42 0 -1 4194304 1 0 0 0 1 1 0 0 20 0 1 0 100 5000 3 18446744073709551615\n"
	got, err := parseStat(42, []byte(line))
	if want := (process{pid: 42, ppid: 7, pgid: 42, rss: 3 * int64(os.Getpagesize())}); err != nil || got != want {
		t.Errorf("%+v, %v, 기대값 %+v", got, err, want)
	}
	if _, err := parseStat(42, []byte("42 (a) S 7")); err == nil {
		t.Error("짧은 줄을 받음")
	}
}
