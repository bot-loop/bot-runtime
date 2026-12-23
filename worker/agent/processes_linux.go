package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// processes는 /proc/<pid>/stat을 읽는다. 샌드박스의 PID 네임스페이스 안 프로세스도 워커의 /proc에 보인다.
func processes() ([]process, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	names, err := dir.Readdirnames(-1)
	if err := errors.Join(err, dir.Close()); err != nil {
		return nil, err
	}
	var all []process
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + name + "/stat")
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // 읽는 사이에 끝남
		}
		if err != nil {
			return nil, err
		}
		p, err := parseStat(pid, data)
		if err != nil {
			return nil, err
		}
		all = append(all, p)
	}
	return all, nil
}

// parseStat은 proc_pid_stat(5)의 4번 ppid, 5번 pgrp, 24번 rss(페이지)를 읽는다.
// 2번 comm에는 공백과 괄호가 들어갈 수 있어 마지막 괄호 뒤부터 나눈다.
func parseStat(pid int, data []byte) (process, error) {
	fields := bytes.Fields(data[bytes.LastIndexByte(data, ')')+1:])
	if len(fields) < 22 {
		return process{}, fmt.Errorf("/proc/%d/stat 형식이 다름", pid)
	}
	ppid, err1 := strconv.Atoi(string(fields[1]))
	pgid, err2 := strconv.Atoi(string(fields[2]))
	pages, err3 := strconv.ParseInt(string(fields[21]), 10, 64)
	if err := errors.Join(err1, err2, err3); err != nil {
		return process{}, fmt.Errorf("/proc/%d/stat: %w", pid, err)
	}
	return process{pid: pid, ppid: ppid, pgid: pgid, rss: pages * int64(os.Getpagesize())}, nil
}
