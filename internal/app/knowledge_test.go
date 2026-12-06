package app

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/knowledge"
)

const kRepo = "acme/widgets"

func knowledgeApp(t *testing.T) (App, knowledge.SQLStore) {
	t.Helper()
	store := newKnowledgeStore(t)
	return App{Knowledge: store, Now: func() time.Time { return t0 }}, store
}

func TestExportKnowledgeNeedsKnowledge(t *testing.T) {
	a, _ := knowledgeApp(t)
	if _, err := a.ExportKnowledge(kRepo); !errors.Is(err, knowledge.ErrNoKnowledge) {
		t.Fatalf("export error = %v", err)
	}
}

func TestIngestRestoresAndUnionsLogs(t *testing.T) {
	ctx := context.Background()
	src, sourceStore := knowledgeApp(t)
	dst, store := knowledgeApp(t)
	learn(t, sourceStore, kRepo, "1", "Wrap errors.")
	data, err := src.ExportKnowledge(kRepo)
	if err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		repo   string
		dryRun bool
		mode   IngestMode
		added  int
		saved  bool
		count  int
	}{
		{kRepo, true, IngestRestored, 1, false, 1},
		{kRepo, false, IngestRestored, 1, true, 1},
		{kRepo, false, IngestUnchanged, 0, false, 1},
		{"acme/other", false, IngestMerged, 1, true, 2},
	} {
		if step.repo != kRepo {
			learn(t, store, step.repo, "2", "Use tabs.")
		}
		res, err := dst.IngestKnowledge(ctx, IngestInput{Data: data, Repo: step.repo, Rebind: step.repo != kRepo, DryRun: step.dryRun})
		if err != nil || res.Mode != step.mode || res.Added != step.added || res.Saved != step.saved || len(res.Learnings) != step.count {
			t.Fatalf("ingest = %+v, %v", res, err)
		}
		events, err := store.Events(step.repo)
		want := step.count
		if step.dryRun {
			want = 0
		}
		if err != nil || len(events) != want {
			t.Fatalf("events = %+v, %v", events, err)
		}
	}
	original, _ := store.Events(kRepo)
	rebound, _ := store.Events("acme/other")
	if !reflect.DeepEqual(original[0], rebound[0]) && !reflect.DeepEqual(original[0], rebound[1]) {
		t.Fatalf("rebind changed the event: %+v", rebound)
	}
}

func TestIngestRejectsInvalidInputBeforeWriting(t *testing.T) {
	a, store := knowledgeApp(t)
	learn(t, store, kRepo, "1", "Wrap errors.")
	data, err := a.ExportKnowledge(kRepo)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []IngestInput{
		{Data: data, Repo: "acme/other"},
		{Data: data, Rebind: true},
		{Data: data, Repo: "../bad", Rebind: true},
		{Data: []byte(strings.Replace(string(data), "foreman-knowledge/2", "foreman-knowledge/9", 1))},
	} {
		if _, err := a.IngestKnowledge(context.Background(), in); err == nil {
			t.Fatalf("accepted invalid ingest for %q", in.Repo)
		}
	}
	repos, err := store.Repos()
	if err != nil || !reflect.DeepEqual(repos, []string{kRepo}) {
		t.Fatalf("repos = %v, %v", repos, err)
	}
}

func TestExportKnowledgeRespectsTheRepositoryLock(t *testing.T) {
	a, store := knowledgeApp(t)
	unlock, err := store.Lock(kRepo)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := a.ExportKnowledge(kRepo); !errors.Is(err, knowledge.ErrLocked) {
		t.Fatalf("export error = %v", err)
	}
}
