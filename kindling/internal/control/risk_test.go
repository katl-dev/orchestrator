package control

import (
	"context"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func verdict(outcome, head string) ledger.Attempt {
	return decidetest.ReviewRow(config.RoleRiskJudge, outcome, head)
}

func riskFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f := newFixture(t)
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	two := config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleRiskJudge] = two
	f.s.config().Roles[config.RoleReviewer] = two
	f.s.config().Roles[config.RoleRiskyReviewer] = two
	f.s.config().Risk = config.Risk{Paths: []string{"risky/"}, Label: "risk"}
	h := &scriptedReviewer{results: results}
	f.fakeDelivery(h)
	f.approvedPR(write(t, "file.txt"))
	f.clearReviews()
	return f, h
}

func (f *fixture) judgeRisk() {
	f.t.Helper()
	requireNext(f.t, f, decide.ActJudgeRisk)
	o, err := f.s.reader.Read(context.Background(), 7)
	if err == nil {
		err = f.s.perform(f.s.jobs.Risk, o)(context.Background(), jobOf(o))
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

const (
	riskyVerdict    = `{"verdict":"risky","category":"trust","path":"file.txt","reason":"It could skip a review. Ask @maintainer."}`
	ordinaryVerdict = `{"verdict":"ordinary","category":"","path":"","reason":"Only wording."}`
)

func TestOrdinaryVerdictGetsTheOrdinaryReviewer(t *testing.T) {
	f, h := riskFixture(t, ordinaryVerdict)
	f.judgeRisk()
	requireNext(t, f, decide.ActReview)
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.ReviewRole() != config.RoleReviewer {
		t.Errorf("role = %s, want the ordinary reviewer", o.ReviewRole())
	}
	if len(h.specs) != 1 || h.specs[0].Web || string(h.specs[0].ResultSchema) != string(risk.Schema) {
		t.Errorf("judge ran %d times, want once with its own schema and no web tools", len(h.specs))
	}
}
