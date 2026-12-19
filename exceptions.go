package lawpaydocuseal

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"
)

// Exception is an open or resolved signing exception.
type Exception struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	Title          string     `json:"title"`
	MatterID       string     `json:"matter_id,omitempty"`
	SigningID      string     `json:"signing_id,omitempty"`
	TransactionID  string     `json:"transaction_id,omitempty"`
	Detail         string     `json:"detail"`
	Status         string     `json:"status"`
	ResolutionNote string     `json:"resolution_note,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	ResolvedAt     *time.Time `json:"resolved_at,omitempty"`
}

// visibility caches the viewer's matter reads for one request.
type visibility struct {
	s    *Server
	v    viewer
	seen map[string]bool
}

func (s *Server) visible(v viewer) *visibility {
	return &visibility{s: s, v: v, seen: map[string]bool{}}
}

func (vis *visibility) ok(ctx context.Context, matter string) bool {
	if matter == "" {
		return vis.v.firm()
	}
	if ok, done := vis.seen[matter]; done {
		return ok
	}
	ok := vis.s.canSee(ctx, vis.v, matter)
	vis.seen[matter] = ok
	return ok
}

// Exceptions lists signing exceptions by kind and status (open by default) for the firm's
// attorneys, staff and admins.
func (s *Server) Exceptions(ctx context.Context, v viewer, kind, status string) ([]Exception, error) {
	if !v.firm() {
		return nil, errForbidden
	}
	if status == "" {
		status = "open"
	}
	q := `SELECT id, kind, COALESCE(matter_id, ''), COALESCE(signing_id, ''), transaction_id, detail, status, resolution_note,
		created_at, resolved_at FROM exceptions WHERE status = $1 AND kind = ANY($2)`
	// Payment exception rows from before 2.0.0 stay as history and are never listed.
	kinds := signingKinds
	if kind != "" {
		kinds = nil
		for _, k := range signingKinds {
			if k == kind {
				kinds = []string{kind}
			}
		}
	}
	args := []any{status, kinds}
	rows, err := s.c.DB.QueryContext(ctx, q+` ORDER BY created_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	vis := s.visible(v)
	out := []Exception{}
	for rows.Next() {
		var e Exception
		var resolved sql.NullTime
		if err := rows.Scan(&e.ID, &e.Kind, &e.MatterID, &e.SigningID, &e.TransactionID, &e.Detail,
			&e.Status, &e.ResolutionNote, &e.CreatedAt, &resolved); err != nil {
			return nil, err
		}
		e.Title, e.CreatedAt = exceptionTitle(e.Kind), e.CreatedAt.UTC()
		if resolved.Valid {
			t := resolved.Time.UTC()
			e.ResolvedAt = &t
		}
		if e.MatterID == "" || vis.ok(ctx, e.MatterID) {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

// Resolve closes an exception; the note is required. Attorneys, staff and admins resolve.
func (s *Server) Resolve(ctx context.Context, v viewer, id, note string) error {
	if !v.firm() {
		return errForbidden
	}
	if strings.TrimSpace(note) == "" {
		return &appError{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Message: "Add a note saying how it was resolved.", Fields: []string{"note"}}
	}
	return s.resolve(ctx, id, v.UserID, strings.TrimSpace(note))
}

// resolve closes an open signing exception with a note.
func (s *Server) resolve(ctx context.Context, id, by, note string) error {
	res, err := s.c.DB.ExecContext(ctx, `UPDATE exceptions SET status = 'resolved', resolved_by = $2, resolved_at = $3, resolution_note = $4
		WHERE id = $1 AND status = 'open' AND kind = ANY($5)`, id, by, s.now(), note, signingKinds)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == noRows {
		return errNotFound
	}
	return nil
}

// AwaitingCount counts agreements awaiting a signature (sent and client_signed) on
// matters the viewer can see, by state.
func (s *Server) AwaitingCount(ctx context.Context, v viewer) (map[string]int, error) {
	if !v.staff() {
		return nil, errNotFound
	}
	gs, err := s.signings(ctx, `state IN ('sent', 'client_signed')`)
	if err != nil {
		return nil, err
	}
	vis := s.visible(v)
	out := map[string]int{"sent": zero, "client_signed": zero}
	for _, g := range gs {
		if vis.ok(ctx, g.MatterID) {
			out[g.State]++
		}
	}
	return out, nil
}
