package lawpaydocuseal

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

// A delivery may reach mail or texting even if the reply is lost. Claim each
// channel before calling it. Recovery can send the unstarted channels and report
// an interrupted attempt as unknown without sending the same link twice.
type requestDelivery struct {
	db                 requestDB
	ctx                context.Context
	id, request        string
	signer, purpose    string
	started            map[string]bool
	notes              []string
	delivered, pending bool
	err                error
}

func (d *requestDelivery) start(channel string) bool {
	if d.err != nil {
		return false
	}
	id := d.id + "-" + channel
	res, err := d.db.ExecContext(d.ctx, `INSERT INTO signer_deliveries
		(id, signer_id, request_id, channel, purpose, status, code, at)
		SELECT $1, sg.id, g.id, $4, $5, 'failed', 'delivery_attempting', clock_timestamp()
		FROM signers sg JOIN document_requests g ON g.id = sg.request_id
		WHERE sg.id = $2 AND g.id = $3 AND sg.status = 'sent' AND g.state = 'sent'
		ON CONFLICT (id) DO NOTHING`, id, d.signer, d.request, channel, d.purpose)
	if err != nil {
		d.err = err
		return false
	}
	n, err := res.RowsAffected()
	if err != nil {
		d.err = err
		return false
	}
	if n == oneRow {
		d.started[channel] = true
		return true
	}
	d.read(channel)
	return false
}

func (d *requestDelivery) record(channel, status, code, detail string) {
	if d.err != nil {
		return
	}
	_, err := d.db.ExecContext(d.ctx, `INSERT INTO signer_deliveries
		(id, signer_id, request_id, channel, purpose, status, code, detail, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, clock_timestamp())
		ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, code = EXCLUDED.code, detail = EXCLUDED.detail
		WHERE signer_deliveries.code = 'delivery_attempting' AND $9`,
		d.id+"-"+channel, d.signer, d.request, channel, d.purpose, status, code, detail, d.started[channel])
	if err != nil {
		d.err = err
		return
	}
	d.read(channel)
}

func (d *requestDelivery) read(channel string) {
	id := d.id + "-" + channel
	var status, code, detail string
	err := d.db.QueryRowContext(d.ctx, `SELECT status, code, detail FROM signer_deliveries WHERE id = $1`, id).Scan(&status, &code, &detail)
	if errors.Is(err, errNoRows) {
		return // The signer or request stopped before the call could start.
	}
	if err != nil {
		d.err = err
		return
	}
	if code == "delivery_attempting" {
		err = d.db.QueryRowContext(d.ctx, `UPDATE signer_deliveries SET code = 'delivery_outcome_unknown', detail = $2
			WHERE id = $1 AND code = 'delivery_attempting'
			AND at <= clock_timestamp() - $3::bigint * interval '1 microsecond' RETURNING status, detail`,
			id, unknownDelivery(channel), sendLeaseLimit.Microseconds()).Scan(&status, &detail)
		if errors.Is(err, errNoRows) {
			d.pending = true
			return
		}
		if err != nil {
			d.err = err
			return
		}
	}
	if status == "sent" {
		d.delivered = true
	} else if detail != "" {
		d.notes = append(d.notes, detail)
	}
}

func unknownDelivery(channel string) string {
	return "The " + channel + " delivery outcome is unknown. Check with the signer before using Resend."
}

func unknownDeliveryError(err error) bool {
	var upstream *coreapi.Error
	return !errors.As(err, &upstream) || upstream.Status == http.StatusRequestTimeout ||
		upstream.Status >= http.StatusInternalServerError
}

func (d *requestDelivery) finish(dropped string) error {
	if d.err != nil {
		return d.err
	}
	if d.pending {
		return nil
	}
	if dropped != "" {
		d.notes = append([]string{dropped}, d.notes...)
	}
	_, err := d.db.ExecContext(d.ctx, `UPDATE signers SET delivery_note = $2,
		initial_delivery_pending = initial_delivery_pending AND $3 <> 'link' WHERE id = $1`,
		d.signer, strings.Join(d.notes, " "), d.purpose)
	return err
}
