package notion

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/workspace"
)

func disallowSourceWrites(method, path string) (int, string) {
	if method == "GET" || method == "POST" && strings.HasPrefix(path, "/v1/data_sources/") && strings.HasSuffix(path, "/query") {
		return 0, ""
	}
	return 403, ""
}

func TestReadSourceLeavesMissingDatabasesAndFieldsAlone(t *testing.T) {
	b, f, _ := newBackend(t)
	ctx := context.Background()
	f.Fail = disallowSourceWrites
	if _, err := b.ReadSource(ctx); err == nil || !strings.Contains(err.Error(), "source database Tasks is missing") {
		t.Fatalf("read error = %v, want missing Tasks database", err)
	}
	if got := f.count("POST", "/v1/databases"); got != 0 {
		t.Fatalf("source read tried to create %d databases", got)
	}

	f.Fail = nil
	if err := b.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.sources[b.tasks.source].props, "Queue")
	f.mu.Unlock()
	f.Fail = disallowSourceWrites
	if _, err := b.ReadSource(ctx); err == nil || !strings.Contains(err.Error(), "is missing Foreman fields") {
		t.Fatalf("read error = %v, want incomplete schema", err)
	}
	if got := f.count("PATCH", "/v1/data_sources"); got != 0 {
		t.Fatalf("source read tried to repair %d data sources", got)
	}

	f.mu.Lock()
	f.sources[b.tasks.source].props["Queue"] = "rich_text"
	f.mu.Unlock()
	if _, err := b.ReadSource(ctx); err == nil || !strings.Contains(err.Error(), `field "Queue" has unexpected type`) {
		t.Fatalf("read error = %v, want wrong field type", err)
	}
}

func TestReadSourceReadsFreshBodiesWithoutWrites(t *testing.T) {
	b, f, _ := newBackend(t)
	ctx := context.Background()
	ref, err := b.UpsertTask(ctx, workspace.TaskPublish{
		Record: rec("L-0A1B2C3D", "INBOX", ""),
		Create: workspace.TaskSeed{Name: "Issue"},
	})
	if err != nil {
		t.Fatal(err)
	}
	repository := workspace.KnowledgePublish{
		Repo:   "o/r",
		Append: []knowledge.Event{knowledge.NewOutcome("1", knowledge.Clean, time.Unix(1, 0))},
	}
	if err := b.AppendKnowledge(ctx, repository); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ListTasks(ctx); err != nil {
		t.Fatal(err)
	}
	// The fake leaves the page edit timestamp unchanged for a block append.
	if _, err := b.C.appendBlocks(ctx, ref, paragraphs("A new description")); err != nil {
		t.Fatal(err)
	}
	f.Fail = disallowSourceWrites
	source, err := b.ReadSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(source.Tasks) != 1 || source.Tasks[0].Record == nil || source.Tasks[0].Description != "A new description" {
		t.Fatalf("source tasks = %+v", source.Tasks)
	}
	if len(source.Knowledge) != 1 || source.Knowledge[0].Repo != repository.Repo || len(source.Knowledge[0].Events) != 1 || source.Knowledge[0].Events[0].ID != repository.Append[0].ID {
		t.Fatalf("source knowledge = %+v", source.Knowledge)
	}
}
