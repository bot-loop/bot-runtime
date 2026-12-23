package task

import (
	"errors"
	"slices"
	"strings"
)

// CallFrom은 다른 봇의 실행 parent가 부른 작업으로 바꾼다. t는 FromEvent나 FromSchedule로 만든 값이다.
// 요청자는 parent의 값으로 바꾼다. parent에 없으면 t의 이벤트에 사용자가 있어도 비운다.
func (t Task) CallFrom(parent Task) (Task, error) {
	if len(t.CalledBy) > 0 {
		return Task{}, taskV1.invalid(errors.New("called_by가 이미 있음"))
	}
	t.Trigger, t.OnBehalfOf, t.CalledBy = TriggerBot, parent.OnBehalfOf, parent.ActChain()
	if err := taskV1.checkValue(t); err != nil {
		return Task{}, err
	}
	return t, nil
}

// ActChain은 요청한 사람부터 이 봇까지의 사슬이다. 요청자가 없으면 봇만 있다.
func (t Task) ActChain() []string {
	callers := t.CalledBy
	if len(callers) == 0 && t.OnBehalfOf != "" {
		callers = []string{t.OnBehalfOf}
	}
	return slices.Concat(callers, []string{"bot:" + t.BotID})
}

// ActorChain은 bot-record의 bot.actor_chain 값이다. ActChain을 쉼표로 잇는다.
func (t Task) ActorChain() string { return strings.Join(t.ActChain(), ",") }
