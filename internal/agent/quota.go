package agent

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/brymartinez/foreman/internal/task"
)

// QuotaError is a provider's rejection of a call because its usage allowance is exhausted.
type QuotaError struct {
	Agent   task.Agent
	ResetAt time.Time
}

func (e *QuotaError) Error() string {
	if e.ResetAt.IsZero() {
		return fmt.Sprintf("%s usage limit reached", e.Agent)
	}
	return fmt.Sprintf("%s usage limit reached (resets at %s)", e.Agent, e.ResetAt.Format(time.RFC3339))
}

var (
	claudeLimit = regexp.MustCompile(`^(?:you've hit your (?:[\w-]+ )?limit|you're out of extra usage)\b`)
	ordinalDay  = regexp.MustCompile(`(\d)(?:st|nd|rd|th)\b`)
)

func claudeQuotaMessage(message string) bool {
	return claudeLimit.MatchString(strings.ToLower(strings.ReplaceAll(strings.TrimSpace(message), "’", "'")))
}

func codexQuotaError(message string, now time.Time) *QuotaError {
	message = strings.TrimSpace(message)
	lower := strings.ToLower(strings.ReplaceAll(message, "’", "'"))
	if !strings.HasPrefix(lower, "you've hit your usage limit") && !strings.HasPrefix(lower, "usage limit reached") {
		return nil
	}
	q := &QuotaError{Agent: task.Codex}
	const retry = "try again at "
	i := strings.Index(lower, retry)
	if i < 0 {
		return q
	}
	reset := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(lower[i+len(retry):]), "."))
	reset = ordinalDay.ReplaceAllString(reset, "${1}")
	if at, err := time.Parse(time.RFC3339, strings.ToUpper(reset)); err == nil {
		q.ResetAt = at
		return q
	}
	for _, layout := range []string{
		"Jan 2, 2006 3:04 pm",
		"Jan 2, 2006, 3:04 pm",
		"2 Jan 2006, 15:04",
	} {
		if at, err := time.ParseInLocation(layout, reset, now.Location()); err == nil {
			q.ResetAt = at
			return q
		}
	}
	if clock, err := time.ParseInLocation("3:04 pm", reset, now.Location()); err == nil {
		q.ResetAt = time.Date(now.Year(), now.Month(), now.Day(), clock.Hour(), clock.Minute(), 0, 0, now.Location())
	}
	return q
}
