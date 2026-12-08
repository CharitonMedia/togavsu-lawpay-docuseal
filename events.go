package lawpaydocuseal

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Core webhook headers.
const (
	SignatureHeader = "X-Togavsu-Signature"
	TimestampHeader = "X-Togavsu-Timestamp"
)

var errSignature = errors.New("lawpay-docuseal: bad core webhook signature")

// VerifyCoreWebhook checks the core's HMAC-SHA256 signature on an event delivery. It
// accepts the form the core's Go delivery writes, "t=<unix>,v1=<hex>" over t + "." + body,
// and the contract's form, "sha256=<hex>" over the body with the time in
// X-Togavsu-Timestamp. Either way the time must be within skew of now.
func VerifyCoreWebhook(secret, header, timestamp string, body []byte, now time.Time, skew time.Duration) error {
	if secret == "" || header == "" {
		return errSignature
	}
	var ts, sig string
	var signed []byte
	if strings.HasPrefix(header, "sha256=") {
		ts, sig = timestamp, strings.TrimPrefix(header, "sha256=")
		signed = body
	} else {
		for _, part := range strings.Split(header, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
			switch k {
			case "t":
				ts = v
			case "v1":
				sig = v
			}
		}
		signed = append([]byte(ts+"."), body...)
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errSignature
	}
	if d := now.Sub(time.Unix(unix, 0)); d > skew || d < -skew {
		return errSignature
	}
	want, err := hex.DecodeString(sig)
	if err != nil {
		return errSignature
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(signed)
	if !hmac.Equal(mac.Sum(nil), want) {
		return errSignature
	}
	return nil
}

// Event is one core event delivery.
type Event struct {
	ID                          string          `json:"id"`
	Action                      string          `json:"action"`
	RecordType                  string          `json:"record_type"`
	RecordID                    string          `json:"record_id"`
	MatterID                    string          `json:"matter_id"`
	OccurredAt                  string          `json:"occurred_at"`
	Module                      string          `json:"module"`
	BackgroundFileAuthorization json.RawMessage `json:"background_file_authorization"`
	Data                        json.RawMessage `json:"data"`
}

// events receives the core's signed event deliveries. Each event id is handled once;
// a handler error answers 500 and forgets the id so the core's retry handles it again.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	skew := time.Duration(s.c.SkewSeconds) * second
	if err := VerifyCoreWebhook(s.c.WebhookSecret, r.Header.Get(SignatureHeader), r.Header.Get(TimestampHeader), body, s.now(), skew); err != nil {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	var ev Event
	if err := json.Unmarshal(body, &ev); err != nil || ev.ID == "" {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	res, err := s.c.DB.ExecContext(r.Context(), `INSERT INTO received_events (event_id, action, record_id, received_at)
		VALUES ($1, $2, $3, $4) ON CONFLICT (event_id) DO NOTHING`, ev.ID, ev.Action, ev.RecordID, s.now())
	if err != nil {
		http.Error(w, "not stored", http.StatusInternalServerError)
		return
	}
	if n, _ := res.RowsAffected(); n == noRows {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.handleEvent(r.Context(), ev); err != nil {
		s.c.Logf("lawpay-docuseal: event %s (%s) failed: %v", ev.ID, ev.Action, err)
		_, _ = s.c.DB.ExecContext(context.WithoutCancel(r.Context()), `DELETE FROM received_events WHERE event_id = $1`, ev.ID)
		http.Error(w, "not handled", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleEvent handles one verified event. The module subscribes to fee agreement changes
// and to the background file grant. The core checks that grant on each upload of the
// signed PDF and the delivery carries no secret, so neither needs work beyond being
// stored once in received_events, as every delivery is.
func (s *Server) handleEvent(context.Context, Event) error { return nil }
