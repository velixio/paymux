package connectors

import (
	"testing"

	"github.com/velixio/paymux/internal/jobs"
)

// A run that outlives the job lease would be taken by a second worker while the
// first still works.
func TestBackfillTimeoutIsUnderTheJobLease(t *testing.T) {
	if backfillTimeout >= jobs.DefaultLease {
		t.Fatalf("backfill timeout %v is not under the job lease %v", backfillTimeout, jobs.DefaultLease)
	}
}
