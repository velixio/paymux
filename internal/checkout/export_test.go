package checkout

import "time"

// SetCaptureConfirmWaits replaces the pauses of awaitCapture for a test and
// returns the function that restores them.
func SetCaptureConfirmWaits(waits []time.Duration) func() {
	old := captureConfirmWaits
	captureConfirmWaits = waits
	return func() { captureConfirmWaits = old }
}
