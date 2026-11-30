package workspace

import (
	"fmt"

	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/localissues"
)

// SourceSnapshot contains the records and visible fields read from an existing
// shared store. A task without a Foreman ID keeps its backend reference.
type SourceSnapshot struct {
	Tasks     []TaskEntry
	Knowledge []KnowledgeEntry
}

// NewSourceSnapshot rejects entries that cannot be identified or read completely.
func NewSourceSnapshot(tasks []TaskEntry, repositories []KnowledgeEntry) (SourceSnapshot, error) {
	ids := make(map[string]string, len(tasks))
	for _, entry := range tasks {
		if entry.ParseErr != nil {
			return SourceSnapshot{}, fmt.Errorf("source task %q: %w", entry.Ref, entry.ParseErr)
		}
		if entry.ID == "" && entry.Record == nil {
			input := localissues.Input{Title: entry.Name, SourceURL: entry.SourceURL, Repo: entry.Repository}
			if err := input.Validate(); err != nil {
				return SourceSnapshot{}, fmt.Errorf("source issue %q: %w", entry.Ref, err)
			}
			continue
		}
		if _, err := KeyOf(entry.ID); err != nil {
			return SourceSnapshot{}, fmt.Errorf("source task %q: %w", entry.Ref, err)
		}
		if prev, ok := ids[entry.ID]; ok {
			return SourceSnapshot{}, fmt.Errorf("source task %s appears in %q and %q", entry.ID, prev, entry.Ref)
		}
		if entry.Record == nil {
			return SourceSnapshot{}, fmt.Errorf("source task %s (%q) has no Foreman record; refresh the source and retry", entry.ID, entry.Ref)
		}
		if entry.Record.ID != entry.ID {
			return SourceSnapshot{}, fmt.Errorf("source task %s (%q) holds the record for %s", entry.ID, entry.Ref, entry.Record.ID)
		}
		ids[entry.ID] = entry.Ref
	}

	repos := make(map[string]string, len(repositories))
	for _, entry := range repositories {
		if entry.ParseErr != nil {
			return SourceSnapshot{}, fmt.Errorf("source knowledge %q: %w", entry.Ref, entry.ParseErr)
		}
		if !knowledge.ValidRepo(entry.Repo) || entry.Snapshot == nil {
			return SourceSnapshot{}, fmt.Errorf("source knowledge %q has no valid repository and snapshot", entry.Ref)
		}
		if entry.Snapshot.Repo != entry.Repo {
			return SourceSnapshot{}, fmt.Errorf("source knowledge for %s (%q) holds the snapshot for %s", entry.Repo, entry.Ref, entry.Snapshot.Repo)
		}
		if prev, ok := repos[entry.Repo]; ok {
			return SourceSnapshot{}, fmt.Errorf("source knowledge for %s appears in %q and %q", entry.Repo, prev, entry.Ref)
		}
		repos[entry.Repo] = entry.Ref
	}
	return SourceSnapshot{Tasks: tasks, Knowledge: repositories}, nil
}
