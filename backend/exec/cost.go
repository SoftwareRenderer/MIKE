package exec

import (
	"sync"

	"mike/backend/types"

	"mike/pkg/logging"
)

// cost.go holds every place a task's USD total is decided or written. The rule the file keeps is that
// whoever holds the live total owns the write to tasks.session_cost: the loop's ledger while a run is
// alive, the row alone when it is not.

// priceCallCost adds one call's price to the run's ledger and to its row. It returns the price so the
// caller can skip the stats frame for a model that has no price.
func (te *TaskExecutor) priceCallCost(setup *taskExecSetup, lc *loopContext, serverURL, model string, usage *types.ChatUsage) float64 {
	cost := te.callCost(serverURL, model, usage)
	if cost <= 0 {
		return 0
	}
	lc.cost.addCost(cost)
	te.persistSessionCost(setup, lc)
	return cost
}

// PriceCall prices one call made for a task by something other than its own loop: a summarization, a
// checkpoint label, a generated title, a scheduler's pick of the next subtask. The price goes to the live
// run's ledger when one exists, and to the row when it does not. The provider served the prompt, so the
// call is priced even when it then failed or its answer was discarded.
func (te *TaskExecutor) PriceCall(taskID, serverURL, model string, usage *types.ChatUsage) {
	if taskID == "" {
		return
	}
	cost := te.callCost(serverURL, model, usage)
	if cost <= 0 {
		return
	}
	if ledger := te.liveCostLedger(taskID); ledger != nil {
		te.writeSessionCost(taskID, ledger.addCost(cost))
		return
	}
	task, err := te.store.GetTaskByID(taskID)
	if err != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("price call: read task: %v", err)
		return
	}
	te.writeSessionCost(taskID, task.SessionCost+cost)
}

// callCost asks the config what one call costs; EstimateCallCost() answers 0 for what has no price.
func (te *TaskExecutor) callCost(serverURL, model string, usage *types.ChatUsage) float64 {
	return te.configStore.EstimateCallCost(serverURL, model, usage)
}

// liveCostLedger returns the ledger of the run live for this task, or nil when no run holds one.
func (te *TaskExecutor) liveCostLedger(taskID string) *sessionCostLedger {
	te.taskMu.Lock()
	defer te.taskMu.Unlock()
	if state, ok := te.tasks[taskID]; ok {
		return state.costLedger
	}
	return nil
}

// writeSessionCost is the only write of the column. A lost write leaves the badge behind the frames, which
// is a display fault, not a lost run.
func (te *TaskExecutor) writeSessionCost(taskID string, total float64) {
	if err := te.store.UpdateTaskSessionCost(taskID, total); err != nil {
		logging.For(logging.Exec).With(logging.TaskID, taskID).Warnf("persist session cost: %v", err)
	}
}

// syncCost brings the task copy's price up to the ledger. A copy read before the run priced anything would
// otherwise drop the number the chat badge reads on its way back to the row. The ledger is nil until the
// loop exists.
func (s *taskExecSetup) syncCost() {
	if s.cost == nil {
		return
	}
	s.task.SessionCost = s.cost.totalCost()
}

// addAttemptUsage adds one LLM attempt's reported usage to the total the current call is priced from. A
// retry re-sends the whole prompt and an aborted stream still served tokens, so every attempt that
// reported is priced. lc.usage stays the finished attempt alone, which is what the rows and token stats
// show.
func (lc *loopContext) addAttemptUsage(u *types.ChatUsage) {
	if u == nil {
		return
	}
	if lc.attemptUsage == nil {
		lc.attemptUsage = &types.ChatUsage{}
	}
	lc.attemptUsage.PromptTokens += u.PromptTokens
	lc.attemptUsage.CompletionTokens += u.CompletionTokens
	lc.attemptUsage.PromptTokensDetails.CachedTokens += u.PromptTokensDetails.CachedTokens
}

// sessionCostLedger holds one task run's accumulated API price in USD. The loop and the executor's
// registry share one instance, so a call priced outside the loop lands on the number the loop writes.
type sessionCostLedger struct {
	mu    sync.Mutex
	total float64
}

// addCost adds one call's price and returns the new total.
func (l *sessionCostLedger) addCost(delta float64) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total += delta
	return l.total
}

func (l *sessionCostLedger) totalCost() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.total
}
