// Package assistant answers the questions of the people of a home about it
// with a language model (llm.Chatter: the local Ollama or Gemini) that reads
// the home's data through tools. The tools compute every number in SQL and
// Go and hand the model Markdown tables with their totals; the model only
// picks the tools and words the answer. Everything a question took (the
// calls, their arguments and results, the tokens, the time) comes back in
// the Result, to be logged and studied (assistant_requests).
package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// The bounds of one question.
const (
	// maxRounds is how many times the model is asked (each answer may call
	// tools); the last round asks it to answer with what it has.
	maxRounds = 5
	// maxCallsPerRound bounds the calls of one answer.
	maxCallsPerRound = 4
	// DefaultTimeout bounds a whole question.
	DefaultTimeout = 4 * time.Minute
	// maxQuestionRunes bounds the question.
	maxQuestionRunes = 1000
)

// Status is how a question ended.
type Status string

// The statuses of a question.
const (
	// StatusOK: an answer from the data.
	StatusOK Status = "ok"
	// StatusNoData: the model said the data does not answer the question.
	StatusNoData Status = "no_data"
	// StatusNoAnswer: the model kept calling tools, or answered nothing.
	StatusNoAnswer Status = "no_answer"
	// StatusTimeout: the question ran out of time.
	StatusTimeout Status = "timeout"
	// StatusError: the model or the data could not be reached.
	StatusError Status = "error"
)

// BatteryEstimator tells the usable energy of an inverter's battery
// (monitor.Monitor.BatteryKWh).
type BatteryEstimator interface {
	BatteryKWh(ctx context.Context, inverterID int64) (float64, bool)
}

// Assistant answers questions. It is safe for concurrent use; the caller
// decides how many questions run at once.
type Assistant struct {
	repos   *domain.Repositories
	battery BatteryEstimator
	now     func() time.Time
	// sleep waits d or until ctx ends (tests stub it).
	sleep func(ctx context.Context, d time.Duration) error
	log   *slog.Logger
	tools []*tool
	// lists keeps the home's lists (SetLists); nil: no list tools.
	lists ListKeeper
	// changes is the changelog and build the build that runs
	// (SetChanges); nil: no about_bot tool.
	changes *changelog.Book
	build   func() buildinfo.Info
	// reader opens the links a person sent (SetLinks); nil: no read_link
	// tool.
	reader LinkReader
}

// New creates an Assistant over the repositories; battery may be nil.
func New(repos *domain.Repositories, battery BatteryEstimator, logger *slog.Logger) *Assistant {
	if logger == nil {
		logger = slog.Default()
	}
	return &Assistant{repos: repos, battery: battery, now: time.Now, sleep: sleepCtx, log: logger,
		tools: append(append(tools(), listTools()...), aboutTool(), linkTool())}
}

// Request is one question.
type Request struct {
	// Home is the home (its superuser, whose ID keys the data); Actor is
	// who asks (the same user for the owner).
	Home, Actor *domain.User
	Question    string
	Model       llm.Chatter
	Options     llm.Options
	// History are the earlier turns of the person's conversation, oldest
	// first (the memory the owner picked; none: the question stands alone).
	History []Turn
	// Quoted is the message the question is about: the one the person
	// replies to, or one they forwarded.
	Quoted *Quoted
	// Links are the links the person sent lately, the most likely one
	// first; the model reads one by its number (read_link) when OpenLinks
	// is set and the assistant has a reader (SetLinks).
	Links     []Link
	OpenLinks bool
	// PageChars bounds the text of a page handed to the model (0:
	// linkread.MaxText; less for a model with a small context).
	PageChars int
	// URLContext lets Google's model fetch a page the bot could not read
	// (Gemini's URL context, one more request to the model).
	URLContext bool
}

// Step is one tool call of a question.
type Step struct {
	Round int
	Tool  string
	Args  map[string]any
	// Result is what the model got (a Markdown table or an error line).
	Result string
	// Logged, when set, is what the log keeps in place of Result (a page
	// that was read: its address and size, never its text).
	Logged string
	// Rows is the number of rows before any were left out; Truncated
	// tells they were.
	Rows      int
	Truncated bool
	// Err is the error of the call ("" when it worked).
	Err      string
	Duration time.Duration
}

// Result is how a question went.
type Result struct {
	Answer        string
	Status        Status
	Steps         []Step
	Rounds        int
	Usage         llm.Usage
	Duration      time.Duration
	Provider      string
	Model         string
	PromptVersion int
	// Lang is the language of the answer.
	Lang domain.Language
	// Retries counts the requests to the model sent again (a quota, a
	// model busy for the moment).
	Retries int
	// Err is the error behind StatusError and StatusTimeout.
	Err error
	// ID is the question's row in the log (0: not logged).
	ID int64
	// Changes are the changes of the lists the answer made, in order (to
	// undo them).
	Changes []Change
	// Pages are the pages the answer read, or tried to.
	Pages []PageRead
	// Extra counts the requests to the model besides the rounds (a page
	// Google fetched).
	Extra int
}

// logTimeout bounds writing the log, also after the question ran out of
// time.
const logTimeout = 10 * time.Second

// record writes the question to the log.
func (a *Assistant) record(ctx context.Context, req Request, start time.Time, res *Result) {
	if req.Home == nil {
		return
	}
	q := &domain.AssistantRequest{
		UserID: req.Home.ID, Language: res.Lang, AskedAt: start, Question: strings.TrimSpace(req.Question),
		Answer: res.Answer, Status: string(res.Status), Provider: res.Provider, Model: res.Model,
		PromptVersion: res.PromptVersion, Rounds: res.Rounds, Retries: res.Retries, PromptTokens: res.Usage.PromptTokens,
		OutputTokens: res.Usage.OutputTokens, Duration: res.Duration,
	}
	if req.Actor != nil {
		q.ActorID, q.Role = req.Actor.ID, req.Actor.Role
	}
	if res.Err != nil {
		q.Error = res.Err.Error()
	}
	for i, s := range res.Steps {
		kept := s.Result
		if s.Logged != "" {
			kept = s.Logged
		}
		q.Steps = append(q.Steps, domain.AssistantStep{N: i + 1, Round: s.Round, Tool: s.Tool, Args: s.Args,
			Result: kept, Rows: s.Rows, Truncated: s.Truncated, Error: s.Err, Duration: s.Duration})
	}
	usage := domain.AIUsage{HomeID: req.Home.ID, ActorID: q.ActorID, Day: aiusage.Local(start, req.Home.Location()), Feature: domain.AIAssistant,
		Provider: res.Provider, Model: res.Model, Requests: max(res.Rounds+res.Retries, 1) + res.Extra,
		PromptTokens: int64(res.Usage.PromptTokens), OutputTokens: int64(res.Usage.OutputTokens)}
	if res.Err != nil {
		usage.Failed = 1
	}
	aiusage.Record(ctx, a.repos.AIUsage, a.log, usage)
	if a.repos.AssistantLog == nil {
		return
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logTimeout)
	defer cancel()
	if err := a.repos.AssistantLog.Add(lctx, q); err != nil {
		a.log.Warn("assistant: log the question", "err", err)
		return
	}
	res.ID = q.ID
}

// Feedback marks the answer of a question of the home: 1 👍, -1 👎, 0 none.
func (a *Assistant) Feedback(ctx context.Context, homeID, id int64, feedback int) error {
	if a.repos.AssistantLog == nil {
		return domain.ErrFeatureDisabled
	}
	return a.repos.AssistantLog.SetFeedback(ctx, homeID, id, feedback, a.now())
}

// Ask answers one question. It always returns a Result (with the steps so
// far when it failed); a failure is in Result.Status and Result.Err. The
// question is logged (domain.AssistantLogRepository) with Result.ID set,
// unless the request has no home or the log is off.
func (a *Assistant) Ask(ctx context.Context, req Request) *Result {
	start := a.now()
	res := a.ask(ctx, req, start)
	a.record(ctx, req, start, res)
	return res
}

// ask runs the question.
func (a *Assistant) ask(ctx context.Context, req Request, start time.Time) *Result {
	res := &Result{PromptVersion: PromptVersion, Status: StatusNoAnswer, Lang: domain.LangEN}
	if req.Model != nil {
		res.Provider, res.Model = req.Model.Name(), req.Model.Model()
	}
	defer func() { res.Duration = a.now().Sub(start) }()
	fail := func(err error) *Result {
		res.Err = err
		res.Status = StatusError
		if errors.Is(err, context.DeadlineExceeded) {
			res.Status = StatusTimeout
		}
		return res
	}
	if req.Home == nil || req.Actor == nil || req.Model == nil {
		return fail(errors.New("assistant: request without home, actor or model"))
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}
	res.Lang = questionLanguage(req.Question, req.Actor.Lang())
	e, err := a.newEnv(ctx, req)
	if err != nil {
		return fail(err)
	}
	e.res = res
	defer func() { res.Changes, res.Pages = e.changes, e.pages }()
	offered := a.offered(req.Actor.Role, e.opensLinks())
	defs := toolDefs(offered, false)
	question := strings.TrimSpace(req.Question)
	if r := []rune(question); len(r) > maxQuestionRunes {
		question = string(r[:maxQuestionRunes])
	}
	msgs := []llm.Message{{Role: llm.RoleSystem, Content: e.systemPrompt()}}
	for _, t := range e.history {
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: t.Question},
			llm.Message{Role: llm.RoleAssistant, Content: t.Answer})
	}
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: e.userMessage(question)})
	for round := 1; round <= maxRounds; round++ {
		res.Rounds = round
		if e.pageRead {
			// The text of a page is in the conversation: nothing in it
			// may change the lists.
			defs = toolDefs(offered, true)
		}
		if round == maxRounds {
			msgs = append(msgs, llm.Message{Role: llm.RoleUser,
				Content: "Answer now with the data you have, without calling more tools."})
		}
		reply, err := a.chat(ctx, req, msgs, defs, res)
		if err != nil {
			return fail(err)
		}
		res.Usage.PromptTokens += reply.Usage.PromptTokens
		res.Usage.OutputTokens += reply.Usage.OutputTokens
		if reply.Model != "" {
			res.Model = reply.Model
		}
		msgs = append(msgs, reply.Message)
		calls := reply.Message.ToolCalls
		if len(calls) == 0 || round == maxRounds {
			res.finish(reply.Message.Content)
			return res
		}
		if len(calls) > maxCallsPerRound {
			calls = calls[:maxCallsPerRound]
			msgs[len(msgs)-1].ToolCalls = calls
		}
		for _, call := range calls {
			step := a.call(ctx, e, offered, round, call)
			res.Steps = append(res.Steps, step)
			msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolName: call.Name, ToolCallID: call.ID, Content: step.Result})
			if ctx.Err() != nil {
				return fail(ctx.Err())
			}
		}
	}
	return res
}

// finish takes the model's last text as the answer.
func (r *Result) finish(text string) {
	text = strings.TrimSpace(text)
	if strings.Contains(text, noDataMarker) {
		r.Answer = strings.TrimSpace(strings.ReplaceAll(text, noDataMarker, ""))
		r.Status = StatusNoData
		return
	}
	r.Answer = text
	if text == "" {
		r.Status = StatusNoAnswer
		return
	}
	r.Status = StatusOK
}

// offered returns the tools of the role; links tells whether the question
// has links the assistant may open.
func (a *Assistant) offered(role domain.Role, links bool) []*tool {
	var out []*tool
	for _, t := range a.tools {
		if (t.money && !role.SeesFinance()) || (t.list && a.lists == nil) || (t.about && a.changes == nil) || (t.link && !links) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// toolDefs describes the tools to the model; readOnly leaves out the ones
// that change the lists.
func toolDefs(offered []*tool, readOnly bool) []llm.Tool {
	defs := make([]llm.Tool, 0, len(offered))
	for _, t := range offered {
		if readOnly && t.mutates {
			continue
		}
		defs = append(defs, t.def)
	}
	return defs
}

// call runs one tool call. A wrong argument or a tool the role does not
// have goes back to the model as an error line it can act on; a failure of
// the data is reported to it plainly too, and kept in the step.
func (a *Assistant) call(ctx context.Context, e *env, offered []*tool, round int, call llm.ToolCall) (step Step) {
	start := a.now()
	step = Step{Round: round, Tool: call.Name, Args: call.Args}
	defer func() { step.Duration = a.now().Sub(start) }()
	var t *tool
	for _, x := range offered {
		if x.def.Name == call.Name {
			t = x
		}
	}
	if t == nil {
		step.Err = "unknown tool"
		step.Result = fmt.Sprintf("Error: there is no tool %q.", call.Name)
		return step
	}
	if t.mutates && e.pageRead {
		step.Err = "the lists are not changed after a page was read"
		step.Result = "Error: the lists cannot be changed in an answer that read a web page. " +
			"Tell the person to ask for the change in a message of its own."
		return step
	}
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	tbl, err := t.run(ctx, e, args)
	if err != nil {
		var ae *errArg
		if errors.As(err, &ae) {
			step.Err = ae.msg
			step.Result = "Error: " + ae.msg + "."
		} else {
			a.log.Warn("assistant: tool failed", "tool", call.Name, "err", err)
			step.Err = err.Error()
			step.Result = "Error: the data could not be read."
		}
		return step
	}
	step.Result, step.Logged = tbl.String(), tbl.logged
	step.Rows, step.Truncated = tbl.rowCount(), tbl.truncated()
	if r := []rune(step.Result); len(r) > maxResultChars {
		step.Result = string(r[:maxResultChars]) + "\n(cut: ask for a shorter range or fewer rows)"
		step.Truncated = true
	}
	return step
}

// newEnv prepares what the tools of one question share.
func (a *Assistant) newEnv(ctx context.Context, req Request) (*env, error) {
	loc := req.Home.Location()
	e := &env{a: a, req: req, home: req.Home, actor: req.Actor, loc: loc, now: a.now().In(loc),
		lang: questionLanguage(req.Question, req.Actor.Lang())}
	e.takeContext(req)
	s, err := a.repos.HomeSettings.Get(ctx, req.Home.ID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		s = domain.DefaultHomeSettings(req.Home.ID)
	case err != nil:
		return nil, err
	}
	e.settings = s
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	return e, nil
}

// ToolNames lists the tools of a role (for the log and the settings).
func (a *Assistant) ToolNames(role domain.Role) []string {
	var out []string
	for _, t := range a.offered(role, a.reader != nil) {
		out = append(out, t.def.Name)
	}
	return out
}

// ArgsJSON renders the arguments of a step for the log.
func (s Step) ArgsJSON() string {
	b, err := json.Marshal(s.Args)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// The retries of one request to the model: a provider's quota per minute
// (429, Gemini's free tier allows a few requests a minute and a question
// takes two or three) waits as long as the provider asks, up to
// maxQuotaWait; a model busy for the moment (503) waits busyWaits.
const (
	maxRetries   = 2
	maxQuotaWait = 45 * time.Second
	quotaWait    = 20 * time.Second
)

var busyWaits = []time.Duration{2 * time.Second, 5 * time.Second}

// chat asks the model, again after a quota or a busy model while the
// question has time for it.
func (a *Assistant) chat(ctx context.Context, req Request, msgs []llm.Message, defs []llm.Tool, res *Result) (*llm.Reply, error) {
	for attempt := 0; ; attempt++ {
		reply, err := req.Model.Chat(ctx, msgs, defs, req.Options)
		if err == nil || attempt >= maxRetries || ctx.Err() != nil {
			return reply, err
		}
		var wait time.Duration
		switch {
		case errors.Is(err, ocr.ErrQuota):
			wait = quotaWait
			if d, ok := llm.RetryAfter(err); ok {
				wait = d + time.Second
			}
			if wait > maxQuotaWait {
				return nil, err
			}
		case errors.Is(err, ocr.ErrUnavailable):
			wait = busyWaits[min(attempt, len(busyWaits)-1)]
		default:
			return nil, err
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			return nil, err
		}
		a.log.Info("assistant: the model asks to wait", "wait", wait, "err", err)
		if serr := a.sleep(ctx, wait); serr != nil {
			return nil, err
		}
		res.Retries++
	}
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
