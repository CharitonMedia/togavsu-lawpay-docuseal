package lawpaydocuseal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

const docxMediaType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"

type conversionUpload struct {
	upload, input, pdf, version string
}

// The upload ID makes publication replayable. Core's conversion link identifies
// the output of a conversion even when the response was lost.
func (s *Server) convertSigningDOCX(ctx context.Context, db requestDB, a actor, source coreapi.FileInfo, key *apiRequestKey) (string, []byte, error) {
	identityInput := a.userID + "\x00" + source.ID + "\x00" + source.CurrentVersionID
	if key != nil {
		identityInput = key.userID + "\x00" + key.digest + "\x00" + key.fingerprint
	}
	sum := sha256.Sum256([]byte(identityInput))
	identity := hex.EncodeToString(sum[:])
	if key == nil {
		conn, release, err := s.lockSendConnection(ctx, advisoryLockKey("signing conversion", identity))
		if err != nil {
			return "", nil, err
		}
		defer release()
		db = conn
	}

	var saved conversionUpload
	err := db.QueryRowContext(ctx, `SELECT upload_id, input_file_id, pdf_file_id, pdf_version_id
		FROM request_conversion_uploads WHERE identity = $1`, identity).
		Scan(&saved.upload, &saved.input, &saved.pdf, &saved.version)
	if err != nil && !errors.Is(err, errNoRows) {
		return "", nil, err
	}

	matter := source.Matter()
	if saved.pdf != "" {
		pdf, err := s.readConversion(ctx, a.auth, matter, saved.pdf, saved.version)
		if err != nil {
			return "", nil, err
		}
		if pdf != nil {
			return saved.version, pdf, s.finishConversion(ctx, a.auth, source, saved)
		}
		if err := s.trashConversionInput(ctx, a.auth, matter, saved.input); err != nil {
			return "", nil, err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM request_conversion_uploads WHERE identity = $1`, identity); err != nil {
			return "", nil, err
		}
		saved = conversionUpload{}
	}

	if saved.input != "" {
		usable, err := s.usableConversionInput(ctx, a.auth, source, saved.input)
		if err != nil {
			return "", nil, err
		}
		if !usable {
			if _, err := db.ExecContext(ctx, `DELETE FROM request_conversion_uploads WHERE identity = $1`, identity); err != nil {
				return "", nil, err
			}
			saved = conversionUpload{}
		}
	}
	if saved.input == "" {
		saved.input, err = s.publishConversionInput(ctx, db, a.auth, source, identity, saved.upload)
		if err != nil {
			return "", nil, err
		}
		usable, err := s.usableConversionInput(ctx, a.auth, source, saved.input)
		if err != nil {
			return "", nil, err
		}
		if !usable {
			return "", nil, errors.New("the temporary DOCX is no longer available for conversion")
		}
	}

	links, err := s.core.FileLinks(ctx, a.auth, saved.input)
	if err != nil {
		return "", nil, err
	}
	var pdf []byte
	for _, link := range links {
		if link.Relationship != "conversion_of" || link.To != saved.input {
			continue
		}
		version, err := s.core.OriginalVersion(ctx, a.auth, link.From, "conversion")
		if unusableConversion(err) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		pdf, err = s.readConversion(ctx, a.auth, matter, link.From, version)
		if err != nil {
			return "", nil, err
		}
		if pdf != nil {
			saved.pdf, saved.version = link.From, version
			break
		}
	}
	if pdf == nil {
		// A previous conversion may still be in flight. Record the attempt
		// before calling the editor so a retry first checks for its result.
		res, err := db.ExecContext(ctx, `UPDATE request_conversion_uploads
			SET started_at = clock_timestamp() WHERE identity = $1 AND (started_at IS NULL OR
			started_at <= clock_timestamp() - $2::bigint * interval '1 microsecond')`, identity, sendLeaseLimit.Microseconds())
		if err != nil {
			return "", nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return "", nil, err
		}
		if n == noRows {
			return "", nil, fail(http.StatusConflict, "conversion_in_progress",
				"The signing PDF is still being checked. Retry the same request shortly.")
		}
		out, err := s.core.Convert(ctx, a.auth, saved.input)
		if err != nil {
			return "", nil, err
		}
		saved.pdf, saved.version = out.ID, out.CurrentVersionID
		if saved.pdf != "" && saved.version == "" {
			saved.version, err = s.core.OriginalVersion(ctx, a.auth, saved.pdf, "conversion")
			if err != nil {
				return "", nil, err
			}
		}
		pdf, err = s.readConversion(ctx, a.auth, matter, saved.pdf, saved.version)
		if err != nil {
			return "", nil, err
		}
		if pdf == nil {
			return "", nil, errors.New("the converted PDF is unavailable on this matter")
		}
	}

	usable, err := s.usableConversionInput(ctx, a.auth, source, saved.input)
	if err != nil {
		return "", nil, err
	}
	if !usable {
		return "", nil, errors.New("the temporary DOCX changed during conversion")
	}

	if _, err := db.ExecContext(ctx, `UPDATE request_conversion_uploads SET pdf_file_id = $2, pdf_version_id = $3
		WHERE identity = $1`, identity, saved.pdf, saved.version); err != nil {
		return "", nil, err
	}
	return saved.version, pdf, s.finishConversion(ctx, a.auth, source, saved)
}

func (s *Server) publishConversionInput(ctx context.Context, db requestDB, auth coreapi.Auth, source coreapi.FileInfo, identity, upload string) (string, error) {
	name := "Signing copy " + identity + ".docx"
	if upload == "" {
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
	}
	input, err := s.core.PublishFile(ctx, auth, upload, source.Matter(), name, false, source.AttorneyOnly)
	if err != nil {
		return "", err
	}
	if input.ID == "" {
		return "", errors.New("Core did not return the temporary DOCX ID")
	}
	_, err = db.ExecContext(ctx, `UPDATE request_conversion_uploads SET input_file_id = $2 WHERE identity = $1`, identity, input.ID)
	return input.ID, err
}

func (s *Server) usableConversionInput(ctx context.Context, auth coreapi.Auth, source coreapi.FileInfo, id string) (bool, error) {
	f, err := s.core.GetFileInfo(ctx, auth, id)
	if unusableConversion(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if f.Matter() != source.Matter() || f.TrashedAt != nil || f.SharedWithClient || f.AttorneyOnly != source.AttorneyOnly || f.Kind() != "docx" {
		return false, nil
	}
	version, err := s.core.OriginalVersion(ctx, auth, id, "upload")
	return err == nil && version != "" && version == f.CurrentVersionID, err
}

func (s *Server) readConversion(ctx context.Context, auth coreapi.Auth, matter, id, version string) ([]byte, error) {
	if id == "" || version == "" {
		return nil, nil
	}
	file, err := s.core.GetFileInfo(ctx, auth, id)
	if unusableConversion(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if file.Matter() != matter || file.TrashedAt != nil || file.Kind() != "pdf" {
		return nil, nil
	}
	pdf, err := s.core.DownloadVersion(ctx, auth, id, version)
	if unusableConversion(err) || (err == nil && !strings.HasPrefix(string(pdf), "%PDF-")) {
		return nil, nil
	}
	return pdf, err
}

func unusableConversion(err error) bool {
	return coreapi.Is(err, http.StatusNotFound) || coreapi.Is(err, http.StatusGone) ||
		coreapi.Is(err, http.StatusForbidden) || coreapi.HasCode(err, "quarantine_confirmation_required")
}

func (s *Server) finishConversion(ctx context.Context, auth coreapi.Auth, source coreapi.FileInfo, saved conversionUpload) error {
	links, err := s.core.FileLinks(ctx, auth, saved.pdf)
	if err != nil {
		return err
	}
	for _, link := range links {
		if link.From == saved.pdf && link.To == source.ID && link.Relationship == "conversion_of" {
			return s.trashConversionInput(ctx, auth, source.Matter(), saved.input)
		}
	}
	if err := s.core.LinkConversion(ctx, auth, saved.pdf, source.ID); err != nil && !coreapi.Is(err, http.StatusConflict) {
		return fail(http.StatusBadGateway, "conversion_failed", "The converted PDF couldn't be linked to the DOCX.")
	}
	return s.trashConversionInput(ctx, auth, source.Matter(), saved.input)
}

func (s *Server) trashConversionInput(ctx context.Context, auth coreapi.Auth, matter, id string) error {
	if id == "" {
		return nil
	}
	input, err := s.core.GetFileInfo(ctx, auth, id)
	if coreapi.Is(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if input.Matter() != matter || input.TrashedAt != nil {
		return nil
	}
	if err := s.core.TrashFile(ctx, auth, id); err != nil {
		return fail(http.StatusBadGateway, "conversion_failed", "The temporary DOCX copy couldn't be moved to the trash.")
	}
	return nil
}
