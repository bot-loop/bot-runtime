package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const keyring = `{"write":"a","keys":{"a":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}}`

// setSettings는 필수 환경 변수를 모두 채운다.
func setSettings(t *testing.T, issuer string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(path, []byte(keyring), 0o600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"TEMPORAL_CODEC_KEYRING_FILE": path,
		"CODEC_LISTEN_ADDRESS":        "127.0.0.1:0",
		"CODEC_NAMESPACE":             "bot-runtime",
		"CODEC_WEB_ORIGIN":            "https://temporal.example.com",
		"OIDC_ISSUER_URL":             issuer,
		"CODEC_OIDC_AUDIENCE":         audience,
		"CODEC_OIDC_GROUPS":           " bot-operators, admins ",
	} {
		t.Setenv(key, value)
	}
}

func TestRun_MissingSettings(t *testing.T) {
	keys := []string{
		"TEMPORAL_CODEC_KEYRING_FILE", "CODEC_LISTEN_ADDRESS", "CODEC_NAMESPACE",
		"OIDC_ISSUER_URL", "CODEC_OIDC_AUDIENCE", "CODEC_OIDC_GROUPS",
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			setSettings(t, "http://127.0.0.1:1")
			t.Setenv(key, " ")
			var stderr bytes.Buffer
			if code := run(&stderr); code != 2 {
				t.Errorf("종료 코드 %d, 기대값 2", code)
			}
			for _, k := range keys {
				if got := strings.Contains(stderr.String(), k); got != (k == key) {
					t.Errorf("%s가 출력에 있음 %v: %s", k, got, stderr.String())
				}
			}
		})
	}
	t.Run("모두 빔", func(t *testing.T) {
		var stderr bytes.Buffer
		for _, key := range keys {
			t.Setenv(key, "")
		}
		if code := run(&stderr); code != 2 {
			t.Errorf("종료 코드 %d, 기대값 2", code)
		}
		for _, key := range keys {
			if !strings.Contains(stderr.String(), key) {
				t.Errorf("%s가 출력에 없음: %s", key, stderr.String())
			}
		}
	})
}

func TestRun_StartFailures(t *testing.T) {
	i := newIssuer(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ key, value, want string }{
		"키 파일 없음":      {"TEMPORAL_CODEC_KEYRING_FILE", bad + ".none", "키 파일을 읽지 못함"},
		"잘못된 키 파일":     {"TEMPORAL_CODEC_KEYRING_FILE", bad, "키 파일 오류"},
		"발급자 연결 안 됨":   {"OIDC_ISSUER_URL", "http://127.0.0.1:1", "토큰 발급자 조회"},
		"쓰고 있는 주소":     {"CODEC_LISTEN_ADDRESS", busy.Addr().String(), "listen"},
		"https가 아닌 출처": {"CODEC_WEB_ORIGIN", "*", "WebOrigin"},
	} {
		t.Run(name, func(t *testing.T) {
			setSettings(t, i.url)
			t.Setenv(c.key, c.value)
			var stderr bytes.Buffer
			if code := run(&stderr); code != 1 || !strings.Contains(stderr.String(), c.want) {
				t.Errorf("종료 코드 %d, 출력 %s", code, stderr.String())
			}
		})
	}
}

// start는 서버를 띄우고 주소와 종료 코드를 받을 채널을 돌려준다.
func start(t *testing.T) (address string, code <-chan int) {
	t.Helper()
	r, w := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- run(w)
		_ = w.Close()
	}()
	lines := bufio.NewScanner(r)
	if !lines.Scan() {
		t.Fatalf("출력 없이 끝남: %v", lines.Err())
	}
	var line struct{ Address string }
	if err := json.Unmarshal(lines.Bytes(), &line); err != nil || line.Address == "" {
		t.Fatalf("주소가 없는 첫 줄 %s: %v", lines.Text(), err)
	}
	go func() {
		for lines.Scan() {
		}
	}()
	return line.Address, done
}

func TestRun_StopsOnSignal(t *testing.T) {
	i := newIssuer(t)
	setSettings(t, i.url)
	address, code := start(t)

	res, err := http.Get("http://" + address + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || res.StatusCode != 200 || len(body) != 0 {
		t.Errorf("/healthz: 상태 %d, 본문 %q, 오류 %v", res.StatusCode, body, err)
	}
	for token, want := range map[string]int{i.token(t, nil): 200, "": 401} {
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+address+"/encode", strings.NewReader(`{"payloads":[{"data":"AA=="}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Namespace", "bot-runtime")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("/encode: 상태 %d, 기대값 %d", res.StatusCode, want)
		}
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-code:
		if got != 0 {
			t.Errorf("종료 코드 %d, 기대값 0", got)
		}
	case <-time.After(shutdownTimeout):
		t.Fatal("종료 신호 뒤 끝나지 않음")
	}
}
