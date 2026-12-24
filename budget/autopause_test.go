package budget

import (
	"testing"
	"time"
)

func TestPause_Spent(t *testing.T) {
	for name, c := range map[string]struct {
		cost, open, next, limit int64
		want                    bool
	}{
		"상한과 같음": {900, 0, 100, 1000, false},
		"하나 넘음":  {901, 0, 100, 1000, true},
		"정산을 기다리는 예약 때문에 넘음":     {901, 1, 100, 1000, false},
		"예약을 빼도 넘음":              {1000, 99, 100, 1000, true},
		"새 실행, 상한까지 씀":           {1000, 0, 1, 1000, true},
		"새 실행, 상한까지 찬 것은 예약 때문임": {1000, 1, 1, 1000, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := spent(c.cost, c.open, c.next, c.limit); got != c.want {
				t.Errorf("멈춤 %v, 기대값 %v", got, c.want)
			}
		})
	}
}

func TestPause_UntilNextUTCDay(t *testing.T) {
	seoul := time.FixedZone("KST", 9*60*60)
	for at, want := range map[time.Time]time.Time{
		time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC): time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC):     time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 11, 8, 59, 0, 0, seoul):       time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC),
	} {
		if got := nextDay(at); !got.Equal(want) {
			t.Errorf("%v에 멈추면 %v까지, 기대값 %v", at, got, want)
		}
	}
}
