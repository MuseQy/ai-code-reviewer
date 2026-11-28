package service_test

import (
	"context"
	"errors"
	"io"
	"log"
	"testing"

	"ai-code-reviewer/internal/fixture"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/internal/testutil"
)

type deliveryRepoStub struct {
	*testutil.Repository
	submits  int
	finds    int
	err      error
	previous model.Review
	findErr  error
}

func (r *deliveryRepoStub) SubmitDelivery(_ context.Context, task model.Review, _ string) (model.Review, error) {
	r.submits++
	return task, r.err
}
func (r *deliveryRepoStub) FindDelivery(context.Context, string, string) (model.Review, error) {
	r.finds++
	return r.previous, r.findErr
}

type gateStub struct {
	acquired        bool
	err             error
	calls, releases int
}

func (g *gateStub) Acquire(context.Context, string, string) (bool, error) {
	g.calls++
	return g.acquired, g.err
}
func (g *gateStub) Release(context.Context, string, string) error { g.releases++; return nil }

func deliveryInput() model.ReviewInput {
	return model.ReviewInput{Source: &model.GitHubSource{DeliveryID: "unit-delivery", Event: "push", Repo: "acme/demo", Ref: "refs/heads/main", BaseSHA: fixture.BaseSHA, HeadSHA: fixture.HeadSHA}}
}

func TestIdempotencyFailureDecisions(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		acquired                             bool
		lockErr, submitErr, findErr, wantErr error
		submits, finds, releases             int
	}{
		{name: "winner commits and releases", acquired: true, submits: 1, releases: 1},
		{name: "database failure releases", acquired: true, submitErr: model.ErrPersistence, wantErr: model.ErrPersistence, submits: 1, releases: 1},
		{name: "busy uncommitted is not acknowledged", findErr: model.ErrNotFound, wantErr: model.ErrDeliveryInProgress, finds: 1},
		{name: "busy committed replays", finds: 1},
		{name: "busy different payload conflicts", findErr: model.ErrDeliveryConflict, wantErr: model.ErrDeliveryConflict, finds: 1},
		{name: "redis timeout uses durable dedupe", lockErr: context.DeadlineExceeded, submits: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &deliveryRepoStub{Repository: testutil.NewRepository(), err: tc.submitErr, findErr: tc.findErr, previous: model.Review{ID: "existing", Replayed: true}}
			g := &gateStub{acquired: tc.acquired, err: tc.lockErr}
			s := service.NewIdempotent(r, g, log.New(io.Discard, "", 0))
			got, err := s.Create(t.Context(), deliveryInput())
			if !errors.Is(err, tc.wantErr) || r.submits != tc.submits || r.finds != tc.finds || g.releases != tc.releases {
				t.Fatalf("got=%+v err=%v submits=%d finds=%d releases=%d", got, err, r.submits, r.finds, g.releases)
			}
			if tc.finds == 1 && tc.wantErr == nil && (!got.Replayed || got.ID != "existing") {
				t.Fatal("did not return original task")
			}
		})
	}
}

func TestInvalidAndManualInputsDoNotTouchRedis(t *testing.T) {
	r := &deliveryRepoStub{Repository: testutil.NewRepository()}
	g := &gateStub{acquired: true}
	s := service.NewIdempotent(r, g, log.New(io.Discard, "", 0))
	input := deliveryInput()
	input.Source.HeadSHA = "invalid"
	if _, err := s.Create(t.Context(), input); !errors.Is(err, model.ErrInvalidInput) {
		t.Fatal(err)
	}
	a, err := s.Create(t.Context(), model.ReviewInput{Code: "package demo"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(t.Context(), model.ReviewInput{Code: "package demo"})
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID || g.calls != 0 || r.submits != 0 {
		t.Fatal("manual requests unexpectedly deduplicated or touched Redis")
	}
}
