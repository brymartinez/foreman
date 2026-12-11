// Package notifications delivers foreman's alerts to a Discord webhook.
package notifications

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/app"
	"github.com/brymartinez/foreman/internal/task"
)

// Discord posts each alert to a webhook. The webhook URL is a secret, so it never
// appears in the returned error or in the log at LogPath.
type Discord struct {
	WebhookURL string
	LogPath    string       // delivery errors are appended here
	Client     *http.Client // nil uses a 10 second timeout
	Now        func() time.Time
}

func (d Discord) Notify(a app.Alert) error {
	err := d.post(a)
	if err != nil {
		d.record(a, err)
	}
	return err
}

func (d Discord) post(a app.Alert) error {
	content := fmt.Sprintf("**%s** · %s#%d (%s)", a.Label(), a.Key.Repo, a.Key.Number, a.State)
	if a.URL != "" {
		content += "\n" + a.URL
	}
	if a.State == task.Failed || a.State == task.Paused {
		if phase := failurePhase(a.PreviousState); phase != "" {
			content += "\nPhase: " + phase
		}
		if reason := failureMessage(a.FailureReason); reason != "" && !a.Cancelled {
			content += "\nReason: " + reason
		}
	}
	switch {
	case a.State == task.Failed:
		content += "\nOpen the task in Foreman for details and the local run log."
	case a.State == task.Paused && !a.RetryAt.IsZero():
		content += fmt.Sprintf("\nEligible to retry <t:%d:R> (<t:%d:f>).", a.RetryAt.Unix(), a.RetryAt.Unix())
	case a.State == task.NeedsDecision && a.Decision != "":
		content += "\n" + a.Decision
		if a.PendingCount > 1 {
			content += fmt.Sprintf("\n%d questions awaiting answers.", a.PendingCount)
		}
	case a.State == task.ReadyForHuman && a.CIFailed:
		content += "\nOpen the PR checks for the failure details."
	}
	// An empty parse list stops task text from pinging anyone.
	body, err := json.Marshal(map[string]any{
		"content":          content,
		"allowed_mentions": map[string][]string{"parse": {}},
	})
	if err != nil {
		return err
	}
	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Post(d.WebhookURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return d.redact(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		// resp.Status carries the server's reason phrase, which may echo the URL.
		return fmt.Errorf("Discord returned %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}

func failurePhase(state task.State) string {
	switch state {
	case task.Planning:
		return "Planning"
	case task.Implementing:
		return "Implementation"
	case task.SelfReviewing:
		return "Self-review"
	case task.AdversarialReviewing:
		return "Adversarial review"
	case task.OpeningPR:
		return "Opening the PR"
	case task.WaitingForCI:
		return "Waiting for CI"
	default:
		return ""
	}
}

func failureMessage(reason task.FailureReason) string {
	switch reason {
	case task.FailureRunnerLaunch:
		return "Foreman could not start the runner."
	case task.FailureLaunchLost:
		return "The runner never took over its launch."
	case task.FailureRunnerExit:
		return "The runner exited before recording an outcome."
	case task.FailureFinalChecks:
		return "The final check limit was reached without a full-suite result for the current revision."
	case task.FailureAgentReported:
		return "The agent reported a failure."
	case task.FailureAgentTurn:
		return "Foreman could not complete or verify the agent turn."
	case task.FailureTimeout:
		return "The agent turn timed out."
	case task.FailureQuota:
		return "The agent provider's usage limit was reached."
	case task.FailureProviderSetup:
		return "The agent provider is not set up."
	case task.FailureTokenBudget:
		return "The run reached a Foreman token budget and could not start another agent turn."
	case task.FailureValidation:
		return "The agent reported one or more failed validation checks."
	case task.FailureNoValidation:
		return "The implementer requested review without reporting which validation checks ran. Foreman stopped before review."
	case task.FailurePlanChange:
		return "The implementer tried to change the confirmed plan without asking for approval. Retry and have it ask a blocking question."
	case task.FailurePlanSources:
		return "Foreman could not read or confirm the triage or planning documents."
	case task.FailurePlanDocuments:
		return "A required planning document was missing or could not be read."
	case task.FailurePlanPost:
		return "Foreman could not post or update a planning document on the issue."
	case task.FailureConflictCheck:
		return "Foreman could not check the pull request for merge conflicts."
	case task.FailurePRDescription:
		return "The pull request description was missing or could not be read."
	case task.FailurePRLookup:
		return "Foreman could not look up an open pull request for the task branch."
	case task.FailurePRVerification:
		return "Foreman could not verify the open pull request against the reviewed change."
	case task.FailurePRPublication:
		return "Foreman could not publish or verify the reviewed pull request."
	case task.FailureMaintainerStop:
		return "The maintainer chose to stop the run when it reached the review fix limit."
	case task.FailureSessionPaused:
		return "The maintainer chose to pause the run after the agent session became unavailable."
	default:
		return ""
	}
}

// redact drops the webhook URL from a client error: *url.Error names it, so use
// the error it wraps, then mask any copy left in that text.
func (d Discord) redact(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		err = uerr.Err
	}
	msg := err.Error()
	if d.WebhookURL != "" {
		msg = strings.ReplaceAll(msg, d.WebhookURL, "[webhook]")
	}
	return errors.New("Discord webhook: " + msg)
}

// record appends a delivery error to the log. A log that can't be written is
// dropped too: delivery is best effort.
func (d Discord) record(a app.Alert, err error) {
	if d.LogPath == "" {
		return
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	if os.MkdirAll(filepath.Dir(d.LogPath), 0o755) != nil {
		return
	}
	f, ferr := os.OpenFile(d.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s#%d %s: %v\n", now().UTC().Format(time.RFC3339), a.Key.Repo, a.Key.Number, a.Label(), err)
}
