package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RecordedFile은 녹화 응답 파일의 이름이다. 정의의 eval/ 아래에 둔다.
const RecordedFile = "recorded.json"

// Request는 모델에 묻는 한 번의 실행이다.
type Request struct {
	Settings  Settings
	Input     Input
	Attempt   int   // 1부터. 같은 입력의 반복 순번
	MaxTokens int64 // 입력과 출력을 합친 상한. 구현이 호출 전에 지켜야 한다
}

// Response는 도구 호출까지 끝난 마지막 답과 그동안 쓴 토큰이다.
type Response struct {
	Text         string `json:"text"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

// Model은 봇 설정으로 입력 하나에 답한다. 오류여도 토큰을 썼으면 Response에 적는다.
type Model interface {
	Answer(context.Context, Request) (Response, error)
}

type recordedResponse struct {
	Input   Input `json:"input"`
	Attempt int   `json:"attempt"`
	Response
}

// Recording은 한 설정으로 받은 응답이다.
type Recording struct {
	SettingsHash string             `json:"settings_hash"`
	Responses    []recordedResponse `json:"responses"`
}

// OpenRecording은 dir/eval/recorded.json을 읽는다. 다른 설정에서 받은 녹화는 지금 설정의 품질을 말해 주지 않으므로 거부한다.
func OpenRecording(dir string, s Settings) (*Recording, error) {
	file := filepath.Join(dir, Dir, RecordedFile)
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("녹화 응답을 읽을 수 없음: %w", err)
	}
	r := new(Recording)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(r); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	hash, err := s.Hash()
	if err != nil {
		return nil, err
	}
	if r.SettingsHash != hash {
		return nil, fmt.Errorf("녹화 응답의 설정 해시 %q가 지금 설정 %s와 다름. 다시 녹화해야 함", r.SettingsHash, hash)
	}
	return r, nil
}

// Answer는 녹화한 응답을 그대로 돌려준다.
func (r *Recording) Answer(_ context.Context, req Request) (Response, error) {
	for _, got := range r.Responses {
		if got.Input == req.Input && got.Attempt == req.Attempt {
			return got.Response, nil
		}
	}
	return Response{}, errors.New("녹화 응답이 없음")
}

// Recorder는 Model의 응답을 Recording에 모은다.
type Recorder struct {
	Model     Model
	Recording Recording
}

// Answer는 오류 없이 받은 응답만 남긴다.
func (r *Recorder) Answer(ctx context.Context, req Request) (Response, error) {
	resp, err := r.Model.Answer(ctx, req)
	if err == nil {
		r.Recording.Responses = append(r.Recording.Responses, recordedResponse{req.Input, req.Attempt, resp})
	}
	return resp, err
}

// Budget은 평가 실행 한 번에 쓰는 토큰 상한이다. 여러 정의가 함께 쓴다.
type Budget struct {
	MaxTokens  int64
	UsedTokens int64
	stopped    string // 더 부르지 않는 이유
}

// ask는 예산이 남았을 때만 모델을 부른다. perRun은 정의의 실행당 토큰 상한이다.
func (b *Budget) ask(ctx context.Context, m Model, req Request, perRun int64, timeout time.Duration) (Response, error) {
	if b.stopped == "" && b.UsedTokens >= b.MaxTokens {
		b.stopped = fmt.Sprintf("평가 예산 %d토큰을 다 씀", b.MaxTokens)
	}
	if b.stopped != "" {
		return Response{}, errors.New(b.stopped)
	}
	req.MaxTokens = min(perRun, b.MaxTokens-b.UsedTokens)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := m.Answer(ctx, req)
	used := resp.InputTokens + resp.OutputTokens
	b.UsedTokens += used
	switch {
	case b.UsedTokens > b.MaxTokens:
		b.stopped = fmt.Sprintf("평가 예산 %d토큰을 넘김", b.MaxTokens)
		return Response{}, errors.New(b.stopped)
	case err != nil:
		return Response{}, err
	case resp.InputTokens <= 0 || resp.OutputTokens <= 0:
		b.stopped = "모델이 토큰 사용량을 알려 주지 않아 예산을 셀 수 없음"
		return Response{}, errors.New(b.stopped)
	case used > perRun:
		return Response{}, fmt.Errorf("실행당 토큰 상한 %d을 넘김: %d", perRun, used)
	}
	return resp, nil
}
