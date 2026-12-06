package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

// foundPlan is a planning document already on the issue.
type foundPlan struct {
	comment     task.PlanComment
	text        string // the document without its marker and heading
	fingerprint string // of the description it was written for; empty on older comments
}

// issuePlan is what the issue holds of the task's plan.
type issuePlan struct {
	fingerprint string // of the current description
	found       map[task.PlanDoc]foundPlan
	conflicts   []task.PlanDoc // found documents written for another description
}

// complete reports whether every planning document is on the issue.
func (p issuePlan) complete() bool {
	for _, doc := range task.PlanDocs {
		if _, ok := p.found[doc]; !ok {
			return false
		}
	}
	return true
}

// staleLocal reports whether a local plan was checked against an older issue.
func (p issuePlan) staleLocal(rec *task.Record) bool {
	d := rec.Delegation
	return d.LocalDocuments && (d.LocalPlan == nil || p.fingerprint != d.LocalPlan.Fingerprint)
}

func (p issuePlan) digest(rec *task.Record) string {
	digest := planDigest(p.texts())
	if rec.Delegation.LocalDocuments {
		return task.Digest(p.fingerprint + "\n" + digest)
	}
	return digest
}

// texts are the found documents for the planning prompt.
func (p issuePlan) texts() map[task.PlanDoc]string {
	if len(p.found) == 0 {
		return nil
	}
	out := map[task.PlanDoc]string{}
	for _, doc := range task.PlanDocs {
		if f, ok := p.found[doc]; ok {
			out[doc] = f.text
		}
	}
	return out
}

// readIssuePlan finds the planning documents on the issue. Only a comment that starts
// with a document's marker counts; the description and unmarked comments never do, so
// a recorded comment that lost its marker is left alone. A document's recorded comment
// wins while it is still marked, and is never a conflict: the task wrote or accepted
// it. Otherwise the newest marked comment wins. Both sources list comments oldest first.
func (a App) readIssuePlan(ctx context.Context, rec *task.Record) (issuePlan, error) {
	issue, err := a.issue(ctx, rec.Key)
	if err != nil {
		return issuePlan{}, err
	}
	p := issuePlan{fingerprint: task.DescriptionFingerprint(issue.Body), found: map[task.PlanDoc]foundPlan{}}
	if rec.Delegation.LocalDocuments {
		if saved := rec.Delegation.LocalPlan; saved != nil {
			for _, doc := range task.PlanDocs {
				if text := saved.Documents[doc]; strings.TrimSpace(text) != "" {
					p.found[doc] = foundPlan{text: text, fingerprint: saved.Fingerprint}
				}
			}
		}
		return p, nil
	}
	comments, err := a.issueComments(ctx, rec.Key)
	if err != nil {
		return issuePlan{}, err
	}

	recorded := map[task.PlanDoc]bool{}
	for _, c := range comments {
		doc, fp, ok := task.ParsePlanMarker(c.Body)
		if !ok || recorded[doc] {
			continue
		}
		comment := planCommentFor(rec.IssueSource(), doc, c)
		cur := rec.PlanComment(doc)
		recorded[doc] = cur != nil && samePlanComment(*cur, comment)
		p.found[doc] = foundPlan{comment: comment, text: planText(doc, c.Body), fingerprint: fp}
	}
	for _, doc := range task.PlanDocs {
		f, ok := p.found[doc]
		if ok && !recorded[doc] && f.fingerprint != "" && f.fingerprint != p.fingerprint {
			p.conflicts = append(p.conflicts, doc)
		}
	}
	return p, nil
}

// planCommentFor is the record entry for a comment on the task's issue source.
func planCommentFor(source task.Source, doc task.PlanDoc, c TrackerComment) task.PlanComment {
	comment := task.PlanComment{Doc: doc, URL: c.URL}
	if source == task.Local {
		comment.ExternalCommentID = c.ID
	} else {
		comment.CommentID, _ = strconv.ParseInt(c.ID, 10, 64)
	}
	return comment
}

func samePlanComment(a, b task.PlanComment) bool {
	return a.CommentID == b.CommentID && a.ExternalCommentID == b.ExternalCommentID
}

// planText strips the marker line and heading planCommentBody wrote.
func planText(doc task.PlanDoc, body string) string {
	_, rest, _ := strings.Cut(strings.TrimSpace(body), "\n")
	rest = strings.TrimSpace(rest)
	rest = strings.TrimPrefix(rest, "## "+doc.Title())
	if doc == task.PRD {
		rest = strings.TrimPrefix(rest, "## PRD")
	} else if doc == task.ImplementationPlan {
		rest = strings.TrimPrefix(rest, "## Implementation plan")
	}
	return strings.TrimSpace(rest)
}

// planConflictIssue is the question foreman asks when a plan on the issue was written
// for another description. Its answer is how a later run knows it was asked.
const planConflictIssue = "The issue description changed after the plan on the issue was written. Keep that plan or revise it?"

var (
	keepPlanOption   = task.Option{Label: "A", Description: "Keep the plan on the issue. Foreman adopts it and writes only missing documents."}
	revisePlanOption = task.Option{Label: "B", Description: "Revise the plan. A planning turn updates the documents for the current description and edits their comments in place."}
)

// planConflictAnswer is the developer's answer to the plan conflict question asked
// about the current description, if any. An answer about an earlier description does
// not cover a later edit.
func planConflictAnswer(rec *task.Record, fingerprint string) (string, bool) {
	for i := len(rec.Decisions) - 1; i >= 0; i-- {
		if d := rec.Decisions[i]; d.Question.Issue == planConflictIssue && d.Answer != "" && strings.HasSuffix(d.Question.Context, descriptionLine(fingerprint)) {
			return d.Answer, true
		}
	}
	return "", false
}

// descriptionLine ends the conflict question's context with the fingerprint of the
// description it was asked about.
func descriptionLine(fingerprint string) string {
	return "\n\nCurrent description fingerprint: " + fingerprint + "."
}

// askAboutPlanConflict blocks the task on a plan written for another description.
// The session is cleared so the planning turn that follows the answer starts fresh
// with the documents in its prompt.
func askAboutPlanConflict(rec *task.Record, p issuePlan, now time.Time) {
	var ctx strings.Builder
	ctx.WriteString("These planning comments were written for an earlier issue description:")
	for _, doc := range p.conflicts {
		fmt.Fprintf(&ctx, "\n- %s: %s", doc.Title(), p.found[doc].comment.URL)
	}
	ctx.WriteString(descriptionLine(p.fingerprint))
	rec.State = task.NeedsDecision
	rec.Delegation.Implementer.ID = ""
	rec.LastOutcome = &task.Outcome{Status: "blocked", Summary: "the plan on the issue was written for an earlier description", At: now}
	rec.Decisions = append(rec.Decisions, task.Decision{AskedAt: now, Question: task.Question{
		Issue:          planConflictIssue,
		Context:        ctx.String(),
		Options:        []task.Option{keepPlanOption, revisePlanOption},
		Recommendation: revisePlanOption.Label,
		ImpactIfWrong:  "A implements a plan that may not match the description; B spends a planning turn and may rewrite a plan you wanted kept.",
	}})
}

func (r *taskRun) reconcilePlan() (bool, error) {
	a := r.a
	p, err := a.readIssuePlan(r.ctx, r.rec)
	if err != nil {
		r.rec, err = a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
			failTask(cur, task.FailurePlanSources, fmt.Sprintf("reading the issue to reconcile its plan failed: %v", err), a.Now())
			applyStop(r.ctx, cur, "planning", r.log, a.Now())
		}))
		return false, err
	}
	r.plan = p
	if r.rec.Delegation.LocalDocuments {
		return true, nil
	}
	if !p.complete() || r.rec.Delegation.PlanScopeDigest != r.scope.digest || r.rec.Delegation.PlanDigest != planDigest(p.texts()) {
		return true, nil
	}
	r.rec, err = a.update(r.final, r.rec.Key, existing(func(cur *task.Record) {
		for _, doc := range task.PlanDocs {
			cur.SetPlanComment(p.found[doc].comment)
		}
	}))
	return err == nil, err
}
