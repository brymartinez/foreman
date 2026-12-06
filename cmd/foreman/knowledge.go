package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/cli"
	"github.com/brymartinez/foreman/internal/config"
	"github.com/brymartinez/foreman/internal/knowledge"
)

// runKnowledge runs `foreman knowledge export`, `ingest`, or a maintainer decision.
// None needs the stage files, the dashboard, a task, or an agent.
func runKnowledge(ctx context.Context, _ config.Config, st state, cmd cli.Command, stdout, stderr io.Writer) int {
	a := app.App{
		Knowledge: st.Knowledge,
		Workspace: st.Workspace,
		WorkspaceLog: func(format string, args ...any) {
			fmt.Fprintf(stderr, "foreman: "+format+"\n", args...)
		},
		Now: func() time.Time { return time.Now().Truncate(time.Second) },
	}
	failed := func(err error) int {
		fmt.Fprintf(stderr, "foreman: %v\n", err)
		return 1
	}
	switch cmd.Name {
	case cli.KnowledgeExport:
		data, err := a.ExportKnowledge(string(cmd.Repo))
		if err != nil {
			return failed(err)
		}
		if cmd.File == "" {
			_, err = stdout.Write(data)
		} else {
			err = os.WriteFile(cmd.File, data, 0o600)
		}
		if err != nil {
			return failed(err)
		}
		if cmd.File != "" {
			fmt.Fprintf(stdout, "Exported %s's knowledge to %s.\n", cmd.Repo, cmd.File)
		}
	case cli.KnowledgeIngest:
		data, err := os.ReadFile(cmd.File)
		if err != nil {
			return failed(err)
		}
		res, err := a.IngestKnowledge(ctx, app.IngestInput{Data: data, Repo: string(cmd.Repo), Rebind: cmd.Rebind, DryRun: cmd.DryRun})
		if err != nil {
			return failed(fmt.Errorf("%w; nothing was saved", err))
		}
		fmt.Fprintln(stdout, ingestSummary(res))
		if cmd.DryRun && res.Mode != app.IngestUnchanged {
			fmt.Fprintf(stdout, "\nDry run: nothing was saved. The resulting knowledge.md:\n\n%s", knowledge.Render(res.Learnings))
		}
	case cli.KnowledgeList:
		ls, err := st.Knowledge.Learnings(string(cmd.Repo))
		if err != nil {
			return failed(err)
		}
		writeLearnings(stdout, string(cmd.Repo), ls)
	case cli.KnowledgeDecide:
		act := knowledge.Action{Learning: cmd.Learning, Action: cmd.Decision, Text: cmd.Text, Reason: cmd.Reason}
		if err := a.DecideKnowledge(ctx, string(cmd.Repo), act); err != nil {
			return failed(err)
		}
		fmt.Fprintf(stdout, "Recorded: %s %s in %s.\n", cmd.Decision, cmd.Learning, cmd.Repo)
	}
	return 0
}

func ingestSummary(res app.IngestResult) string {
	from := ""
	if res.Source != res.Repo {
		from = fmt.Sprintf(" (exported from %s)", res.Source)
	}
	counts := fmt.Sprintf("%d events added; %d learnings (%d active)", res.Added, len(res.Learnings), knowledge.Count(res.Learnings, knowledge.Active))
	switch res.Mode {
	case app.IngestUnchanged:
		return fmt.Sprintf("%s already holds every event in the export%s; nothing changed.", res.Repo, from)
	case app.IngestRestored:
		return fmt.Sprintf("Restored %s%s: %s.", res.Repo, from, counts)
	}
	return fmt.Sprintf("Added the export%s to %s: %s.", from, res.Repo, counts)
}

// writeLearnings prints ls in rank order, one per line, with what a maintainer
// needs to decide about each: its id, status, score, and the tasks behind it.
func writeLearnings(w io.Writer, repo string, ls []knowledge.Learning) {
	if len(ls) == 0 {
		fmt.Fprintf(w, "%s has no learnings.\n", repo)
		return
	}
	for _, l := range ls {
		pin := ""
		if l.Pinned {
			pin = ", pinned"
		}
		fmt.Fprintf(w, "%s  %s%s, score %.2f, %d tasks, %s: %s\n", l.ID, l.Status, pin, l.Score, l.Tasks(), l.Kind, l.Text)
	}
}
