package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const docxMediaType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

// Core names the converted PDF after its input and inherits that file's access flags.
// Publish a private input under a stable name and reuse its upload ID if publication
// is interrupted. The resulting PDF can then be recovered even after a lost response.
func (s *Server) convertSigningDOCX(ctx context.Context, db requestDB, a actor, source coreapi.FileInfo, key *apiRequestKey) (coreapi.FileInfo, error) {
	auth := a.auth
	identityInput := a.userID + "\x00" + source.ID + "\x00" + source.CurrentVersionID
	if key != nil {
		identityInput = key.userID + "\x00" + key.digest + "\x00" + key.fingerprint
	}
	sum := sha256.Sum256([]byte(identityInput))
	identity := hex.EncodeToString(sum[:])
	if key == nil {
		// Keyed sends already hold their key lock on db.
		conn, release, err := s.lockSendConnection(ctx, advisoryLockKey("signing conversion", identity))
		if err != nil {
			return coreapi.FileInfo{}, err
		}
		defer release()
		db = conn
	}
	var pdfID, versionID string
	err := db.QueryRowContext(ctx, `SELECT pdf_file_id, pdf_version_id FROM request_conversion_uploads WHERE identity = $1`,
		identity).Scan(&pdfID, &versionID)
	if err != nil && !errors.Is(err, errNoRows) {
		return coreapi.FileInfo{}, err
	}

	name := "Signing copy " + identity
	matter := source.Matter()
	var pdf coreapi.FileInfo
	if pdfID != "" {
		pdf, err = s.core.GetFileInfo(ctx, auth, pdfID)
		if err == nil && pdf.Matter() != matter {
			return coreapi.FileInfo{}, invalidInput("file_not_signable", "The converted PDF is no longer on this matter.", "file_id")
		}
		pdf.CurrentVersionID = versionID
	} else {
		pdf, err = s.core.FindMatterFile(ctx, auth, matter, name+".pdf")
	}
	if err != nil {
		return coreapi.FileInfo{}, err
	}
	input, err := s.core.FindMatterFile(ctx, auth, matter, name+".docx")
	if err != nil {
		return coreapi.FileInfo{}, err
	}
	if pdf.ID == "" {
		if input.ID == "" {
			input.ID, err = s.publishConversionInput(ctx, db, auth, source, identity, name+".docx")
			if err != nil {
				return coreapi.FileInfo{}, err
			}
		}
		if input.SharedWithClient {
			if err := s.core.UnshareFile(ctx, auth, input.ID); err != nil {
				return coreapi.FileInfo{}, fail(http.StatusBadGateway, "conversion_failed", "The temporary DOCX copy couldn't be made private.")
			}
		}
		// Claim the conversion durably before calling the editor. If this process
		// stops, a retry can find the result or wait for the old call to finish.
		res, err := db.ExecContext(ctx, `UPDATE request_conversion_uploads
			SET started_at = clock_timestamp() WHERE identity = $1 AND (started_at IS NULL OR
			started_at <= clock_timestamp() - $2::bigint * interval '1 microsecond')`, identity, sendLeaseLimit.Microseconds())
		if err != nil {
			return coreapi.FileInfo{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return coreapi.FileInfo{}, err
		}
		if n == noRows {
			return coreapi.FileInfo{}, fail(http.StatusConflict, "conversion_in_progress",
				"The signing PDF is still being checked. Try again shortly.")
		}
		pdf, err = s.core.Convert(ctx, auth, input.ID)
		if err != nil {
			return coreapi.FileInfo{}, err
		}
	}
	if pdfID == "" {
		if pdf.CurrentVersionID == "" {
			pdf, err = s.core.GetFileInfo(ctx, auth, pdf.ID)
			if err != nil {
				return coreapi.FileInfo{}, err
			}
		}
		if _, err := db.ExecContext(ctx, `UPDATE request_conversion_uploads SET pdf_file_id = $2, pdf_version_id = $3
			WHERE identity = $1`, identity, pdf.ID, pdf.CurrentVersionID); err != nil {
			return coreapi.FileInfo{}, err
		}
	}

	if input.ID != "" {
		if err := s.core.LinkConversion(ctx, auth, pdf.ID, source.ID); err != nil && !coreapi.Is(err, http.StatusConflict) {
			return coreapi.FileInfo{}, fail(http.StatusBadGateway, "conversion_failed", "The converted PDF couldn't be linked to the DOCX.")
		}
		if err := s.core.TrashFile(ctx, auth, input.ID); err != nil {
			return coreapi.FileInfo{}, fail(http.StatusBadGateway, "conversion_failed", "The temporary DOCX copy couldn't be moved to the trash.")
		}
	}
	return pdf, nil
}

func (s *Server) publishConversionInput(ctx context.Context, db requestDB, auth coreapi.Auth, source coreapi.FileInfo, identity, name string) (string, error) {
	var upload string
	err := db.QueryRowContext(ctx, `SELECT upload_id FROM request_conversion_uploads WHERE identity = $1`, identity).Scan(&upload)
	if errors.Is(err, errNoRows) {
		doc, err := s.core.DownloadVersion(ctx, auth, source.ID, source.CurrentVersionID)
		if err != nil {
			return "", err
		}
		upload, err = s.core.StageFile(ctx, auth, source.Matter(), name, docxMediaType, doc)
		if err != nil {
			return "", err
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO request_conversion_uploads (identity, upload_id) VALUES ($1, $2)`, identity, upload); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	f, err := s.core.PublishFile(ctx, auth, upload, source.Matter(), name, false, source.AttorneyOnly)
	return f.ID, err
}
