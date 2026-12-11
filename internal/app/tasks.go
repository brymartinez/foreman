package app

import (
	"context"
	"fmt"
	"sort"

	"github.com/brymartinez/foreman/internal/task"
)

// attention orders status output: what needs the user first, running work last.
var attention = map[task.State]int{
	task.HandedOff:     6,
	task.NeedsDecision: 0,
	task.ReadyForHuman: 1,
	task.Reviewed:      2,
	task.Failed:        3,
	task.Paused:        4,
	task.WaitingForCI:  4,
	// The stages a runner is in.
	task.AdversarialReviewing: 5,
	task.SelfReviewing:        5,
	task.OpeningPR:            5,
	task.Implementing:         5,
	task.Planning:             5,
}

// Status returns delegated work that is not finished, most urgent first.
func (a App) Status(ctx context.Context) ([]*task.Record, []error, error) {
	recs, err := a.Store.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	dead := a.deadRunners(recs)
	if err := a.clearExited(ctx, recs); err != nil {
		return nil, nil, err
	}
	_, checked, warnings, err := a.gate(ctx, recs)
	if err != nil {
		return nil, nil, err
	}
	if err := a.reap(ctx, recs, reapable(recs, dead, checked)); err != nil {
		return nil, nil, err
	}
	return activeTasks(recs), warnings, nil
}

// Tasks returns the same work as Status, from the task files alone. It skips the
// readiness gate, so it makes no GitHub call and the dashboard can re-read it every
// second.
func (a App) Tasks(ctx context.Context) ([]*task.Record, error) {
	recs, err := a.listReaped(ctx)
	if err != nil {
		return nil, err
	}
	return activeTasks(recs), nil
}

func activeTasks(recs []*task.Record) []*task.Record {
	var active []*task.Record
	for _, r := range recs {
		if _, ok := attention[r.State]; ok && r.Delegation != nil {
			active = append(active, r)
		}
	}
	sort.SliceStable(active, func(i, j int) bool { return attention[active[i].State] < attention[active[j].State] })
	return active
}

// listReaped lists tasks and reaps the ones it takes no GitHub call to judge: a task
// with a PR is left to a caller that has read it. It makes no call itself, so the
// dashboard can call it every second.
func (a App) listReaped(ctx context.Context) ([]*task.Record, error) {
	recs, err := a.Store.List(ctx)
	if err != nil {
		return nil, err
	}
	var local []deadRunner
	for _, dr := range a.deadRunners(recs) {
		if dr.pr == 0 {
			local = append(local, dr)
		}
	}
	return recs, a.reap(ctx, recs, local)
}

// deadRunner is a task in a list whose runner is gone: where it sits in the list, the
// pid that was gone, and the PR the task had. reap keeps the pid and the launch claim
// so it fails only the run deadRunners judged, not whatever the task holds by the time
// it writes. The PR is what reapable needs to tell a local judgement from one the gate
// has to make. launch is the dead launch claim, or zero for a dead runner.
type deadRunner struct {
	index  int
	pid    int
	pr     int
	launch task.Launch
}

// reapable drops the dead runners whose task the gate did not read this pass. A task
// with a PR is only safe to fail once the gate has seen that PR: a PR the developer
// closed ends the task instead of failing it, and a GitHub call that fails
// leaves foreman unable to tell the two apart. A failure notification cannot be taken
// back, so an unread task keeps its state and the next refresh judges it.
func reapable(recs []*task.Record, dead []deadRunner, checked map[task.Key]bool) []deadRunner {
	var out []deadRunner
	for _, dr := range dead {
		if dr.pr == 0 || checked[recs[dr.index].Key] {
			out = append(out, dr)
		}
	}
	return out
}

// deadRunners finds the tasks in recs that a runner should be driving but no longer
// is. A runner clears its pid when it records an outcome, so a set pid on a dead
// process means it crashed or was killed. A launch that claimed the task and never
// recorded a runner is dead too, once its launcher has exited and no live runner was
// spawned with its token. A live claim is never judged dead, whatever runner pid an
// earlier run left behind, and the tasks the gate restarts or moves itself are left to
// it.
//
// It is separate from reap because the two happen either side of the readiness gate.
// The gate reads each task's PR first, so a dead runner on a PR the developer closed
// ends the task instead of failing it, and a failure notification cannot be
// taken back once it is sent. Reading the pids first also keeps a runner the gate
// launches in the same pass out of the set.
func (a App) deadRunners(recs []*task.Record) []deadRunner {
	var dead []deadRunner
	for i, r := range recs {
		d := r.Delegation
		if !running(r.State) || d == nil || a.liveRunner(r) {
			continue
		}
		switch {
		case holdsClaim(r):
			// The launcher is judged first: once it is gone no runner can appear later,
			// so a runner that is not found now never will be.
			if l := *d.Launch; !gateOwns(r) && !processAlive(l.PID) && !a.Runners.Launched(l.Token) {
				dead = append(dead, deadRunner{index: i, pid: d.RunnerPID, pr: d.PR, launch: l})
			}
		case d.RunnerPID != 0:
			dead = append(dead, deadRunner{index: i, pid: d.RunnerPID, pr: d.PR})
		}
	}
	return dead
}

// holdsClaim reports a launch that has not recorded its runner.
func holdsClaim(r *task.Record) bool {
	d := r.Delegation
	return d != nil && d.Launch != nil && d.Launch.PID != 0
}

// gateOwns reports a task the readiness gate moves or restarts by itself.
func gateOwns(r *task.Record) bool { return gated(r) || rereview(r) || unclaimed(r) }

// reap marks the tasks deadRunners found as FAILED, unless they have moved on since. A
// runner that died during a merge conflict repair leaves a decision instead. A task a
// launch claimed since the judgement, or whose claim a runner took over, is left alone.
func (a App) reap(ctx context.Context, recs []*task.Record, dead []deadRunner) error {
	for _, dr := range dead {
		updated, err := a.update(ctx, recs[dr.index].Key, func(cur *task.Record) (*task.Record, error) {
			d := cur.Delegation
			if !running(cur.State) || d == nil || d.RunnerPID != dr.pid {
				return cur, nil
			}
			token := ""
			if holdsClaim(cur) {
				token = d.Launch.Token
			}
			// A launch since the judgement, or a runner that took the claim over, owns the task.
			if token != dr.launch.Token || token != "" && gateOwns(cur) {
				return cur, nil
			}
			summary := fmt.Sprintf("runner (pid %d) exited without recording an outcome; see %s", d.RunnerPID, d.RunnerLog)
			reason := task.FailureRunnerExit
			if token != "" {
				reason = task.FailureLaunchLost
				summary = fmt.Sprintf("the foreman process launching the runner (pid %d) exited before the runner started; see %s", dr.launch.PID, d.RunnerLog)
				d.Launch = nil
			}
			d.RunnerPID = 0
			if d.ConflictPending {
				failRepair(cur, summary, a.Now())
				return cur, nil
			}
			failTask(cur, reason, summary, a.Now())
			return cur, nil
		})
		if err != nil {
			return err
		}
		recs[dr.index] = updated
	}
	return nil
}

// clearExited clears the pid of a stopped task whose runner has exited. A runner saves
// its outcome before its deferred pid clear, so one that exits between the two leaves a
// FAILED task with a dead pid. reap only handles running states, and a set pid holds
// off the gate and the closed-issue check, so the task would never reach DONE.
func (a App) clearExited(ctx context.Context, recs []*task.Record) error {
	for i, r := range recs {
		d := r.Delegation
		if running(r.State) || d == nil || d.RunnerPID == 0 || a.Runners.Alive(d.RunnerPID) {
			continue
		}
		pid := d.RunnerPID
		updated, err := a.update(ctx, r.Key, func(cur *task.Record) (*task.Record, error) {
			if !running(cur.State) && cur.Delegation != nil && cur.Delegation.RunnerPID == pid {
				cur.Delegation.RunnerPID = 0
			}
			return cur, nil
		})
		if err != nil {
			return err
		}
		recs[i] = updated
	}
	return nil
}

// running states are the ones a runner drives: the stages, waiting for CI included,
// because a run that answers comments after its review keeps its runner there.
func running(s task.State) bool { return s.Active() }

// liveRunner reports a task whose runner process is still going. That runner owns the
// worktree and the task file until it exits, whatever state the task is in: a
// PR_CLOSED task keeps its pid until the stop succeeds, so it can have one too.
func (a App) liveRunner(r *task.Record) bool {
	d := r.Delegation
	return d != nil && d.RunnerPID > 0 && a.Runners.Alive(d.RunnerPID)
}

// Cancel stops a running task's runner, which stops its agent. The runner records
// the stop as FAILED with a cancelled outcome. The branch, worktree, and PR are
// kept, so start picks the task up again.
func (a App) Cancel(ctx context.Context, rec *task.Record) (*task.Record, error) {
	d := rec.Delegation
	if !running(rec.State) || d == nil || d.RunnerPID == 0 {
		return nil, fmt.Errorf("%s#%d is %s with no runner; nothing to cancel", rec.Repo, rec.Number, rec.State)
	}
	pid := d.RunnerPID
	stopped, err := a.Runners.Stop(rec.Key, pid)
	if err != nil {
		return nil, fmt.Errorf("stop runner %d: %w", pid, err)
	}
	if !stopped {
		return nil, fmt.Errorf("runner %d has not exited yet; the dashboard checks again on its next refresh", pid)
	}
	// A runner that exited without recording its stop still holds its pid.
	return a.update(context.WithoutCancel(ctx), rec.Key, existing(func(cur *task.Record) {
		if running(cur.State) && cur.Delegation.RunnerPID == pid {
			cur.State = task.Failed
			cur.LastOutcome = &task.Outcome{Status: Cancelled, Summary: fmt.Sprintf("run cancelled; runner %d exited without recording an outcome", pid), At: a.Now()}
			cur.Delegation.RunnerPID = 0
		}
	}))
}
