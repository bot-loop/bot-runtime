package budget

import (
	"maps"
	"strings"
	"testing"
)

const configFile = "testdata/budget.yaml"

func TestReadConfig(t *testing.T) {
	c, err := ReadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	if c.maxSteps != 50 || c.spike != (spike{7, 5, 200000}) {
		t.Errorf("설정 %+v", c)
	}
	want := map[model]price{{"example-provider", "example-model"}: {1_000_000, 100_000, 2_000_000, 5_000_000}}
	if !maps.Equal(c.prices, want) {
		t.Errorf("단가 %v, 기대값 %v", c.prices, want)
	}
	if _, err := ReadConfig("testdata/none.yaml"); err == nil {
		t.Error("없는 파일을 읽음")
	}
}

func TestParseConfig_Rejects(t *testing.T) {
	const (
		head  = "max_steps_per_run: 50\nspike: {days: 7, multiplier: 5, min_tokens: 1}\n"
		model = "  - {provider: p, name: m, input: 0.3, cache_read: 0, cache_write: 0.375, output: 1000}\n"
		valid = head + "prices:\n" + model
	)
	c, err := parseConfig([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.prices[struct{ provider, name string }{"p", "m"}], (price{300_000, 0, 375_000, 1_000_000_000}); got != want {
		t.Errorf("단가 %v, 기대값 %v", got, want)
	}
	for name, edit := range map[string][2]string{
		"모르는 필드":      {head, head + "skip: true\n"},
		"단계 수 없음":     {"max_steps_per_run: 50\n", ""},
		"급증 조건 없음":    {"spike: {days: 7, multiplier: 5, min_tokens: 1}\n", ""},
		"급증 기간 91일":   {"days: 7", "days: 91"},
		"급증 배수 1":     {"multiplier: 5", "multiplier: 1"},
		"급증 배수 NaN":   {"multiplier: 5", "multiplier: .nan"},
		"급증 배수 무한":    {"multiplier: 5", "multiplier: .inf"},
		"급증 최소 토큰 없음": {", min_tokens: 1", ""},
		"단가 하나 없음":    {"cache_write: 0.375, ", ""},
		"음수 단가":       {"input: 0.3", "input: -0.3"},
		"단가 NaN":      {"input: 0.3", "input: .nan"},
		"너무 큰 단가":     {"output: 1000", "output: 1000.01"},
		"모델 이름 없음":    {"name: m, ", ""},
		"제공자 없음":      {"provider: p, ", ""},
		"같은 모델 두 번":   {model, model + model},
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Replace(valid, edit[0], edit[1], 1)
			if text == valid {
				t.Fatal("바뀐 것이 없음")
			}
			if _, err := parseConfig([]byte(text)); err == nil {
				t.Errorf("통과함:\n%s", text)
			}
		})
	}
}

func TestPrice(t *testing.T) {
	p := price{input: 1_000_000, cacheRead: 100_000, cacheWrite: 2_000_000, output: 5_000_000}
	if got := p.cost(Usage{InputTokens: 1, CacheReadTokens: 10, CacheWriteTokens: 100, OutputTokens: 1000}); got != 1_000+1_000+200_000+5_000_000 {
		t.Errorf("비용 %d", got)
	}
	if got := (price{input: 1}).cost(Usage{InputTokens: 1}); got != 1 {
		t.Errorf("1e-9 USD보다 작은 비용 %d, 올려서 1이어야 함", got)
	}
	most := Usage{maxTokens, maxTokens, maxTokens, maxTokens}
	top := int64(maxPrice * 1_000_000)
	if got := (price{top, top, top, top}).cost(most); got != 4*maxTokens*top/1000 {
		t.Errorf("가장 큰 비용 %d", got)
	}
	// 예약은 입력이 모두 캐시 쓰기여도, 출력 상한에 입력이 섞여 있어도 실제 비용보다 작지 않다.
	if got := p.bound(100, 10); got != 100*2_000+10*5_000 {
		t.Errorf("예약 %d", got)
	}
	if got := (price{cacheWrite: 3_000, output: 1_000}).bound(0, 10); got != 30 {
		t.Errorf("입력이 섞인 예약 %d", got)
	}
}

func TestUsageKnown(t *testing.T) {
	for name, c := range map[string]struct {
		usage            *Usage
		answered, failed bool // 답을 받은 호출과 실패한 호출에서 믿는지
	}{
		"없음":       {nil, false, false},
		"모두 0":     {&Usage{}, false, true},
		"출력 0":     {&Usage{InputTokens: 1}, false, true},
		"입력 0":     {&Usage{OutputTokens: 1}, false, true},
		"캐시 입력만":   {&Usage{CacheReadTokens: 1, OutputTokens: 1}, true, true},
		"음수":       {&Usage{InputTokens: 5, CacheReadTokens: -1, OutputTokens: 1}, false, false},
		"너무 큰 수":   {&Usage{InputTokens: maxTokens + 1, OutputTokens: 1}, false, false},
		"가장 큰 수까지": {&Usage{InputTokens: maxTokens, OutputTokens: 1}, true, true},
	} {
		if got := c.usage.known(true) != nil; got != c.answered {
			t.Errorf("%s: 답을 받은 호출에서 %v, 기대값 %v", name, got, c.answered)
		}
		if got := c.usage.known(false) != nil; got != c.failed {
			t.Errorf("%s: 실패한 호출에서 %v, 기대값 %v", name, got, c.failed)
		}
	}
}
