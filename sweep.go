package lawpaydocuseal

import (
	"context"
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
// isn't stored yet (MOD-PAY-46).
func (s *Server) Sweep(ctx context.Context) (Settings, error) {
	st, err := s.settings(ctx)
	if err != nil {
		return st, err
	}
	if !st.DocuSealReady() {
		return st, nil
	}
	return st, s.sweepPDFs(ctx, st)
}
