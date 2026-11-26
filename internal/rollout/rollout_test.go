package rollout

import (
	"fmt"
	"testing"
)

func cfg() Config {
	c := DefaultConfig
	c.PromoteAfter, c.Window, c.MinSamples = 20, 40, 10
	return c
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func TestHealthyCandidateIsPromotedToFull(t *testing.T) {
	c := New(cfg())
	for i := 0; i < 400 && c.Percent() < 100; i++ {
		c.Observe(Outcome{Candidate: false, Ms: 100})
		c.Observe(Outcome{Candidate: true, Ms: 50, Agree: yes()})
	}
	if c.Percent() != 100 || c.RolledBack() {
		t.Fatalf("percent=%d rolledBack=%v events=%v", c.Percent(), c.RolledBack(), c.Events())
	}
	if n := len(c.Events()); n != 3 {
		t.Errorf("want 3 promotions, got %v", c.Events())
	}
}

func TestCandidateLosingJudgedDisagreementsIsHeldInShadow(t *testing.T) {
	c := New(cfg())
	for i := 0; i < 100; i++ {
		o := Outcome{Candidate: true, Ms: 50, Agree: yes()}
		if i%2 == 0 {
			o.Agree, o.Verdict = no(), VerdictIncumbent
		}
		c.Observe(o)
	}
	if c.Percent() != 0 || !c.Shadow() {
		t.Fatalf("a candidate that loses its disagreements must stay in shadow, events=%v", c.Events())
	}
	var kinds []string
	for _, e := range c.Events() {
		kinds = append(kinds, e.Kind)
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != "hold" {
		t.Errorf("want a hold event, got %v", c.Events())
	}
}

func TestBetterCandidateThatDisagreesIsPromoted(t *testing.T) {
	// Disagrees 40% of the time but wins those disagreements: an alert, not
	// a rollback.
	c := New(cfg())
	for i := 0; i < 600 && c.Percent() < 100; i++ {
		c.Observe(Outcome{Candidate: false})
		o := Outcome{Candidate: true, Agree: yes()}
		if i%5 < 2 {
			o.Agree, o.Verdict = no(), VerdictCandidate
		}
		c.Observe(o)
	}
	if c.Percent() != 100 {
		t.Fatalf("percent %d, events %v", c.Percent(), c.Events())
	}
	alert := false
	for _, e := range c.Events() {
		alert = alert || e.Kind == "alert"
	}
	if !alert {
		t.Error("low agreement should still raise an alert")
	}
}

func TestCanaryRollsBackOnBadRate(t *testing.T) {
	c := New(cfg())
	for c.Percent() == 0 {
		c.Observe(Outcome{Candidate: false})
		c.Observe(Outcome{Candidate: true, Agree: yes()})
	}
	for i := 0; i < 100 && !c.RolledBack(); i++ {
		c.Observe(Outcome{Candidate: false})
		c.Observe(Outcome{Candidate: true, Bad: i%5 == 0}) // 20% bad vs 0%
	}
	if !c.RolledBack() || c.Percent() != 0 {
		t.Fatalf("want rollback, events=%v", c.Events())
	}
	last := c.Events()[len(c.Events())-1]
	if last.Kind != "rollback" || last.From != 5 {
		t.Errorf("last event %+v", last)
	}
}

func TestBucketsAreStableAndProportional(t *testing.T) {
	c := New(Config{Stages: []int{25}})
	in := 0
	for i := 0; i < 10000; i++ {
		k := fmt.Sprint("user-", i)
		if c.UseCandidate(k) != c.UseCandidate(k) {
			t.Fatal("same key, different arm")
		}
		if c.UseCandidate(k) {
			in++
		}
	}
	if in < 2300 || in > 2700 {
		t.Errorf("25%% stage routed %d of 10000", in)
	}
}
