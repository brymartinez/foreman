package task

// Stage selects the model for a role turn.
type Stage string

const (
	StagePlan      Stage = "plan"
	StageImplement Stage = "implement"
)
