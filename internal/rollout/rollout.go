// Package rollout moves traffic from an incumbent model to a candidate in
// stages, and rolls back on its own when the candidate looks worse.
//
// Stage 0 is shadow mode: the incumbent serves every request, the candidate
// runs on the side and its answer is compared but never shown. Then canary
// stages (5% -> 25% -> 100% by default) route a stable slice of requests to
// the candidate. During canary a sample of candidate requests is still
// shadowed by the incumbent, so agreement stays measurable.
//
// In production there is no gold answer, so every signal here is a proxy:
//   - bad: the served query is invalid, errors, or finds no files
//   - agreement: the candidate's query finds the same files as the incumbent's
//   - judged disagreements: a sample of requests where the two disagree gets
//     a verdict (an LLM judge or a person in production; the gold answer in
//     the replay) on which side was right
//   - escalation: how often the cascade falls back to the big model
//   - latency
//
// Thresholds are product decisions; DefaultConfig is a starting point.
package rollout

import (
	"fmt"
	"hash/fnv"
	"sort"
	"sync"
)

// Config holds the stages and the promotion and rollback thresholds.
type Config struct {
	Stages []int // traffic percent per stage; 0 means shadow only
	// Promote after this many candidate observations at a stage with every
	// check passing.
	PromoteAfter int
	// Checks look at the last Window observations of each arm, and only once
	// there are at least MinSamples, so one bad request can't roll back.
	Window, MinSamples int
	MaxBadGap          float64 // candidate bad rate minus incumbent bad rate
	// MinAgreement only raises an alert. Disagreeing with the incumbent is
	// not the same as being wrong: a better candidate disagrees more. The
	// first version rolled back on it and pulled a candidate that was 15
	// points more accurate (notes/week-07.md).
	MinAgreement float64
	// Rollback (or, in shadow, no promotion) when, among at least MinJudged
	// judged disagreements, the candidate wins less than MinWinShare of the
	// ones either side won.
	MinJudged     int
	MinWinShare   float64
	MaxEscalation float64 // above this the small model isn't paying for itself
	MaxP95Ms      float64 // candidate latency SLO
	ShadowSample  float64 // share of canary candidate requests also sent to the incumbent
}

// DefaultConfig is the starting point; notes/week-07.md says why.
var DefaultConfig = Config{
	Stages:        []int{0, 5, 25, 100},
	PromoteAfter:  100,
	Window:        200,
	MinSamples:    50,
	MaxBadGap:     0.03,
	MinAgreement:  0.80,
	MinJudged:     20,
	MinWinShare:   0.5,
	MaxEscalation: 0.30,
	MaxP95Ms:      1500,
	ShadowSample:  0.10,
}

// Outcome is one observed request.
type Outcome struct {
	Candidate bool    // which arm served (in shadow: the shadow run)
	Bad       bool    // invalid, error or no files
	Escalated bool    // candidate only: the cascade used the big model
	Ms        float64 // latency of this arm
	// Agree is set when both arms answered the same request.
	Agree *bool
	// Verdict is set when a disagreement was judged: VerdictCandidate,
	// VerdictIncumbent or VerdictNeither.
	Verdict string
}

const (
	VerdictCandidate = "candidate"
	VerdictIncumbent = "incumbent"
	VerdictNeither   = "neither"
)

// Event is a stage change or a held promotion, for the timeline.
type Event struct {
	Request int    `json:"request"` // how many requests had been observed
	Kind    string `json:"kind"`    // promote, hold, rollback, alert
	From    int    `json:"from"`
	To      int    `json:"to"`
	Why     string `json:"why"`
}

// Controller is safe for concurrent use.
type Controller struct {
	cfg Config

	mu         sync.Mutex
	stage      int
	rolledBack bool
	atStage    int // candidate observations at the current stage
	seen       int
	cand, inc  []Outcome // most recent first is not needed; we keep a tail
	agree      []bool
	verdicts   []string
	events     []Event
	holdWhy    string
	alerted    bool // agreement alert already raised at this stage
}

func New(cfg Config) *Controller { return &Controller{cfg: cfg} }

// Percent is the share of traffic the candidate serves now.
func (c *Controller) Percent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.percent()
}

func (c *Controller) percent() int {
	if c.rolledBack {
		return 0
	}
	return c.cfg.Stages[c.stage]
}

// Shadow reports whether the controller is in shadow mode (and not rolled back).
func (c *Controller) Shadow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.rolledBack && c.cfg.Stages[c.stage] == 0
}

// RolledBack reports whether the candidate was pulled.
func (c *Controller) RolledBack() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rolledBack
}

// bucket maps a key to 0..99. The same key always lands in the same bucket,
// so a user doesn't flip between models from one request to the next.
func bucket(key string) int {
	h := fnv.New32a()
	h.Write([]byte(key))
	return int(h.Sum32() % 100)
}

// UseCandidate decides which arm serves a request.
func (c *Controller) UseCandidate(key string) bool {
	return bucket(key) < c.Percent()
}

// ShadowCanary decides whether a canary request served by the candidate is
// also sent to the incumbent for comparison.
func (c *Controller) ShadowCanary(key string) bool {
	return float64(bucket("shadow:"+key)) < c.cfg.ShadowSample*100
}

func push[T any](s []T, v T, n int) []T {
	s = append(s, v)
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return s
}

// Observe records an outcome and promotes or rolls back if a check says so.
// It returns the event, if one happened.
func (c *Controller) Observe(o Outcome) *Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen++
	if o.Agree != nil {
		c.agree = push(c.agree, *o.Agree, c.cfg.Window)
	}
	if o.Verdict != "" {
		c.verdicts = push(c.verdicts, o.Verdict, c.cfg.Window)
	}
	if !o.Candidate {
		c.inc = push(c.inc, o, c.cfg.Window)
		return nil
	}
	c.cand = push(c.cand, o, c.cfg.Window)
	if c.rolledBack {
		return nil
	}
	c.atStage++
	failed := c.failing()
	cur := c.cfg.Stages[c.stage]
	if ag, ok := c.agreement(); ok && ag < c.cfg.MinAgreement && !c.alerted && failed == "" {
		c.alerted = true
		return c.event("alert", cur, cur, fmt.Sprintf("agreement with incumbent %.1f%% < %.0f%%: check the judged disagreements", 100*ag, 100*c.cfg.MinAgreement))
	}
	switch {
	case failed != "" && cur > 0:
		c.rolledBack = true
		return c.event("rollback", cur, 0, failed)
	case failed != "":
		// In shadow nothing is served, so there is nothing to roll back:
		// the candidate just doesn't get promoted.
		if failed != c.holdWhy && c.atStage >= c.cfg.PromoteAfter {
			c.holdWhy = failed
			return c.event("hold", 0, 0, failed)
		}
	case c.atStage >= c.cfg.PromoteAfter && c.stage+1 < len(c.cfg.Stages) && c.enoughEvidence():
		c.stage++
		c.atStage = 0
		c.holdWhy = ""
		c.alerted = false
		// Start the new stage with fresh windows, so a check is judged on
		// this stage's traffic. Verdicts carry over: they are scarce.
		c.cand, c.inc, c.agree = nil, nil, nil
		return c.event("promote", cur, c.cfg.Stages[c.stage], "all checks passed")
	}
	return nil
}

func (c *Controller) event(kind string, from, to int, why string) *Event {
	e := Event{Request: c.seen, Kind: kind, From: from, To: to, Why: why}
	c.events = append(c.events, e)
	return &e
}

// enoughEvidence holds a promotion while agreement is low and too few
// disagreements have been judged to say who is right.
func (c *Controller) enoughEvidence() bool {
	ag, ok := c.agreement()
	if !ok || ag >= c.cfg.MinAgreement {
		return true
	}
	judged := 0
	for _, v := range c.verdicts {
		if v != VerdictNeither {
			judged++
		}
	}
	return judged >= c.cfg.MinJudged
}

func (c *Controller) agreement() (float64, bool) {
	if len(c.agree) < c.cfg.MinSamples {
		return 0, false
	}
	n := 0
	for _, a := range c.agree {
		if a {
			n++
		}
	}
	return float64(n) / float64(len(c.agree)), true
}

// failing returns the first check that fails, or "".
func (c *Controller) failing() string {
	if len(c.cand) < c.cfg.MinSamples {
		return ""
	}
	candBad, esc := rate(c.cand, func(o Outcome) bool { return o.Bad }), rate(c.cand, func(o Outcome) bool { return o.Escalated })
	if len(c.inc) >= c.cfg.MinSamples {
		incBad := rate(c.inc, func(o Outcome) bool { return o.Bad })
		if candBad-incBad > c.cfg.MaxBadGap {
			return fmt.Sprintf("bad rate %.1f%% vs incumbent %.1f%%", 100*candBad, 100*incBad)
		}
	}
	var won, lost int
	for _, v := range c.verdicts {
		switch v {
		case VerdictCandidate:
			won++
		case VerdictIncumbent:
			lost++
		}
	}
	if won+lost >= c.cfg.MinJudged {
		if share := float64(won) / float64(won+lost); share < c.cfg.MinWinShare {
			return fmt.Sprintf("candidate won %d of %d judged disagreements (%.0f%%)", won, won+lost, 100*share)
		}
	}
	if esc > c.cfg.MaxEscalation {
		return fmt.Sprintf("escalation rate %.1f%% > %.0f%%", 100*esc, 100*c.cfg.MaxEscalation)
	}
	if p := p95(c.cand); p > c.cfg.MaxP95Ms {
		return fmt.Sprintf("p95 latency %.0f ms > %.0f ms", p, c.cfg.MaxP95Ms)
	}
	return ""
}

func rate(s []Outcome, f func(Outcome) bool) float64 {
	if len(s) == 0 {
		return 0
	}
	n := 0
	for _, o := range s {
		if f(o) {
			n++
		}
	}
	return float64(n) / float64(len(s))
}

func p95(s []Outcome) float64 {
	if len(s) == 0 {
		return 0
	}
	ms := make([]float64, len(s))
	for i, o := range s {
		ms[i] = o.Ms
	}
	sort.Float64s(ms)
	return ms[(len(ms)*95)/100]
}

// Events returns the timeline so far.
func (c *Controller) Events() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.events...)
}
