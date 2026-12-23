package agent

import (
	"bytes"
	"fmt"
	"os/exec"
)

// processes는 ps로 읽는다. macOS에는 /proc이 없다. 개발용이고 운영 워커는 Linux에서 돈다.
func processes() ([]process, error) {
	out, err := exec.Command("/bin/ps", "-axo", "pid=,ppid=,pgid=,rss=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	var all []process
	for line := range bytes.Lines(out) {
		var p process
		if _, err := fmt.Sscan(string(line), &p.pid, &p.ppid, &p.pgid, &p.rss); err != nil {
			return nil, fmt.Errorf("ps 출력 %q: %w", line, err)
		}
		p.rss <<= 10
		all = append(all, p)
	}
	return all, nil
}
