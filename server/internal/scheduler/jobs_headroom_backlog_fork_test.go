package scheduler

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/service"
)

func TestHeadroomBacklogPullJobRegisters(t *testing.T) {
	job := HeadroomBacklogPullJob(service.HeadroomBacklogPull{Label: "quota-harvest", DryRun: true})
	if err := NewManager(nil, Options{}).Register(job); err != nil {
		t.Fatalf("register: %v", err)
	}
	// A zero cap returns before any database access.
	out, err := job.Handler(context.Background(), HandlerInput{})
	if err != nil || out.RowsAffected != 0 || out.Result["dry_run"] != true {
		t.Fatalf("result = %+v, %v", out, err)
	}
}
