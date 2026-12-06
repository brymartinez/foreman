package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/brymartinez/foreman/internal/knowledge"
)

// Knowledge moves between the host and the store as an append-only log. Every
// host appends the events the store lacks and takes in the events it lacks, so the
// two converge on the union whoever writes first. Nothing is approved or
// reconciled, because two logs never conflict: an event is the same event
// wherever it was written.

// PublishKnowledge appends the host's events the store's log lacks and refreshes
// the guidance shown with it. It does nothing when the store has every event and
// shows the current guidance.
func (s *Sync) PublishKnowledge(ctx context.Context, repo string) error {
	unlock, err := s.lock(ctx, "publish:knowledge:"+repo)
	if err != nil {
		return err
	}
	defer unlock()
	entry, err := s.readKnowledgeEntry(ctx, repo)
	if err != nil {
		return fmt.Errorf("publish knowledge of %s: %w", repo, err)
	}
	return s.publishKnowledge(ctx, repo, entry)
}

// publishKnowledge is PublishKnowledge with the store's entry already read, or nil
// when the store has none. The caller holds the publish lock.
func (s *Sync) publishKnowledge(ctx context.Context, repo string, entry *KnowledgeEntry) error {
	events, err := s.Knowledge.Events(repo)
	if err != nil || len(events) == 0 {
		return err
	}
	learnings, err := s.Knowledge.Learnings(repo)
	if err != nil {
		return err
	}
	guidance := knowledge.Render(learnings)
	have := map[string]bool{}
	if entry != nil {
		for _, e := range entry.Events {
			have[e.ID] = true
		}
	}
	var missing []knowledge.Event
	for _, e := range events {
		if !have[e.ID] {
			missing = append(missing, e)
		}
	}
	prev, err := s.row("knowledge", repo)
	if err != nil {
		return err
	}
	digest := guidanceDigest(guidance)
	if entry != nil && !entry.Legacy && len(missing) == 0 && prev.Digest == digest {
		return nil
	}
	p := KnowledgePublish{Repo: repo, Guidance: guidance, Active: knowledge.Count(learnings, knowledge.Active), Append: missing}
	if err := s.Backend.AppendKnowledge(ctx, p); err != nil {
		return fmt.Errorf("publish knowledge of %s: %w", repo, err)
	}
	return s.saveRow("knowledge", repo, row{Ref: prev.Ref, Digest: digest})
}

func guidanceDigest(guidance string) string {
	sum := sha256.Sum256([]byte(guidance))
	return hex.EncodeToString(sum[:])
}

// pullKnowledge takes in the events each store entry holds that the host lacks,
// then publishes what the store lacks, including repositories it has no entry for.
// Lines that do not parse are reported and skipped; they never pause a repository.
func (s *Sync) pullKnowledge(ctx context.Context) error {
	entries, err := s.Backend.ListKnowledge(ctx)
	if err != nil {
		return err
	}
	inStore := map[string]bool{}
	for i := range entries {
		e := &entries[i]
		if !knowledge.ValidRepo(e.Repo) {
			s.logf("the knowledge entry %q names no valid repository and is skipped", e.Ref)
			continue
		}
		if inStore[e.Repo] {
			s.logf("more than one knowledge entry holds %s; only the first is used", e.Repo)
			continue
		}
		inStore[e.Repo] = true
		if e.Bad > 0 {
			s.logf("%d lines of the knowledge log of %s do not parse and were skipped", e.Bad, e.Repo)
		}
		if len(e.Events) > 0 {
			if _, err := s.Knowledge.Append(e.Repo, e.Events...); err != nil {
				s.logf("take in the knowledge of %s: %v", e.Repo, err)
				continue
			}
		}
		if err := s.publishLocked(ctx, e.Repo, e); err != nil {
			s.logf("%v", err)
		}
	}
	repos, err := s.Knowledge.Repos()
	if err != nil {
		return err
	}
	for _, repo := range repos {
		if !inStore[repo] {
			if err := s.publishLocked(ctx, repo, nil); err != nil {
				s.logf("%v", err)
			}
		}
	}
	return nil
}

// publishLocked publishes against an entry the listing already read. A publish that
// raced the listing appends at worst an event the store holds already, which every
// reader takes once.
func (s *Sync) publishLocked(ctx context.Context, repo string, entry *KnowledgeEntry) error {
	unlock, err := s.lock(ctx, "publish:knowledge:"+repo)
	if err != nil {
		return err
	}
	defer unlock()
	return s.publishKnowledge(ctx, repo, entry)
}

// readKnowledgeEntry reads the store's entry for repo, or nil when it has none.
func (s *Sync) readKnowledgeEntry(ctx context.Context, repo string) (*KnowledgeEntry, error) {
	var entries []KnowledgeEntry
	var err error
	if reader, ok := s.Backend.(interface {
		KnowledgeEntriesFor(context.Context, string) ([]KnowledgeEntry, error)
	}); ok {
		entries, err = reader.KnowledgeEntriesFor(ctx, repo)
	} else {
		entries, err = s.Backend.ListKnowledge(ctx)
	}
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].Repo == repo {
			return &entries[i], nil
		}
	}
	return nil, nil
}
