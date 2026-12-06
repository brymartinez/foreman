package knowledge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FormatVersion names the export payload's schema. Parse rejects any other.
const FormatVersion = "foreman-knowledge/2"

// payloadMarker sits on its own line just before the payload's fenced block, so
// Parse finds the data without reading the guidance above it.
const payloadMarker = "<!-- foreman-knowledge-payload -->"

// ErrNoKnowledge means the repository's log is empty.
var ErrNoKnowledge = errors.New("knowledge: the repository has no knowledge")

// Log is a repository's whole knowledge log: what an export carries and what an
// ingest adds. It leaves out attempts and the lock, which belong to one machine.
type Log struct {
	Repo       string
	ExportedAt time.Time
	Events     []Event
}

// header is the payload's first line.
type header struct {
	Format string `json:"format"`
	Repo   string `json:"repo"`
}

// Render writes the active learnings in rank order, without ids, scores, or
// evidence, so the file holds nothing but generic guidance.
func Render(ls []Learning) string {
	var b strings.Builder
	b.WriteString("# Repository knowledge\n\n")
	b.WriteString("Foreman learned these from earlier tasks in this repository. They may be wrong. ")
	b.WriteString("Repository instructions, the issue, recorded decisions, and verified facts take precedence.\n")
	var lines []string
	for _, l := range ls {
		if l.Status == Active {
			lines = append(lines, "- "+l.Text)
		}
	}
	if len(lines) > 0 {
		fmt.Fprintf(&b, "\n%s\n", strings.Join(lines, "\n"))
	}
	return b.String()
}

// Count returns how many of ls have status.
func Count(ls []Learning, status Status) int {
	n := 0
	for _, l := range ls {
		if l.Status == status {
			n++
		}
	}
	return n
}

// Format writes x as the export file: the active guidance ranked at x.ExportedAt
// for people to read, then the payload in a fenced block for Parse: a header line,
// then one event per line.
func Format(x Log) ([]byte, error) {
	events := sorted(x.Events)
	ls := Fold(events, x.ExportedAt)
	head, err := json.Marshal(header{Format: FormatVersion, Repo: x.Repo})
	if err != nil {
		return nil, err
	}
	lines, err := EncodeLog(events)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "# Foreman knowledge export\n\n")
	fmt.Fprintf(&b, "Repository: %s\n", x.Repo)
	if !x.ExportedAt.IsZero() {
		fmt.Fprintf(&b, "Exported: %s\n", x.ExportedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "Learnings: %d active, %d candidate, %d retired. Events: %d.\n\n", Count(ls, Active), Count(ls, Candidate), Count(ls, Retired), len(events))
	b.WriteString("Ingest this file on another machine with `foreman knowledge ingest FILE`. ")
	b.WriteString("The guidance below is for reading. The block at the end is the data, and editing it can make the file invalid.\n\n")
	// The rendered guidance's heading moves down one level under this file's title.
	for _, line := range strings.SplitAfter(Render(ls), "\n") {
		if strings.HasPrefix(line, "#") {
			line = "#" + line
		}
		b.WriteString(line)
	}
	fmt.Fprintf(&b, "\n## Data\n\n%s\n```jsonl\n%s%s```\n", payloadMarker, head, lines)
	return b.Bytes(), nil
}

// Parse reads an export written by Format and validates all of it, so an ingest
// never stores an event the learner could not have written. Unlike a shared
// store's log, an export is one file, so any line that does not parse fails it.
func Parse(data []byte) (Log, error) {
	raw, err := payload(data)
	if err != nil {
		return Log{}, err
	}
	lines := strings.Split(raw, "\n")
	first := 0
	for first < len(lines) && strings.TrimSpace(lines[first]) == "" {
		first++
	}
	if first == len(lines) {
		return Log{}, errors.New("knowledge: invalid export: no header")
	}
	dec := json.NewDecoder(strings.NewReader(lines[first]))
	dec.DisallowUnknownFields()
	var h header
	if err := dec.Decode(&h); err != nil {
		return Log{}, fmt.Errorf("knowledge: invalid export header: %w", err)
	}
	if h.Format != FormatVersion {
		return Log{}, fmt.Errorf("knowledge: invalid export: unsupported format %q (want %s)", h.Format, FormatVersion)
	}
	if !ValidRepo(h.Repo) {
		return Log{}, fmt.Errorf("knowledge: invalid export: invalid repository %q", h.Repo)
	}
	x := Log{Repo: h.Repo}
	for i, line := range lines[first+1:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		e, err := ParseEvent(strings.TrimSpace(line))
		if err != nil {
			return Log{}, fmt.Errorf("knowledge: invalid export: payload line %d: %w", first+i+2, err)
		}
		x.Events = append(x.Events, e)
	}
	return x, nil
}

func payload(data []byte) (string, error) {
	lines := strings.SplitAfter(string(data), "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimRight(line, "\r\n") == payloadMarker {
			start = i
		}
	}
	if start < 0 || start+1 >= len(lines) || strings.TrimRight(lines[start+1], "\r\n") != "```jsonl" {
		return "", errors.New("knowledge: not a foreman knowledge export: no payload block")
	}
	var b strings.Builder
	for _, line := range lines[start+2:] {
		if strings.TrimRight(line, "\r\n") == "```" {
			return b.String(), nil
		}
		b.WriteString(strings.TrimRight(line, "\r\n") + "\n")
	}
	return "", errors.New("knowledge: not a foreman knowledge export: the payload block is not closed")
}
