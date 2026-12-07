package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/knowledge"
	"github.com/brymartinez/foreman/internal/task"
)

type lessonWorkspace struct {
	fakeWorkspace
	fail error
}

func (s *lessonWorkspace) PublishKnowledge(ctx context.Context, repo string) error {
	s.fakeWorkspace.PublishKnowledge(ctx, repo)
	return s.fail
}

func TestMergeLessonRetriesExactEventAfterManualHandoff(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	rec := f.store.recs[key]
	rec.State = task.HandedOff
	rec.Delegation.HandoffPath = "/tmp/handoff.md"
	rec.Delegation.LocalHead = "commit1"
	rec.Delegation.RunnerPID = 0
	rec.Delegation.Launch = nil
	merged := fixturePR()
	merged.State, merged.CreatedAt, merged.MergedAt = "merged", now.Add(time.Second), now.Add(time.Minute)
	merged.Body = "Closes #825"
	f.gh.prs[merged.Key.Number] = merged
	f.gh.prComments = map[int][]PRComment{merged.Key.Number: {{Author: "dev", Body: "The scope stayed focused."}}}
	log := newKnowledgeStore(t)
	remote := &lessonWorkspace{fail: errors.New("notion timed out")}
	f.app.Knowledge, f.app.Workspace = log, remote

	refresh := func() []error {
		t.Helper()
		_, warnings, err := f.app.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return warnings
	}
	if warnings := refresh(); len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "notion timed out") {
		t.Fatalf("first refresh warnings: %v", warnings)
	}
	got := f.store.recs[key]
	if got.State != task.Done || got.Delegation.PR != merged.Key.Number || got.MergeLesson == nil ||
		!got.MergeLesson.ManualHandoff || got.MergeLesson.Recorded {
		t.Fatalf("merge outbox: state=%s PR=%d lesson=%+v", got.State, got.Delegation.PR, got.MergeLesson)
	}
	events, err := log.Events(string(key.Repo))
	if err != nil || len(events) != 1 || events[0].Type != knowledge.MergedLesson ||
		events[0].Merge.Feedback != "The scope stayed focused." || !events[0].At.Equal(merged.MergedAt) {
		t.Fatalf("merge events: %+v, %v", events, err)
	}
	first := events[0]
	f.gh.prComments = nil
	remote.fail = nil
	for i := 0; i < 2; i++ {
		if warnings := refresh(); len(warnings) != 0 {
			t.Fatalf("retry warnings: %v", warnings)
		}
	}
	events, err = log.Events(string(key.Repo))
	if err != nil || len(events) != 1 || first.ID != events[0].ID || *first.Merge != *events[0].Merge ||
		len(remote.knowledge) != 2 || !f.store.recs[key].MergeLesson.Recorded {
		t.Fatalf("merge retry: events=%+v pushes=%v err=%v", events, remote.knowledge, err)
	}
}

func TestManualSuccessorPRCanReplaceClosedAssociation(t *testing.T) {
	f := newFixture()
	key := confirmedReviewTask(t, &f, 3)
	rec := f.store.recs[key]
	rec.State = task.PRClosed
	rec.Delegation.HandoffPath = "/tmp/handoff.md"
	rec.Delegation.PR = 912
	old := fixturePR()
	old.State = "closed"
	f.gh.prs[912] = old
	next := fixturePR()
	next.Key.Number, next.HeadRefName = 913, "fix/manual"
	next.URL = "https://github.com/testorg/example/pull/913"
	f.gh.prs[913] = next
	updated, err := f.app.LinkHandoffPR(context.Background(), key, 913)
	if err != nil || updated.State != task.HandedOff || updated.Delegation.PR != 913 {
		t.Fatalf("replacement = %+v, %v", updated, err)
	}
}
