package obsidian

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/workspace"
)

func TestReadSourceLeavesAMissingKnowledgeDirectoryAbsent(t *testing.T) {
	b := newBackend(t)
	writeNote(t, b, "Draft", "A draft issue.")
	_, err := b.ReadSource(context.Background())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read error = %v, want missing directory", err)
	}
	if _, err := os.Stat(filepath.Join(b.root(), knowledgeDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("knowledge directory changed: %v", err)
	}
}

func TestReadSourceReadsNotesAndRejectsNonRegularFiles(t *testing.T) {
	b := newBackend(t)
	ctx := context.Background()
	ref, err := b.UpsertTask(ctx, workspace.TaskPublish{
		Record: rec("L-0A1B2C3D", "INBOX"),
		Create: workspace.TaskSeed{Name: "Issue", Description: "Description"},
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
	draft := writeNote(t, b, "Draft", "A draft issue.\n")
	source, err := b.ReadSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byRef := make(map[string]workspace.TaskEntry)
	for _, entry := range source.Tasks {
		byRef[entry.Ref] = entry
	}
	if e := byRef[ref]; e.Record == nil || e.Record.ID != "L-0A1B2C3D" || e.Description != "Description" {
		t.Fatalf("source task = %+v", e)
	}
	if e := byRef[draft]; e.ID != "" || e.Name != "Draft" || e.Description != "A draft issue." {
		t.Fatalf("source draft = %+v", e)
	}
	if len(source.Knowledge) != 1 || source.Knowledge[0].Repo != repository.Repo || len(source.Knowledge[0].Events) != 1 || source.Knowledge[0].Events[0].ID != repository.Append[0].ID {
		t.Fatalf("source knowledge = %+v", source.Knowledge)
	}
	link := filepath.Join(b.tasks(), "Link.md")
	if err := os.Symlink(draft, link); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadSource(ctx); err == nil || !strings.Contains(err.Error(), link) {
		t.Fatalf("source threw no useful error for %s: %v", link, err)
	}
}

func TestReadSourceRejectsSymlinkedKnowledgeOwner(t *testing.T) {
	b := newBackend(t)
	ctx := context.Background()
	if err := b.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	owner := filepath.Join(b.root(), knowledgeDir, "acme")
	if err := os.Symlink(t.TempDir(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadSource(ctx); err == nil || !strings.Contains(err.Error(), owner) {
		t.Fatalf("read error = %v, want path to the symlinked owner", err)
	}
}
