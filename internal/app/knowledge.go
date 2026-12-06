package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/brymartinez/foreman/internal/knowledge"
)

// ExportKnowledge writes repo's knowledge log as an export file. It returns
// knowledge.ErrLocked while an evaluation holds the lock.
func (a App) ExportKnowledge(repo string) ([]byte, error) {
	if a.Knowledge == nil {
		return nil, errors.New("knowledge is not configured")
	}
	// The lock keeps a learner's evaluation out of the middle of the export.
	unlock, err := a.Knowledge.Lock(repo)
	if err != nil {
		return nil, err
	}
	defer unlock()
	events, err := a.Knowledge.Events(repo)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("%s: %w", repo, knowledge.ErrNoKnowledge)
	}
	return knowledge.Format(knowledge.Log{Repo: repo, ExportedAt: a.Now().UTC(), Events: events})
}

// IngestInput is one ingest of an export file. Repo names the destination; empty
// uses the export's repository, and a different one needs Rebind.
type IngestInput struct {
	Data   []byte
	Repo   string
	Rebind bool
	DryRun bool
}

type IngestMode string

const (
	// IngestRestored stored the export into a repository with no knowledge.
	IngestRestored IngestMode = "restored"
	// IngestMerged added the export's events the repository lacked.
	IngestMerged IngestMode = "merged"
	// IngestUnchanged found nothing in the export the repository lacks.
	IngestUnchanged IngestMode = "unchanged"
)

type IngestResult struct {
	Source string
	Repo   string
	Mode   IngestMode
	// Added counts the export's events the repository lacked.
	Added int
	// Learnings are the repository's ranked learnings after the ingest, or as they
	// would be after a dry run.
	Learnings []knowledge.Learning
	Saved     bool
}

// IngestKnowledge adds an export's events to its repository's log. Logs merge by
// taking the union, so there is nothing to resolve and nobody to ask: an event the
// repository already holds is skipped, and ingesting the same file again changes
// nothing. Any error leaves the stored log as it was.
func (a App) IngestKnowledge(ctx context.Context, in IngestInput) (IngestResult, error) {
	if a.Knowledge == nil {
		return IngestResult{}, errors.New("knowledge is not configured")
	}
	x, err := knowledge.Parse(in.Data)
	if err != nil {
		return IngestResult{}, err
	}
	dest := x.Repo
	switch {
	case in.Rebind && in.Repo == "":
		return IngestResult{}, errors.New("rebind needs a destination repository")
	case in.Repo != "" && in.Repo != x.Repo && !in.Rebind:
		return IngestResult{}, fmt.Errorf("the export is for %s, not %s; rebind it to store it under %s", x.Repo, in.Repo, in.Repo)
	case in.Repo != "":
		dest = in.Repo
	}
	if !knowledge.ValidRepo(dest) {
		return IngestResult{}, fmt.Errorf("invalid repository %q", dest)
	}
	unlock, err := a.Knowledge.Lock(dest)
	if err != nil {
		return IngestResult{}, err
	}
	defer unlock()
	local, err := a.Knowledge.Events(dest)
	if err != nil {
		return IngestResult{}, err
	}
	have := map[string]bool{}
	for _, e := range local {
		have[e.ID] = true
	}
	res := IngestResult{Source: x.Repo, Repo: dest}
	for _, e := range x.Events {
		if !have[e.ID] {
			have[e.ID] = true
			res.Added++
		}
	}
	switch {
	case res.Added == 0:
		res.Mode = IngestUnchanged
	case len(local) == 0:
		res.Mode = IngestRestored
	default:
		res.Mode = IngestMerged
	}
	res.Learnings = knowledge.Fold(append(local, x.Events...), a.Now())
	if in.DryRun || res.Added == 0 {
		return res, nil
	}
	if _, err := a.Knowledge.Append(dest, x.Events...); err != nil {
		return res, err
	}
	res.Saved = true
	a.publishKnowledge(ctx, dest)
	return res, nil
}

// DecideKnowledge appends a maintainer's decision about one of repo's learnings
// and publishes the repository's knowledge. It waits for no evaluation: an
// evaluation running meanwhile folds the decision in when it next reads the log.
func (a App) DecideKnowledge(ctx context.Context, repo string, act knowledge.Action) error {
	if a.Knowledge == nil {
		return errors.New("knowledge is not configured")
	}
	if !knowledge.ValidRepo(repo) {
		return fmt.Errorf("invalid repository %q", repo)
	}
	if err := a.Knowledge.Decide(repo, act); err != nil {
		return err
	}
	a.publishKnowledge(ctx, repo)
	return nil
}
