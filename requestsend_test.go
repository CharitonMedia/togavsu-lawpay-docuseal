package lawpaydocuseal

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRequestSendDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller, disconnect := context.WithCancel(t.Context())
		ctx, cancel := requestSendContext(caller)
		defer cancel()
		disconnect()
		if ctx.Err() != nil {
			t.Fatal("the caller's disconnect stopped a committed send")
		}
		start := time.Now()
		<-ctx.Done()
		if ctx.Err() != context.DeadlineExceeded || time.Since(start) != sendTimeoutLimit {
			t.Fatalf("send stopped after %v with %v", time.Since(start), ctx.Err())
		}
	})
}

func TestMarkRequestSentLostSQLResponse(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "rolled back"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn := &lostSendResult{committed: committed, disconnect: cancel}
			db := sql.OpenDB(conn)
			t.Cleanup(func() { _ = db.Close() })
			s := New(Config{DB: db})
			sent, err := s.markRequestSent(ctx, "synthetic-request", s.now(), time.Time{}, ReminderInput{})
			if sent != committed || (err == nil) != committed {
				t.Fatalf("write committed=%t, got sent=%t, err=%v", committed, sent, err)
			}
		})
	}
}

func TestMarkRequestSentLostWriteAndVerification(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &lostSendResult{committed: true, readErr: io.ErrUnexpectedEOF, disconnect: cancel}
	db := sql.OpenDB(conn)
	t.Cleanup(func() { _ = db.Close() })
	s := New(Config{DB: db})

	const id = "synthetic-request"
	sent, err := s.markRequestSent(ctx, id, s.now(), time.Time{}, ReminderInput{})
	if sent || !errors.Is(err, errSendOutcomeUnknown) {
		t.Fatalf("committed write with lost verification: sent=%t, err=%v", sent, err)
	}
	resp := httptest.NewRecorder()
	s.writeErr(resp, unknownRequestSend(true, id))
	if resp.Code != http.StatusBadGateway || !strings.Contains(resp.Body.String(), "send_outcome_unknown") ||
		!strings.Contains(resp.Body.String(), "same request body and Idempotency-Key") ||
		!strings.Contains(resp.Body.String(), id) {
		t.Fatalf("unknown outcome response: %d %s", resp.Code, resp.Body)
	}
}

// lostSendResult simulates a connection loss after the final state write. The
// next query can read the stored state on a new connection.
type lostSendResult struct {
	committed  bool
	readErr    error
	disconnect context.CancelFunc
}

func (c *lostSendResult) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *lostSendResult) Driver() driver.Driver                        { return nil }
func (c *lostSendResult) Close() error                                 { return nil }
func (c *lostSendResult) Begin() (driver.Tx, error)                    { return nil, errors.ErrUnsupported }
func (c *lostSendResult) Prepare(string) (driver.Stmt, error)          { return nil, errors.ErrUnsupported }

func (c *lostSendResult) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(query, "SET state = 'sent'") {
		return nil, errors.New("unexpected write")
	}
	c.disconnect()
	return nil, io.ErrUnexpectedEOF
}

func (c *lostSendResult) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "SELECT sent_at IS NOT NULL") {
		return nil, errors.New("unexpected read")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.readErr != nil {
		return nil, c.readErr
	}
	return &sentResultRow{sent: c.committed}, nil
}

type sentResultRow struct{ sent, read bool }

func (r *sentResultRow) Columns() []string { return []string{"sent"} }
func (r *sentResultRow) Close() error      { return nil }
func (r *sentResultRow) Next(values []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	values[0] = r.sent
	return nil
}
