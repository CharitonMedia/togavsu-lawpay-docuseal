package lawpaydocuseal

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// A signer's DocuSeal signing link opens the document for signing to whoever holds it, so
// no table keeps it in the clear. signers.signing_link_sealed holds it sealed with
// AES-256-GCM under a key derived from the module's own core secret (never stored in the
// database), bound to the signer's row. When a sealed link can't be opened (the secret
// changed), the link is read again from DocuSeal.

// sealedPrefix marks the sealing format.
const sealedPrefix = "v1."

var errNoLink = errors.New("lawpay-docuseal: no signing link for the signer")

func (s *Server) linkAEAD() (cipher.AEAD, error) {
	if s.c.WebhookSecret == "" {
		return nil, errors.New("lawpay-docuseal: the module secret isn't set, so signing links can't be sealed")
	}
	mac := hmac.New(sha256.New, []byte(s.c.WebhookSecret))
	mac.Write([]byte("lawpay-docuseal signing link key v1"))
	block, err := aes.NewCipher(mac.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealLink seals link for the signer row signer.
func (s *Server) sealLink(signer, link string) (string, error) {
	aead, err := s.linkAEAD()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, []byte(link), []byte(signer))
	return sealedPrefix + base64.RawURLEncoding.EncodeToString(out), nil
}

// openLink opens a link sealed for the signer row signer.
func (s *Server) openLink(signer, sealed string) (string, error) {
	if !strings.HasPrefix(sealed, sealedPrefix) {
		return "", errNoLink
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(sealed, sealedPrefix))
	if err != nil {
		return "", err
	}
	aead, err := s.linkAEAD()
	if err != nil {
		return "", err
	}
	if len(raw) < aead.NonceSize() {
		return "", errNoLink
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(signer))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// signingLink is the signer's DocuSeal signing link: the sealed copy, or else DocuSeal's
// own answer for the submitter, sealed again for next time.
func (s *Server) signingLink(ctx context.Context, st Settings, g Request, sg RequestSigner) (string, error) {
	var sealed, base, key string
	if err := s.c.DB.QueryRowContext(ctx, `SELECT sg.signing_link_sealed, COALESCE(g.send_docuseal_base, ''),
		COALESCE(g.send_docuseal_key_sealed, '') FROM signers sg JOIN document_requests g ON g.id = sg.request_id
		WHERE sg.id = $1`, sg.ID).Scan(&sealed, &base, &key); err != nil {
		return "", err
	}
	if link, err := s.openLink(sg.ID, sealed); err == nil && link != "" {
		return link, nil
	}
	if g.submissionID == "" || sg.submitterID == "" {
		return "", errNoLink
	}
	if base == "" && !st.DocumentsReady() {
		return "", errNoLink
	}
	ds := s.docuseal(st)
	if base != "" {
		origin, err := s.requestDocuSeal(g.ID, base, key)
		if err != nil {
			return "", err
		}
		ds = origin
	}
	sub, err := ds.Submission(ctx, g.submissionID)
	if err != nil {
		return "", err
	}
	if base != "" && (sub.ID != g.submissionID || !sub.HasExternalID(g.ID)) {
		return "", errNoLink
	}
	for _, x := range sub.Submitters {
		if x.ID == sg.submitterID && x.SigningURL != "" {
			if again, err := s.sealLink(sg.ID, x.SigningURL); err == nil {
				_, _ = s.c.DB.ExecContext(ctx, `UPDATE signers SET signing_link_sealed = $2 WHERE id = $1`, sg.ID, again)
			}
			return x.SigningURL, nil
		}
	}
	return "", errNoLink
}
