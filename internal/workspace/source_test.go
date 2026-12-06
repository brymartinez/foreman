package workspace

import (
	"errors"
	"strings"
	"testing"
)

func TestSourceSnapshotRejectsIncompleteOrAmbiguousEntries(t *testing.T) {
	task := TaskEntry{ID: "L-0A1B2C3D", Ref: "note A", Record: &Record{ID: "L-0A1B2C3D"}}
	for _, tt := range []struct {
		name  string
		tasks []TaskEntry
		repos []KnowledgeEntry
		want  string
	}{
		{name: "unreadable task", tasks: []TaskEntry{{Ref: "note A", ParseErr: errors.New("invalid scope")}}, want: "invalid scope"},
		{name: "unfinished task", tasks: []TaskEntry{{ID: task.ID, Ref: task.Ref}}, want: "refresh the source and retry"},
		{name: "duplicate task", tasks: []TaskEntry{task, {ID: task.ID, Ref: "note B", Record: task.Record}}, want: "appears in"},
		{name: "foreign payload", tasks: []TaskEntry{{ID: task.ID, Ref: task.Ref, Record: &Record{ID: "L-0A1B2C3E"}}}, want: "holds the record for"},
		{name: "duplicate repository", repos: []KnowledgeEntry{{Repo: "o/r", Ref: "repo A"}, {Repo: "o/r", Ref: "repo B"}}, want: "appears in"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewSourceSnapshot(tt.tasks, tt.repos); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("source error = %v, want %q", err, tt.want)
			}
		})
	}
}
