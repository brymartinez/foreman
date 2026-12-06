package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/brymartinez/foreman/internal/task"
)

// postPlan puts each planning document on the issue as its own comment, editing the
// marked comment found on the issue when there is one. A document the turn left empty
// keeps the comment found on the issue as it is. Each comment is recorded as soon as
// it is posted. A failed post keeps the checked draft for the next run.
func (a App) postPlan(ctx, final context.Context, rec *task.Record, docs map[task.PlanDoc]string, onIssue issuePlan, log io.Writer) (*task.Record, error) {
	// Every kept document is checked before anything is posted, so a plan that can't
	// be completed leaves the issue as it was.
	for _, doc := range task.PlanDocs {
		if strings.TrimSpace(docs[doc]) != "" {
			continue
		}
		found, ok := onIssue.found[doc]
		reason := fmt.Sprintf("the planning turn wrote no %s", doc.Title())
		if ok {
			// The comment may have been deleted or unmarked while the turn ran, and
			// the turn left no text to post in its place.
			id := found.comment.ExternalCommentID
			if rec.IssueSource() != task.Local {
				id = strconv.FormatInt(found.comment.CommentID, 10)
			}
			kept, err := a.stillPlanComment(ctx, rec.Key, doc, id)
			switch {
			case err != nil:
				reason = fmt.Sprintf("reading the %s on the issue failed: %v", doc.Title(), err)
			case kept == "":
				reason = fmt.Sprintf("the %s left on the issue was removed during planning; restart the task to plan it again", doc.Title())
			default:
				continue
			}
		}
		return a.update(final, rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePlanDocuments, reason, a.Now())
			applyStop(ctx, cur, "planning", log, a.Now())
		}))
	}
	scope, scopeErr := a.readRunScope(ctx, rec)
	if scopeErr == nil && scope.digest != rec.Delegation.ScopeDigest {
		scopeErr = errors.New("confirmed triage changed during planning; restart to revise the documents")
	}
	if scopeErr != nil {
		return a.update(final, rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePlanSources, scopeErr.Error(), a.Now())
		}))
	}
	texts := onIssue.texts()
	if texts == nil {
		texts = map[task.PlanDoc]string{}
	}
	for doc, text := range docs {
		if strings.TrimSpace(text) != "" {
			texts[doc] = text
		}
	}
	currentScope, err := a.readRunScope(ctx, rec)
	if err != nil || currentScope.digest != scope.digest {
		if err == nil {
			err = errors.New("confirmed triage changed during planning; restart to revise the documents")
		}
		return a.update(final, rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePlanSources, err.Error(), a.Now())
		}))
	}

	for _, doc := range task.PlanDocs {
		found, isFound := onIssue.found[doc]
		if strings.TrimSpace(docs[doc]) == "" || (isFound && strings.TrimSpace(docs[doc]) == strings.TrimSpace(found.text)) {
			var err error
			if rec, err = a.update(final, rec.Key, existing(func(cur *task.Record) { cur.SetPlanComment(found.comment) })); err != nil {
				return rec, err
			}
			fmt.Fprintf(log, "foreman: kept the %s: %s\n", doc.Title(), found.comment.URL)
			continue
		}
		// Only a comment still marked as this document is edited. A recorded one that
		// lost its marker belongs to someone else now, so the document is posted anew.
		var id string
		if isFound {
			if rec.IssueSource() == task.Local {
				id = found.comment.ExternalCommentID
			} else if found.comment.CommentID > 0 {
				id = strconv.FormatInt(found.comment.CommentID, 10)
			}
		}
		body := planCommentBody(doc, onIssue.fingerprint, docs[doc])
		var posted TrackerComment
		var err error
		if id != "" {
			// The marker may have been removed while the planning turn ran.
			id, err = a.stillPlanComment(ctx, rec.Key, doc, id)
		}
		if err == nil {
			posted, err = a.postIssueComment(ctx, rec.Key, id, body)
		}
		if errors.Is(err, ErrGone) && id != "" {
			posted, err = a.postIssueComment(ctx, rec.Key, "", body)
		}
		var updateErr error
		if rec, updateErr = a.update(final, rec.Key, existing(func(cur *task.Record) {
			if err != nil {
				failTask(cur, task.FailurePlanPost, fmt.Sprintf("posting the %s on the issue failed: %v", doc.Title(), err), a.Now())
				applyStop(ctx, cur, "planning", log, a.Now())
				return
			}
			cur.SetPlanComment(planCommentFor(rec.IssueSource(), doc, posted))
		})); updateErr != nil || err != nil {
			return rec, updateErr
		}
		fmt.Fprintf(log, "foreman: posted the %s: %s\n", doc.Title(), posted.URL)
	}
	return a.update(final, rec.Key, existing(func(cur *task.Record) {
		cur.Delegation.PlanScopeDigest = scope.digest
		cur.Delegation.PlanDigest = planDigest(texts)
		cur.Delegation.PlanImplementationPending = cur.Delegation.PR != 0 || cur.LocalReview()
		cur.Delegation.PlanDraft = nil
	}))
}

// stillPlanComment returns id when the comment still starts with doc's marker, and
// an empty id, which posts a new comment, when it was deleted or lost the marker.
func (a App) stillPlanComment(ctx context.Context, key task.Key, doc task.PlanDoc, id string) (string, error) {
	c, err := a.issueComment(ctx, key, id)
	if errors.Is(err, ErrGone) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if got, _, ok := task.ParsePlanMarker(c.Body); !ok || got != doc {
		return "", nil
	}
	return id, nil
}

// maxCommentChars is GitHub's limit on an issue comment's length.
const maxCommentChars = 65536

// planCommentBody is one document's comment: a marker foreman can recognize, with the
// fingerprint of the description the plan was written for, the document's heading,
// and the agent's text, cut to fit GitHub's limit.
func planCommentBody(doc task.PlanDoc, fingerprint, text string) string {
	head := task.PlanMarker(doc, fingerprint) + "\n## " + doc.Title() + "\n\n"
	const cut = "\n\n_Truncated at GitHub's comment length limit._"
	text = strings.TrimSpace(text)
	if r := []rune(text); len([]rune(head))+len(r) > maxCommentChars {
		text = string(r[:maxCommentChars-len([]rune(head))-len([]rune(cut))]) + cut
	}
	return head + text
}

// saveLocalPlan checks that the sources still match the draft before accepting it.
func (r *taskRun) saveLocalPlan(draft *task.PlanDraft) (bool, step, error) {
	a := r.a
	scope, err := a.readRunScope(r.ctx, r.rec)
	if err == nil && scope.digest != draft.Scope {
		err = errors.New("confirmed triage changed during planning")
	}
	if err == nil {
		current, readErr := a.readIssuePlan(r.ctx, r.rec)
		err = readErr
		if err == nil && current.fingerprint != draft.Fingerprint {
			err = errors.New("issue description changed during planning")
		}
	}
	failure := task.FailurePlanSources
	for _, doc := range task.PlanDocs {
		if err == nil && strings.TrimSpace(draft.Documents[doc]) == "" {
			err = fmt.Errorf("the planning turn wrote no %s", localPlanTitle(doc))
			failure = task.FailurePlanDocuments
		}
	}
	rec, saveErr := a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		d := cur.Delegation
		d.PlanDraft = nil
		if err != nil {
			failTask(cur, failure, err.Error(), a.Now())
			return
		}
		d.LocalPlan = &task.LocalPlan{Fingerprint: draft.Fingerprint, Documents: draft.Documents}
		d.PlanScopeDigest = scope.digest
		d.PlanRevision = ""
		d.PlanDigest = task.Digest(draft.Fingerprint + "\n" + planDigest(draft.Documents))
		d.PlanImplementationPending = d.PlanImplementationPending || d.PR != 0 || d.LocalHead != "" || d.Implementer.ID != ""
	}))
	r.rec = rec
	if err != nil || saveErr != nil {
		return true, stepDone, saveErr
	}
	fmt.Fprintln(r.log, "foreman: saved checked planning documents in the local task record")
	return true, stepImplement, nil
}

func localPlanTitle(doc task.PlanDoc) string {
	if doc == task.ImplementationPlan {
		return "Implementation plan"
	}
	return doc.Title()
}
