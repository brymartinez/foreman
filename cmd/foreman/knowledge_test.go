package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brymartinez/foreman/internal/cli"
	"github.com/brymartinez/foreman/internal/config"
	"github.com/brymartinez/foreman/internal/knowledge"
)

// openTestState opens a fresh database under a temp directory.
func openTestState(t *testing.T) (state, config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{Database: filepath.Join(dir, "foreman.db"), TasksDir: filepath.Join(dir, "tasks"), TriageDir: filepath.Join(dir, "triage"), KnowledgeDir: filepath.Join(dir, "knowledge")}
	st, err := openState(cfg, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st, cfg
}

func TestKnowledgeExportThenIngestRestoresOnAnotherMachine(t *testing.T) {
	src, srcCfg := openTestState(t)
	// Ranking fades support with age, so the evidence is dated now.
	at := time.Now().UTC().Truncate(time.Second)
	err := src.Knowledge.Apply("acme/widgets", knowledge.Evaluation{
		Task: "1", TaskAt: at, At: at, Fingerprint: "fp", Assessment: "fine", MaintainerRefs: []string{"D1"},
		Proposals: []knowledge.Proposal{{Kind: knowledge.Convention, Text: "Wrap errors with the operation name.", Scope: knowledge.Reusable, Source: knowledge.Maintainer, Cites: []string{"D1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "knowledge.md")
	var out, errs bytes.Buffer
	if code := runKnowledge(context.Background(), srcCfg, src, cli.Command{Name: cli.KnowledgeExport, Repo: "acme/widgets", File: file}, &out, &errs); code != 0 {
		t.Fatalf("export exit %d: %s", code, errs.String())
	}

	dst, dstCfg := openTestState(t)
	out.Reset()
	if code := runKnowledge(context.Background(), dstCfg, dst, cli.Command{Name: cli.KnowledgeIngest, File: file, Repo: "acme/gadgets"}, &out, &errs); code != 1 {
		t.Fatalf("ingest into another repository exit %d, want 1", code)
	}
	if code := runKnowledge(context.Background(), dstCfg, dst, cli.Command{Name: cli.KnowledgeIngest, File: file}, &out, &errs); code != 0 {
		t.Fatalf("ingest exit %d: %s", code, errs.String())
	}
	if !strings.Contains(out.String(), "Restored acme/widgets: 1 events added; 1 learnings (1 active).") {
		t.Fatalf("stdout = %q", out.String())
	}
	out.Reset()
	if code := runKnowledge(context.Background(), dstCfg, dst, cli.Command{Name: cli.KnowledgeIngest, File: file}, &out, &errs); code != 0 ||
		!strings.Contains(out.String(), "already holds every event") {
		t.Fatalf("second ingest exit %d: %q %s", code, out.String(), errs.String())
	}
	ls, err := dst.Knowledge.Learnings("acme/widgets")
	if err != nil || len(ls) != 1 || !strings.Contains(ls[0].Text, "Wrap errors with the operation name.") {
		t.Fatalf("learnings = %+v, %v", ls, err)
	}
}

func TestKnowledgeListAndDecisionCommands(t *testing.T) {
	st, cfg := openTestState(t)
	ctx := context.Background()
	seedKnowledge(t, st)
	id := knowledge.LearningID("Wrap errors with the operation name.")
	var out, stderr bytes.Buffer
	if code := runKnowledge(ctx, cfg, st, cli.Command{Name: cli.KnowledgeList, Repo: "acme/widgets"}, &out, &stderr); code != 0 {
		t.Fatalf("list exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(out.String(), id+"  active") {
		t.Fatalf("list = %q", out.String())
	}
	out.Reset()
	retire := cli.Command{Name: cli.KnowledgeDecide, Decision: "retire", Repo: "acme/widgets", Learning: id, Reason: "the codebase moved on"}
	if code := runKnowledge(ctx, cfg, st, retire, &out, &stderr); code != 0 {
		t.Fatalf("retire exit %d: %s", code, stderr.String())
	}
	if ls, _ := st.Knowledge.Learnings("acme/widgets"); len(ls) != 1 || ls[0].Status != knowledge.Retired {
		t.Fatalf("learnings = %+v", ls)
	}
	unknown := retire
	unknown.Learning = "Lnone"
	if code := runKnowledge(ctx, cfg, st, unknown, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "has no learning Lnone") {
		t.Fatalf("unknown learning exit %d: %s", code, stderr.String())
	}
}

func seedKnowledge(t *testing.T, st state) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Second)
	err := st.Knowledge.Apply("acme/widgets", knowledge.Evaluation{
		Task: "1", TaskAt: at, At: at, Fingerprint: "fp", Assessment: "fine", MaintainerRefs: []string{"D1"},
		Proposals: []knowledge.Proposal{{Kind: knowledge.Convention, Text: "Wrap errors with the operation name.", Scope: knowledge.Reusable, Source: knowledge.Maintainer, Cites: []string{"D1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
}
