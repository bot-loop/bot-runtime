package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// GitHubURL은 GitHub API의 주소다. netout.New에 넘긴다.
const GitHubURL = "https://api.github.com"

// GitHub은 댓글 쓰기 토큰으로 댓글과 리뷰를 올린다.
type GitHub struct {
	token  Token
	client *http.Client
	url    string
}

// NewGitHub의 client는 netout.New가 만든 것이다.
func NewGitHub(token Token, client *http.Client) *GitHub {
	return &GitHub{token, withoutRedirects(client), GitHubURL}
}

var repositoryRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9._-]+$`)

func (g *GitHub) call(ctx context.Context, method, repository, path string, in, out any) error {
	// 이름이 ..이면 다른 API를 부르게 된다.
	if !repositoryRE.MatchString(repository) || strings.HasSuffix(repository, "/.") || strings.HasSuffix(repository, "/..") {
		return &sendError{err: errors.New("publish: 저장소 이름의 형식이 틀림")}
	}
	_, err := call(ctx, g.client, g.token, method, g.url+"/repos/"+repository+path, in, out)
	return err
}

// comment는 이슈나 PR에 댓글을 달고 그 id를 돌려준다.
func (g *GitHub) comment(ctx context.Context, repository string, number int64, body string) (string, error) {
	var created struct {
		ID int64 `json:"id"`
	}
	err := g.call(ctx, http.MethodPost, repository, fmt.Sprintf("/issues/%d/comments", number), map[string]string{"body": body}, &created)
	return createdID(created.ID, err)
}

// readError는 GET처럼 아무것도 바꾸지 않는 요청의 오류다. 결과를 모르는 실패도 다시 시도할 수 있다.
func readError(err error) error {
	if errors.Is(err, errUnknown) {
		return fmt.Errorf("publish: GitHub에서 읽지 못함: %v", err) //nolint:errorlint // errUnknown으로 분류되지 않게 끊는다
	}
	return err
}

func createdID(id int64, err error) (string, error) {
	if err == nil && id <= 0 {
		err = fmt.Errorf("%w: GitHub 응답에 id가 없음", errUnknown)
	}
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(id, 10), nil
}

// review는 리뷰 생성 API의 본문이다. Comments의 형식은 승인 문서에 묶인 첨부와 같다.
type review struct {
	CommitID string          `json:"commit_id"`
	Event    string          `json:"event"`
	Body     string          `json:"body"`
	Comments []reviewComment `json:"comments,omitempty"`
}

type reviewComment struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitzero"`
	StartSide string `json:"start_side,omitempty"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	Body      string `json:"body"`
}

// postReview는 요약과 줄 지적을 리뷰 하나로 올리고 그 id를 돌려준다.
func (g *GitHub) postReview(ctx context.Context, repository string, number int64, r review) (string, error) {
	var created struct {
		ID int64 `json:"id"`
	}
	err := g.call(ctx, http.MethodPost, repository, fmt.Sprintf("/pulls/%d/reviews", number), r, &created)
	return createdID(created.ID, err)
}

var errReadback = errors.New("publish: 올린 리뷰를 다시 읽은 결과가 보낸 것과 다름")

// unconfirmedError는 리뷰 id가 올라간 뒤의 실패다. 게시의 거부와 섞이면 사람이 다시 승인해 두 번 올라간다.
type unconfirmedError struct {
	id  string
	err error
}

func (e *unconfirmedError) Error() string {
	return fmt.Sprintf("publish: 올린 리뷰 %s: 확인하지 못함: %v", e.id, e.err)
}
func (e *unconfirmedError) Unwrap() error { return e.err }

// unconfirmed는 올린 리뷰를 읽지 못한 오류다. 방금 올린 리뷰의 404는 잠시 뒤 풀릴 수 있어 다시 읽는다.
func unconfirmed(id string, err error) error {
	if sent, ok := errors.AsType[*sendError](err); ok && sent.status == http.StatusNotFound {
		sent.retry = true
	}
	return &unconfirmedError{id, readError(err)}
}

// readback은 올린 리뷰를 다시 읽어 커밋, 요약, 줄 지적 수가 보낸 것과 같은지 본다.
// 오류는 errReadback이거나 *unconfirmedError다.
func (g *GitHub) readback(ctx context.Context, repository string, number int64, id string, want review) error {
	var got struct {
		State    string `json:"state"`
		CommitID string `json:"commit_id"`
		Body     string `json:"body"`
	}
	at := fmt.Sprintf("/pulls/%d/reviews/%s", number, id)
	if err := g.call(ctx, http.MethodGet, repository, at, nil, &got); err != nil {
		return unconfirmed(id, err)
	}
	var comments []struct{}
	if err := g.call(ctx, http.MethodGet, repository, at+"/comments?per_page=100", nil, &comments); err != nil {
		return unconfirmed(id, err)
	}
	same := strings.TrimSpace(strings.ReplaceAll(got.Body, "\r\n", "\n")) == strings.TrimSpace(want.Body)
	if got.State != "COMMENTED" || got.CommitID != want.CommitID || !same || len(comments) != len(want.Comments) {
		return fmt.Errorf("%w: 리뷰 %s, 줄 지적 %d개 중 %d개", errReadback, id, len(want.Comments), len(comments))
	}
	return nil
}

// repositoryName은 저장소 node id의 소유자/이름이다.
func (g *GitHub) repositoryName(ctx context.Context, nodeID string) (string, error) {
	var answer struct {
		Data struct {
			Node struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"node"`
		} `json:"data"`
	}
	_, err := call(ctx, g.client, g.token, http.MethodPost, g.url+"/graphql", map[string]any{
		"query":     "query($id: ID!) { node(id: $id) { ... on Repository { nameWithOwner } } }",
		"variables": map[string]string{"id": nodeID},
	}, &answer)
	return answer.Data.Node.NameWithOwner, readError(err)
}
