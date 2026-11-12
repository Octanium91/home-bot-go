package domain

import "time"

// AssistantRequest is one question to the assistant as the log keeps it
// (table assistant_requests): the question, the answer and everything it
// took, to study and tune the answers later.
type AssistantRequest struct {
	ID int64
	// UserID is the home (its superuser); ActorID who asked (0 once they
	// are gone).
	UserID   int64
	ActorID  int64
	Role     Role
	Language Language
	AskedAt  time.Time
	Question string
	Answer   string
	// Status is how it ended (assistant.Status: ok, no_data, no_answer,
	// timeout, error); Error the error behind a failure.
	Status        string
	Error         string
	Provider      string
	Model         string
	PromptVersion int
	Rounds        int
	// Retries counts the requests to the model sent again.
	Retries      int
	PromptTokens int
	OutputTokens int
	Duration     time.Duration
	// Feedback is the person's mark: 1 👍, -1 👎, 0 none.
	Feedback int
	Steps    []AssistantStep
}

// AssistantStep is one tool call of a question (table assistant_steps).
type AssistantStep struct {
	// N numbers the calls of the question from 1.
	N     int
	Round int
	Tool  string
	Args  map[string]any
	// Result is what the model got.
	Result    string
	Rows      int
	Truncated bool
	Error     string
	Duration  time.Duration
}

// AssistantStats sums up the log of a home since a moment.
type AssistantStats struct {
	Questions int
	// ByStatus counts the questions per status.
	ByStatus    map[string]int
	Up, Down    int
	AvgDuration time.Duration
	// AvgTokens is the prompt and output tokens of a question on average.
	AvgTokens int
}
