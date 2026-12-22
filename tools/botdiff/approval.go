package main

import (
	"fmt"
	"strings"
)

// review는 GitHub PR 리뷰 API 응답에서 쓰는 필드다.
type review struct {
	User *struct { // 삭제된 계정이면 null
		Login string `json:"login"`
	} `json:"user"`
	State    string `json:"state"`
	CommitID string `json:"commit_id"`
}

// approvers는 마지막 판정이 sha에 대한 승인인 로그인(소문자)이다. 리뷰는 시간순으로 온다.
// 앞선 커밋의 승인을 세면 승인받은 뒤에 올린 상향이 통과한다.
func approvers(pages [][]review, sha string) map[string]bool {
	approved := map[string]bool{}
	for _, page := range pages {
		for _, r := range page {
			if r.User == nil {
				continue
			}
			login := strings.ToLower(r.User.Login)
			switch r.State {
			case "APPROVED":
				approved[login] = r.CommitID == sha
			case "CHANGES_REQUESTED", "DISMISSED":
				approved[login] = false
			}
		}
	}
	return approved
}

// missingApproval은 소유 팀 1명과 런타임 담당 1명의 승인이 모이지 않은 이유다. 모였으면 빈 문자열이다.
// 두 팀에 모두 속한 사람의 승인은 한 번만 센다.
func (t *teams) missingApproval(owner string, approved map[string]bool) string {
	var ownerCount, runtimeCount, people int
	for login, ok := range approved {
		if !ok {
			continue
		}
		isOwner, isRuntime := t.has(owner, login), t.has(t.Runtime, login)
		if isOwner {
			ownerCount++
		}
		if isRuntime {
			runtimeCount++
		}
		if isOwner || isRuntime {
			people++
		}
	}
	switch {
	case runtimeCount == 0:
		return fmt.Sprintf("마지막 커밋에 대한 런타임 담당(%s) 승인이 없음", t.Runtime)
	case ownerCount == 0:
		return fmt.Sprintf("마지막 커밋에 대한 소유 팀(%s) 승인이 없음", owner)
	case people < 2:
		return fmt.Sprintf("소유 팀(%s)과 런타임 담당(%s)의 승인이 서로 다른 두 사람이어야 함", owner, t.Runtime)
	}
	return ""
}
