package lawpaydocuseal

import (
	"context"
	"errors"
	"time"
)

// Run sweeps every reconcile_interval_minutes until ctx ends. The interval is read again
// before each wait, so a settings change takes effect on the next sweep.
func (s *Server) Run(ctx context.Context) {
	for {
		st, err := s.Sweep(ctx)
		if err != nil {
			s.c.Logf("lawpay-docuseal: sweep: %v", err)
		}
		wait := time.Duration(st.SweepMinutes) * minute
		if wait <= zero {
			// The settings read failed: wait the setting's own default.
			wait = time.Duration(atoi(settingDefault("reconcile_interval_minutes"))) * minute
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Sweep is one pass: it retries the signed PDF of each executed fee agreement whose PDF
// isn't stored yet (MOD-PAY-46), and for signing any document it sends the reminders that
// are due (MOD-SIG-06), files executed documents still waiting to be filed, and pushes
// signature.request.v1 events the core hasn't taken.
func (s *Server) Sweep(ctx context.Context) (Settings, error) {
	sendErr := s.sweepRequestSends(ctx)
	st, err := s.settings(ctx)
	errs := []error{sendErr, s.sweepInitialDeliveries(ctx, st)}
	if err != nil {
		return st, errors.Join(append(errs, err)...)
	}
	if st.DocuSealReady() {
		errs = append(errs, s.sweepPDFs(ctx, st))
	}
	if st.DocumentsReady() {
		errs = append(errs, s.sweepReminders(ctx, st), s.sweepDocuments(ctx, st), s.sweepOutbox(ctx, st.RetryLimit))
	}
	return st, errors.Join(errs...)
}
