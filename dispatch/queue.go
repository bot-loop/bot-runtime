package dispatch

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/botdef"
)

// Queue는 켜진 봇의 작업을 보낼 task queue 이름이다.
func (x *Index) Queue(botID string) (string, error) {
	queue := x.queues[botID]
	if queue == "" {
		return "", fmt.Errorf("dispatch: 작업 큐가 있는 켜진 정의가 아님: %q", botID)
	}
	return queue, nil
}

// WorkerOptions는 queue 하나를 받는 워커의 설정이다. defs는 botdef.Lint를 통과한 정의 전부다.
// 정의에서 나오지 않는 이름은 거부한다. 그런 큐에는 작업이 오지 않아 워커가 오류 없이 놀게 된다.
//
// 시작한 실행은 끝까지 같은 buildID의 워커가 받는다.
func WorkerOptions(defs []*botdef.Definition, queue, buildID string) (worker.Options, error) {
	if buildID == "" {
		return worker.Options{}, errors.New("dispatch: 워커의 빌드 id가 비어 있음")
	}
	limits, err := botdef.QueueConcurrency(defs)
	if err != nil {
		return worker.Options{}, err
	}
	limit, ok := limits[queue]
	if !ok {
		return worker.Options{}, fmt.Errorf("dispatch: 모르는 작업 큐 %q. 정의에서 나온 큐: %s",
			queue, strings.Join(slices.Sorted(maps.Keys(limits)), ", "))
	}
	return worker.Options{
		MaxConcurrentActivityExecutionSize: limit,
		DeploymentOptions: worker.DeploymentOptions{
			UseVersioning:             true,
			Version:                   worker.WorkerDeploymentVersion{DeploymentName: queue, BuildID: buildID},
			DefaultVersioningBehavior: workflow.VersioningBehaviorPinned,
		},
	}, nil
}
