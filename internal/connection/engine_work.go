package connection

import (
	"context"
	"reflect"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type engineResult struct {
	reply v1.TaskReply
	err   error
}

// One run owns at most one task or endpoint backup, even across reconnects.
// Only a session that received this exact dispatch may forward a task result.
type engineWork struct {
	dispatch v1.TaskDispatch
	result   chan engineResult
}

func nodeTask(operation string) bool {
	return operation == "node.inspect" || operation == "traffic.calibrate"
}

func startEngineWork(ctx context.Context, d v1.TaskDispatch, execute func(context.Context, v1.TaskDispatch) (v1.TaskReply, error)) *engineWork {
	work := &engineWork{dispatch: d, result: make(chan engineResult, 1)}
	go func() {
		reply, err := execute(ctx, d)
		work.result <- engineResult{reply, err}
	}()
	return work
}

func (w *engineWork) matches(d v1.TaskDispatch) bool {
	original := w.dispatch
	original.Attempt, d.Attempt = nil, nil
	return reflect.DeepEqual(original, d)
}
