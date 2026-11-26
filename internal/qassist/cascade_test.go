package qassist

import (
	"context"
	"errors"
	"testing"
)

type fake struct {
	name string
	ans  Answer
	err  error
	n    int
}

func (f *fake) Name() string { return f.name }
func (f *fake) Translate(ctx context.Context, text string) (Answer, error) {
	f.n++
	a := f.ans
	a.Model = f.name
	return a, f.err
}

func search(n int) SearchFunc {
	return func(ctx context.Context, q string) (int, error) { return n, nil }
}

func TestCascade(t *testing.T) {
	good := Answer{Query: "sym:Execute repo:^cobra$", MinLogprob: -0.01, HasLogprobs: true}
	cases := []struct {
		name     string
		small    Answer
		smallErr error
		files    int
		reason   string
	}{
		{"confident, finds files: keep", good, nil, 3, KeptSmall},
		{"invalid query", Answer{Query: `"func (c"`}, nil, 3, ReasonInvalid},
		{"model error", Answer{}, errors.New("boom"), 3, ReasonError},
		{"unsure token", Answer{Query: good.Query, MinLogprob: -2.5, HasLogprobs: true}, nil, 3, ReasonUnsure},
		{"no files", good, nil, 0, ReasonNoFiles},
	}
	for _, c := range cases {
		small := &fake{name: "small", ans: c.small, err: c.smallErr}
		big := &fake{name: "big", ans: Answer{Query: "sym:Execute"}}
		cas := &Cascade{Small: small, Big: big, Policy: DefaultPolicy, Search: search(c.files)}
		r, err := cas.Translate(context.Background(), "find Execute in cobra")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if r.Reason != c.reason || r.Escalated != (c.reason != KeptSmall) {
			t.Errorf("%s: reason %q escalated %v", c.name, r.Reason, r.Escalated)
		}
		wantModel := "small"
		if c.reason != KeptSmall {
			wantModel = "big"
		}
		if r.Answer.Model != wantModel || (big.n == 1) != (c.reason != KeptSmall) {
			t.Errorf("%s: served %s, big called %d times", c.name, r.Answer.Model, big.n)
		}
	}
}

func TestCascadeServesSmallWhenBigFails(t *testing.T) {
	small := &fake{name: "small", ans: Answer{Query: "sym:X", MinLogprob: -3, HasLogprobs: true}}
	big := &fake{name: "big", err: errors.New("down")}
	r, err := (&Cascade{Small: small, Big: big, Policy: DefaultPolicy, Search: search(2)}).Translate(context.Background(), "x")
	if err != nil || r.Answer.Model != "small" {
		t.Fatalf("an unsure but valid answer beats nothing: got %+v, %v", r, err)
	}
	small.ans = Answer{Query: `"broken(`}
	if _, err := (&Cascade{Small: small, Big: big, Policy: DefaultPolicy}).Translate(context.Background(), "x"); err == nil {
		t.Fatal("an invalid query must not be served")
	}
}
