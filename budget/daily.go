package budget

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.yaml.in/yaml/v4"

	"github.com/bot-loop/bot-runtime/botdef"
)

// Daily가 돌려주는 ApplicationError의 종류. 모두 다시 시도하지 않는다.
const (
	Exceeded     = "budget_exceeded"      // 상한을 넘음. Details의 첫 값이 Reason이다
	PriceMissing = "budget_price_missing" // 설정에 단가가 없는 모델
	InvalidCall  = "budget_invalid_call"  // 시작하지 않은 실행이나 쓸 수 없는 값
)

// Reason은 넘은 상한이다.
type Reason string

const (
	DailyRuns  Reason = "daily_runs"
	DailyCost  Reason = "daily_cost"
	UsageSpike Reason = "usage_spike" // 직전 기간의 하루 평균보다 설정한 배수만큼 많이 씀
	RunSteps   Reason = "run_steps"
	RunTokens  Reason = "run_tokens"
	RunCost    Reason = "run_cost"
)

const (
	settleTimeout = 10 * time.Second
	keepRuns      = 30             // 실행과 호출의 행을 두는 날 수
	maxTokens     = 1_000_000_000  // 한 종류의 토큰 수. 단가를 곱해도 int64를 넘지 않는다
	maxPrice      = 1000           // 100만 토큰당 USD
	nanoPerUSD    = 1_000_000_000. // cost_nano의 단위
)

type model struct{ provider, name string }

// price는 토큰 하나의 값이다. 단위는 1e-12 USD이고 100만 토큰당 USD에 100만을 곱한 수와 같다.
type price struct{ input, cacheRead, cacheWrite, output int64 }

// spike는 하루 사용량이 급증했다고 볼 조건이다.
type spike struct {
	Days       int     `yaml:"days"`
	Multiplier float64 `yaml:"multiplier"`
	MinTokens  int64   `yaml:"min_tokens"`
}

// Config는 모델 단가와, 정의에 적지 않는 예산 설정이다.
type Config struct {
	maxSteps int
	spike    spike
	prices   map[model]price
}

// ReadConfig는 예산 설정 파일을 읽는다. 형식은 docs/design/tasks/rt-budget.md에 있다.
func ReadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("budget: 설정: %w", err)
	}
	c, err := parseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("budget: %s: %w", path, err)
	}
	return c, nil
}

func parseConfig(data []byte) (*Config, error) {
	var file struct {
		MaxStepsPerRun int   `yaml:"max_steps_per_run"`
		Spike          spike `yaml:"spike"`
		Prices         []struct {
			Provider   string   `yaml:"provider"`
			Name       string   `yaml:"name"`
			Input      *float64 `yaml:"input"`
			CacheRead  *float64 `yaml:"cache_read"`
			CacheWrite *float64 `yaml:"cache_write"`
			Output     *float64 `yaml:"output"`
		} `yaml:"prices"`
	}
	if err := yaml.Load(data, &file, yaml.WithKnownFields()); err != nil {
		return nil, err
	}
	s := file.Spike
	switch {
	case file.MaxStepsPerRun < 1:
		return nil, errors.New("max_steps_per_run은 1 이상이어야 함")
	case s.Days < 1 || s.Days > 90:
		return nil, errors.New("spike.days는 1~90이어야 함")
	case !(s.Multiplier > 1 && s.Multiplier <= 1000): // NaN도 거부한다
		return nil, errors.New("spike.multiplier는 1보다 크고 1000 이하여야 함")
	case s.MinTokens < 1:
		return nil, errors.New("spike.min_tokens는 1 이상이어야 함")
	}
	c := &Config{maxSteps: file.MaxStepsPerRun, spike: s, prices: map[model]price{}}
	for _, p := range file.Prices {
		m := model{p.Provider, p.Name}
		if _, ok := c.prices[m]; ok || m.provider == "" || m.name == "" {
			return nil, fmt.Errorf("prices의 모델 %q %q가 비었거나 두 번 나옴", m.provider, m.name)
		}
		var units [4]int64
		for i, usd := range []*float64{p.Input, p.CacheRead, p.CacheWrite, p.Output} {
			if usd == nil || !(*usd >= 0 && *usd <= maxPrice) {
				return nil, fmt.Errorf("prices의 %s %s에 0~%d의 input, cache_read, cache_write, output이 모두 있어야 함", m.provider, m.name, maxPrice)
			}
			units[i] = int64(math.Ceil(math.Round(*usd*1e9) / 1e3))
		}
		c.prices[m] = price{units[0], units[1], units[2], units[3]}
	}
	return c, nil
}

// Usage는 모델이 알려 준 토큰 수다.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"` // 캐시에서 읽거나 캐시에 쓴 토큰은 뺀 수
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
}

func (u Usage) input() int64 { return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens }

// known은 믿을 수 없는 사용량이면 nil을 돌려준다. 응답에 사용량이 없으면 0으로 읽히므로 답을 받은 호출의 0은 모르는 값이다.
func (u *Usage) known(answered bool) *Usage {
	if u == nil || answered && (u.input() < 1 || u.OutputTokens < 1) ||
		min(u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens) < 0 ||
		max(u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens) > maxTokens {
		return nil
	}
	return u
}

func (p price) cost(u Usage) int64 {
	return nano(u.InputTokens*p.input + u.CacheReadTokens*p.cacheRead + u.CacheWriteTokens*p.cacheWrite + u.OutputTokens*p.output)
}

// bound는 호출 하나가 낼 수 있는 가장 큰 비용이다. 입력 크기를 모르는 호출은 output에 입력이 섞여 있다.
func (p price) bound(input, output int64) int64 {
	in := max(p.input, p.cacheRead, p.cacheWrite)
	return nano(input*in + output*max(in, p.output))
}

func nano(pico int64) int64 { return (pico + 999) / 1000 }

func usdToNano(usd float64) int64 { return int64(math.Round(usd * nanoPerUSD)) }

// Daily는 봇의 하루 실행 수와 비용, 실행 하나의 단계·토큰·비용을 센다. 워커 여럿이 DB의 budget_* 표를 함께 쓴다.
type Daily struct {
	pool   *pgxpool.Pool
	config *Config
	limits func(botID string) (botdef.Budget, error)
	now    func() time.Time
}

// OpenDaily는 연결 풀을 연다. limits는 확인할 때마다 불러서 바뀐 정의가 도는 실행의 다음 호출에도 적용된다.
// limits의 오류는 다시 시도하므로 없는 봇이면 재시도하지 않는 ApplicationError를 돌려준다.
func OpenDaily(ctx context.Context, connString string, config *Config, limits func(botID string) (botdef.Budget, error)) (*Daily, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("budget: 연결 설정: %w", err)
	}
	var migrated bool
	err = pool.QueryRow(ctx, "SELECT to_regclass('bot_block') IS NOT NULL").Scan(&migrated)
	if err == nil && !migrated {
		err = errors.New("마이그레이션이 적용되지 않음")
	}
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("budget: bot_block 확인: %w", err)
	}
	return &Daily{pool: pool, config: config, limits: limits, now: time.Now}, nil
}

// Close는 연결 풀을 닫는다.
func (d *Daily) Close() { d.pool.Close() }

// Start는 실행을 하루 실행 수에 넣는다. 모델을 부르지 않는 봇도 실행 전에 부른다.
// 하루 상한에 닿았으면 Exceeded, 차단된 봇이면 Blocked다. 같은 runID로 다시 부르면 이미 시작한 실행이라 세지 않는다.
func (d *Daily) Start(ctx context.Context, botID, runID string) error {
	limits, err := d.limitsOf(botID)
	if err != nil {
		return err
	}
	return d.check(ctx, "실행 시작", botID, func(tx pgx.Tx, day time.Time) (Reason, error) {
		today, err := lockDay(ctx, tx, botID, day)
		if err != nil {
			return "", err
		}
		// 잠근 뒤에 봐야 함께 시작한 같은 실행이 상한에 걸리지 않는다.
		var started bool
		err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM budget_run WHERE bot_id = $1 AND run_id = $2)", botID, runID).Scan(&started)
		if err != nil || started {
			return "", err
		}
		switch {
		case today.runs >= limits.MaxRunsPerDay:
			return DailyRuns, nil
		case limits.MaxCostPerDay > 0 && today.cost >= usdToNano(limits.MaxCostPerDay): // 0은 모델을 쓰지 않는 봇이다
			return DailyCost, d.pause(ctx, tx, botID, day, today.cost, 1, usdToNano(limits.MaxCostPerDay))
		}
		if spiked, err := d.spiked(ctx, tx, botID, day, today.tokens); err != nil || spiked {
			return UsageSpike, err
		}
		if err := checkBlocked(ctx, tx, botID, day); err != nil {
			return "", err
		}
		// 자정 전후에 두 워커가 같은 실행을 시작하면 서로 다른 날을 잠근다. 늦은 쪽은 세지 않는다.
		tag, err := tx.Exec(ctx, "INSERT INTO budget_run (bot_id, run_id, day) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", botID, runID, day)
		if err != nil || tag.RowsAffected() == 0 {
			return "", err
		}
		_, err = tx.Exec(ctx, "UPDATE budget_day SET runs = runs + 1 WHERE bot_id = $1 AND day = $2", botID, day)
		return "", err
	})
}

// Call은 모델에 보낼 요청 하나다.
type Call struct {
	Provider        string
	Model           string
	InputTokens     int64 // 입력 토큰 수의 상한. 미리 알 수 없으면 0
	MaxOutputTokens int64 // 받을 출력의 상한. InputTokens가 0이면 입력까지 합친 상한
}

// Call은 상한을 예약한 뒤 send를 부르고, 받은 사용량으로 정산한다. 상한을 넘을 호출이면 send를 부르지 않는다.
// send가 받는 maxOutput은 실행에 남은 토큰만큼 줄어 있을 수 있고 모델 요청의 출력 상한으로 써야 한다.
//
// send가 사용량을 모르면 nil을 돌려주고, 예약한 만큼 쓴 것으로 남는다. 요청이 처리되지 않은 것이 분명한 실패는
// 0으로 채운 Usage를 돌려준다. 활동 안에서 부른다.
func (d *Daily) Call(ctx context.Context, botID, runID string, c Call, send func(ctx context.Context, maxOutput int64) (*Usage, error)) error {
	callID := rand.Text()
	maxOutput, err := d.reserve(ctx, botID, runID, callID, c)
	if err != nil {
		return err
	}
	usage, err := send(ctx, maxOutput)
	usage = usage.known(err == nil)
	log := activity.GetLogger(ctx)
	if err == nil && usage == nil {
		log.Warn("모델이 사용량을 알려 주지 않아 예약한 만큼 쓴 것으로 셈", "bot", botID, "model", c.Model)
	}
	// 실행이 취소돼도 이미 쓴 토큰은 남긴다. 정산하지 못하면 예약이 그대로 남아 적게 세지 않는다.
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	if settleErr := d.settle(settleCtx, botID, runID, callID, usage); settleErr != nil {
		log.Error("정산하지 못해 예약한 만큼 쓴 것으로 셈", "bot", botID, "error", settleErr)
	}
	return err
}

// reserve는 호출의 가장 큰 비용을 예약하고 받을 수 있는 출력 토큰의 상한을 돌려준다.
// 정산하지 않은 callID로 같은 호출을 다시 예약하면 처음 값을 돌려준다. 전송마다 새 callID를 써야 한다.
func (d *Daily) reserve(ctx context.Context, botID, runID, callID string, c Call) (maxOutput int64, err error) {
	limits, err := d.limitsOf(botID)
	if err != nil {
		return 0, err
	}
	p, ok := d.config.prices[model{c.Provider, c.Model}]
	if !ok {
		return 0, refuse(PriceMissing, "단가가 없는 모델: %s %s", c.Provider, c.Model)
	}
	if c.InputTokens < 0 || c.InputTokens > maxTokens || c.MaxOutputTokens < 1 {
		return 0, refuse(InvalidCall, "입력 토큰 %d, 출력 상한 %d", c.InputTokens, c.MaxOutputTokens)
	}
	err = d.check(ctx, "호출 예약", botID, func(tx pgx.Tx, day time.Time) (Reason, error) {
		// 실행을 먼저 잠가야 같은 실행의 다른 호출이 커밋한 예약까지 더한다.
		tag, err := tx.Exec(ctx, "SELECT FROM budget_run WHERE bot_id = $1 AND run_id = $2 FOR UPDATE", botID, runID)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 0 {
			return "", refuse(InvalidCall, "시작하지 않은 실행: %s", runID)
		}
		var reserved int64
		var same bool
		err = tx.QueryRow(ctx, `
SELECT tokens, NOT settled AND provider = $4 AND model = $5
  FROM budget_call WHERE bot_id = $1 AND run_id = $2 AND call_id = $3`,
			botID, runID, callID, c.Provider, c.Model).Scan(&reserved, &same)
		if err == nil {
			if maxOutput = reserved - c.InputTokens; !same || maxOutput < 1 || maxOutput > c.MaxOutputTokens {
				return "", refuse(InvalidCall, "이미 쓴 call_id: %s", callID)
			}
			return "", nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}

		var steps int
		var tokens, spent int64
		err = tx.QueryRow(ctx, `
SELECT count(*), coalesce(sum(tokens), 0)::bigint, coalesce(sum(cost_nano), 0)::bigint
  FROM budget_call WHERE bot_id = $1 AND run_id = $2`, botID, runID).Scan(&steps, &tokens, &spent)
		if err != nil {
			return "", err
		}
		maxOutput = min(c.MaxOutputTokens, limits.MaxTokensPerRun-tokens-c.InputTokens)
		if steps >= cmp.Or(limits.MaxStepsPerRun, d.config.maxSteps) {
			return RunSteps, nil
		}
		if maxOutput < 1 {
			return RunTokens, nil
		}
		cost := p.bound(c.InputTokens, maxOutput)
		if spent+cost > usdToNano(cmp.Or(limits.MaxCostPerRun, limits.MaxCostPerDay)) {
			return RunCost, nil
		}
		today, err := lockDay(ctx, tx, botID, day)
		if err != nil {
			return "", err
		}
		if today.cost+cost > usdToNano(limits.MaxCostPerDay) {
			return DailyCost, d.pause(ctx, tx, botID, day, today.cost, cost, usdToNano(limits.MaxCostPerDay))
		}
		if spiked, err := d.spiked(ctx, tx, botID, day, today.tokens); err != nil || spiked {
			return UsageSpike, err
		}
		_, err = tx.Exec(ctx, `
INSERT INTO budget_call (bot_id, run_id, call_id, day, provider, model, tokens, cost_nano)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			botID, runID, callID, day, c.Provider, c.Model, c.InputTokens+maxOutput, cost)
		if err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx, "UPDATE budget_day SET cost_nano = cost_nano + $3 WHERE bot_id = $1 AND day = $2", botID, day, cost)
		return "", err
	})
	return maxOutput, err
}

// settle은 예약을 실제 사용량으로 바꾼다. usage가 nil이면 예약한 값이 사용량이 된다. 두 번 부르면 처음 값만 남는다.
func (d *Daily) settle(ctx context.Context, botID, runID, callID string, usage *Usage) error {
	err := pgx.BeginTxFunc(ctx, d.pool, readCommitted, func(tx pgx.Tx) error {
		var m model
		var day time.Time
		var reserved, tokens int64
		var settled bool
		err := tx.QueryRow(ctx, `
SELECT provider, model, day, tokens, cost_nano, settled
  FROM budget_call WHERE bot_id = $1 AND run_id = $2 AND call_id = $3 FOR UPDATE`,
			botID, runID, callID).Scan(&m.provider, &m.name, &day, &tokens, &reserved, &settled)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(InvalidCall, "예약하지 않은 호출: %s", callID)
		}
		if err != nil || settled {
			return err
		}
		cost := reserved
		if usage != nil {
			p, ok := d.config.prices[m]
			if !ok {
				return refuse(PriceMissing, "단가가 없는 모델: %s %s", m.provider, m.name)
			}
			tokens, cost = usage.input()+usage.OutputTokens, p.cost(*usage)
		}
		_, err = tx.Exec(ctx, `
UPDATE budget_call SET tokens = $4, cost_nano = $5, settled = true WHERE bot_id = $1 AND run_id = $2 AND call_id = $3`,
			botID, runID, callID, tokens, cost)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
UPDATE budget_day SET tokens = tokens + $3, cost_nano = cost_nano + $4 WHERE bot_id = $1 AND day = $2`,
			botID, day, tokens, cost-reserved)
		return err
	})
	return annotate("정산", err)
}

func (d *Daily) limitsOf(botID string) (botdef.Budget, error) {
	limits, err := d.limits(botID)
	return limits, annotate("봇 "+botID+"의 상한", err)
}

var readCommitted = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}

// check는 run이 이유를 돌려주면 담당 팀에 알릴 행을 남기고 Exceeded로 끝낸다. 그때 run은 상한을 세는 행을 바꾸지 않아야 한다.
func (d *Daily) check(ctx context.Context, what, botID string, run func(tx pgx.Tx, day time.Time) (Reason, error)) error {
	day := d.now().UTC()
	var reason Reason
	err := pgx.BeginTxFunc(ctx, d.pool, readCommitted, func(tx pgx.Tx) (err error) {
		if reason, err = run(tx, day); err != nil || reason == "" {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO budget_notice (bot_id, day, reason) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", botID, day, reason)
		return err
	})
	if err != nil {
		return annotate(what, err)
	}
	if reason != "" {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("budget: 봇 %s의 상한을 넘음: %s", botID, reason), Exceeded, nil, reason)
	}
	return nil
}

// annotate는 ApplicationError를 감싸지 않는다. Temporal은 가장 바깥 오류의 타입만 보므로 감싸면 다시 시도한다.
func annotate(what string, err error) error {
	var app *temporal.ApplicationError
	if err == nil || errors.As(err, &app) {
		return err
	}
	return fmt.Errorf("budget: %s: %w", what, err)
}

func refuse(typ, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), typ, nil)
}

type dayUsage struct {
	runs         int
	tokens, cost int64
}

// lockDay는 봇의 하루 행을 트랜잭션이 끝날 때까지 잠근다. 행이 없으면 만든다.
func lockDay(ctx context.Context, tx pgx.Tx, botID string, day time.Time) (u dayUsage, err error) {
	err = tx.QueryRow(ctx, `
INSERT INTO budget_day (bot_id, day) VALUES ($1, $2)
ON CONFLICT (bot_id, day) DO UPDATE SET bot_id = EXCLUDED.bot_id
RETURNING runs, tokens, cost_nano`, botID, day).Scan(&u.runs, &u.tokens, &u.cost)
	return u, err
}

// spiked는 오늘 쓴 토큰을 직전 기간에 봇을 쓴 날의 하루 평균과 비교한다. 비교할 날이 없으면 거짓이다.
func (d *Daily) spiked(ctx context.Context, tx pgx.Tx, botID string, day time.Time, tokens int64) (bool, error) {
	s := d.config.spike
	if tokens < s.MinTokens {
		return false, nil
	}
	var average float64
	err := tx.QueryRow(ctx, `
SELECT coalesce(avg(tokens), 0)::float8
  FROM budget_day WHERE bot_id = $1 AND day < $2 AND day >= $2::date - $3::integer AND tokens > 0`,
		botID, day, s.Days).Scan(&average)
	return average > 0 && float64(tokens) >= s.Multiplier*average, err
}

// Notice는 봇이 그날 처음 넘은 상한이다.
type Notice struct {
	BotID  string
	Day    time.Time // UTC 날짜
	Reason Reason
}

// SendNotices는 아직 보내지 않은 초과를 send로 하나씩 보낸다. 여러 프로세스가 함께 불러도 하나는 한 번만 보낸다.
// send가 실패한 것은 다음 호출에서 다시 보낸다. 보낸 뒤 적기 전에 프로세스가 죽으면 한 번 더 보낸다.
func (d *Daily) SendNotices(ctx context.Context, send func(context.Context, Notice) error) error {
	rows, err := d.pool.Query(ctx, "SELECT bot_id, day, reason FROM budget_notice WHERE sent_at IS NULL ORDER BY created_at")
	if err != nil {
		return fmt.Errorf("budget: 알릴 초과: %w", err)
	}
	notices, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Notice])
	if err != nil {
		return fmt.Errorf("budget: 알릴 초과: %w", err)
	}
	var errs []error
	for _, n := range notices {
		err := pgx.BeginTxFunc(ctx, d.pool, readCommitted, func(tx pgx.Tx) error {
			var unsent bool
			err := tx.QueryRow(ctx, `
SELECT true FROM budget_notice WHERE bot_id = $1 AND day = $2 AND reason = $3 AND sent_at IS NULL FOR UPDATE SKIP LOCKED`,
				n.BotID, n.Day, n.Reason).Scan(&unsent)
			if errors.Is(err, pgx.ErrNoRows) { // 다른 프로세스가 보냈거나 보내는 중이다
				return nil
			}
			if err != nil {
				return err
			}
			if err := send(ctx, n); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "UPDATE budget_notice SET sent_at = now() WHERE bot_id = $1 AND day = $2 AND reason = $3", n.BotID, n.Day, n.Reason)
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("budget: 봇 %s의 %s 알림: %w", n.BotID, n.Reason, err))
		}
	}
	return errors.Join(errs...)
}

// Clean은 30일이 지난 실행과 그 호출을 지운다. 하루 사용량은 남긴다.
func (d *Daily) Clean(ctx context.Context) error {
	if _, err := d.pool.Exec(ctx, "DELETE FROM budget_run WHERE day < $1", d.now().UTC().AddDate(0, 0, -keepRuns)); err != nil {
		return fmt.Errorf("budget: 지난 실행 정리: %w", err)
	}
	return nil
}
