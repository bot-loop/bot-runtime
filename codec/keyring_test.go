package codec

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testKey는 키 id마다 늘 같은 테스트 키를 만든다.
func testKey(id string) []byte {
	key := sha256.Sum256([]byte("test key " + id))
	return key[:]
}

func base64Key(id string) string { return base64.StdEncoding.EncodeToString(testKey(id)) }

func writeFile(t testing.TB, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// load는 write로 쓰고 write와 others로 읽는 코덱을 키 파일에서 만든다.
func load(t testing.TB, write string, others ...string) *Codec {
	t.Helper()
	keys := map[string]string{write: base64Key(write)}
	for _, id := range others {
		keys[id] = base64Key(id)
	}
	b, err := json.Marshal(map[string]any{"write": write, "keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	c, err := Load(writeFile(t, string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// badKeyrings는 키 파일의 거부 조건마다 하나씩이다. 모두 a의 키나 그 일부를 담고 있다.
func badKeyrings() map[string]struct{ text, reason string } {
	a, b := base64Key("a"), base64Key("b")
	return map[string]struct{ text, reason string }{
		"빈 파일":            {"", "JSON"},
		"JSON 문법 오류":      {`{"write":"a","keys":{"a":"` + a + `"`, "JSON"},
		"따옴표 없는 키":        {`{"write":"a","keys":{"a":` + a + `}}`, "JSON"},
		"뒤에 남은 값":         {`{"write":"a","keys":{"a":"` + a + `"}} "` + a + `"`, "JSON"},
		"모르는 필드":          {`{"write":"a","keys":{"a":"` + a + `"},"` + a + `":1}`, "모르는 필드"},
		"필드 이름의 대소문자":     {`{"Write":"a","keys":{"a":"` + a + `"}}`, "모르는 필드"},
		"중복 필드":           {`{"write":"a","write":"a","keys":{"a":"` + a + `"}}`, "중복 키"},
		"중복 키 id":         {`{"write":"a","keys":{"a":"` + a + `","a":"` + b + `"}}`, "중복 키"},
		"문자열이 아닌 값":       {`{"write":"a","keys":{"a":["` + a + `"]}}`, "형식"},
		"keys 없음":         {`{"write":"a"}`, "keys가 비어 있음"},
		"빈 keys":          {`{"write":"a","keys":{}}`, "keys가 비어 있음"},
		"null":            {`null`, "keys가 비어 있음"},
		"write 없음":        {`{"keys":{"a":"` + a + `"}}`, "write가 keys에 없음"},
		"write가 keys에 없음": {`{"write":"` + a + `","keys":{"a":"` + a + `"}}`, "write가 keys에 없음"},
		"빈 키 id":          {`{"write":"a","keys":{"a":"` + a + `","":"` + b + `"}}`, "키 id"},
		"키 id의 대문자":       {`{"write":"A","keys":{"A":"` + a + `"}}`, "키 id"},
		"키 id의 줄바꿈":       {`{"write":"a\n","keys":{"a\n":"` + a + `"}}`, "키 id"},
		"긴 키 id":          {`{"write":"a","keys":{"a":"` + a + `","` + strings.Repeat("b", 65) + `":"` + b + `"}}`, "키 id"},
		"id와 값을 바꿈":       {`{"write":"a","keys":{"` + a + `":"a"}}`, "키 id"},
		"빈 키":             {`{"write":"a","keys":{"a":""}}`, "32바이트"},
		"31바이트":           {`{"write":"a","keys":{"a":"` + base64.StdEncoding.EncodeToString(testKey("a")[:31]) + `"}}`, "32바이트"},
		"16바이트":           {`{"write":"a","keys":{"a":"` + base64.StdEncoding.EncodeToString(testKey("a")[:16]) + `"}}`, "32바이트"},
		"base64가 아님":      {`{"write":"a","keys":{"a":"!` + a[1:] + `"}}`, "32바이트"},
		"base64 안의 줄바꿈":   {`{"write":"a","keys":{"a":"` + a + `\n"}}`, "32바이트"},
		"= 없는 base64":     {`{"write":"a","keys":{"a":"` + strings.TrimRight(a, "=") + `"}}`, "32바이트"},
		"쓰지 않는 키의 형식":     {`{"write":"a","keys":{"a":"` + a + `","b":"` + b[:20] + `"}}`, "32바이트"},
		"두 id의 같은 키":      {`{"write":"a","keys":{"a":"` + a + `","b":"` + a + `"}}`, "키가 같음"},
	}
}

func TestLoad_Rejects(t *testing.T) {
	for name, c := range badKeyrings() {
		t.Run(name, func(t *testing.T) {
			got, err := Load(writeFile(t, c.text))
			keyring, ok := errors.AsType[*KeyringError](err)
			if !ok || got != nil || !strings.Contains(keyring.Reason, c.reason) {
				t.Errorf("코덱 %v, 오류 %v. 기대값은 %q가 든 *KeyringError", got, err, c.reason)
			}
		})
	}
	t.Run("빈 경로", func(t *testing.T) {
		got, err := Load("")
		if _, ok := errors.AsType[*KeyringError](err); !ok || got != nil {
			t.Errorf("코덱 %v, 오류 %v", got, err)
		}
	})
	t.Run("없는 파일", func(t *testing.T) {
		if got, err := Load(filepath.Join(t.TempDir(), "none")); !errors.Is(err, fs.ErrNotExist) || got != nil {
			t.Errorf("코덱 %v, 오류 %v", got, err)
		}
	})
}

func TestLoad_ErrorsHideKeys(t *testing.T) {
	for name, c := range badKeyrings() {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeFile(t, c.text))
			if err == nil {
				t.Fatal("오류가 없음")
			}
			for _, id := range []string{"a", "b"} {
				// 앞부분만 새는 경우도 잡는다.
				if text := err.Error(); strings.Contains(text, base64Key(id)[1:9]) || strings.Contains(text, string(testKey(id)[:4])) {
					t.Errorf("오류 문구에 키가 있음: %s", text)
				}
			}
		})
	}
}

func TestLoad_AcceptsLongestKeyID(t *testing.T) {
	id := "0" + strings.Repeat("a._-", 15) + "abc"
	if c := load(t, id); len(id) != 64 || c.write != id {
		t.Errorf("길이 %d, 쓰는 키 %q", len(id), c.write)
	}
}
