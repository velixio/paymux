package connectors

import (
	"testing"

	"github.com/velixio/paymux/internal/jobs"
)

// A run that outlives the job lease would be taken by a second worker while the
// first still works.
func TestBackfillTimeoutIsUnderTheJobLease(t *testing.T) {
	if backfillJobTimeout >= jobs.DefaultLease {
		t.Fatalf("backfill job timeout %v is not under the job lease %v", backfillJobTimeout, jobs.DefaultLease)
	}
	if backfillTimeout > backfillJobTimeout {
		t.Fatalf("per-account timeout %v exceeds the job's %v", backfillTimeout, backfillJobTimeout)
	}
}
