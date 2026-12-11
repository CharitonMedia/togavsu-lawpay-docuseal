package coreapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// FileInfo is a core file record with the fields signing any document reads.
type FileInfo struct {
	ID               string  `json:"id"`
	MatterID         *string `json:"matter_id"`
	Name             string  `json:"name"`
	Extension        string  `json:"extension"`
	Status           *string `json:"status"`
	TrashedAt        *string `json:"trashed_at"`
	SharedWithClient bool    `json:"shared_with_client"`
	AttorneyOnly     bool    `json:"attorney_only"`
	CurrentVersionID string  `json:"current_version_id"`
}

// Matter returns the file's matter id, or "".
func (f FileInfo) Matter() string {
	if f.MatterID == nil {
		return ""
	}
	return *f.MatterID
}

// Kind is the file's lower-case extension without a dot.
func (f FileInfo) Kind() string {
	ext := strings.ToLower(strings.TrimPrefix(f.Extension, "."))
	if ext == "" {
		ext = strings.ToLower(strings.TrimPrefix(path.Ext(f.Name), "."))
	}
	return ext
}

// GetFileInfo reads a file record (getFile).
func (c *Client) GetFileInfo(ctx context.Context, a Auth, id string) (FileInfo, error) {
	var f FileInfo
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/files", id), a, nil, &f)
	return f, err
}

// MatterFiles lists a matter's files (listFile), the first page the core allows.
func (c *Client) MatterFiles(ctx context.Context, a Auth, matter string) ([]FileInfo, error) {
	var p page[FileInfo]
	err := c.Do(ctx, http.MethodGet, "/api/v1/files?"+url.Values{"matter_id": {matter}}.Encode(), a, nil, &p)
	return p.Data, err
}

// FileLink is a relationship reported by Core for a file.
type FileLink struct {
	From         string `json:"from_file_id"`
	To           string `json:"to_file_id"`
	Relationship string `json:"relationship"`
}

func (c *Client) FileLinks(ctx context.Context, a Auth, id string) ([]FileLink, error) {
	var out page[FileLink]
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/files", id, "links"), a, nil, &out)
	return out.Data, err
}

// OriginalVersion returns the first version if it was created by the given operation.
func (c *Client) OriginalVersion(ctx context.Context, a Auth, id, how string) (string, error) {
	var out page[struct {
		ID     string `json:"id"`
		How    string `json:"how"`
		Number int    `json:"number"`
	}]
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/files", id, "versions"), a, nil, &out)
	for _, version := range out.Data {
		if version.Number == one && version.How == how {
			return version.ID, err
		}
	}
	return "", err
}

// TrashFile removes a temporary file from the matter's active files.
func (c *Client) TrashFile(ctx context.Context, a Auth, id string) error {
	return c.Do(ctx, http.MethodPost, Path("/api/v1/files", id, "trash"), a, nil, nil)
}

// DownloadVersion reads one file version's bytes (downloadFileVersion).
func (c *Client) DownloadVersion(ctx context.Context, a Auth, file, version string) ([]byte, error) {
	return c.download(ctx, a, Path("/api/v1/files", file, "versions", version, "download"))
}

// Rendition is one rendition of a file version (listFileRenditions).
type Rendition struct {
	ID            string `json:"id"`
	FileVersionID string `json:"file_version_id"`
	Kind          string `json:"kind"`
	Number        int    `json:"number"`
}

// Renditions lists a file's renditions of kind (listFileRenditions), the first page the
// core allows.
func (c *Client) Renditions(ctx context.Context, a Auth, file, kind string) ([]Rendition, error) {
	var p page[Rendition]
	err := c.Do(ctx, http.MethodGet, Path("/api/v1/files", file, "renditions")+"?"+url.Values{"kind": {kind}}.Encode(), a, nil, &p)
	return p.Data, err
}

// DownloadRendition reads one rendition's bytes (downloadFileRendition).
func (c *Client) DownloadRendition(ctx context.Context, a Auth, file, rendition string) ([]byte, error) {
	return c.download(ctx, a, Path("/api/v1/files", file, "renditions", rendition))
}

// download reads a raw core answer: bytes on 2xx, the problem body as an *Error otherwise.
func (c *Client) download(ctx context.Context, a Auth, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.Base, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if a.Context != "" {
		req.Header.Set(ContextHeader, a.Context)
	}
	if a.Task != "" {
		req.Header.Set(TaskHeader, a.Task)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		ce := &Error{Status: resp.StatusCode}
		if json.Unmarshal(raw, ce) != nil || ce.Code == "" {
			ce.Code, ce.Message = http.StatusText(resp.StatusCode), strings.TrimSpace(string(raw))
		}
		ce.Status = resp.StatusCode
		return nil, ce
	}
	return raw, nil
}

// PracticeArea is a firm practice area (listPracticeArea, settings:read).
type PracticeArea struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
}

// PracticeAreas lists the firm's practice areas, the first page the core allows.
func (c *Client) PracticeAreas(ctx context.Context, a Auth) ([]PracticeArea, error) {
	var p page[PracticeArea]
	err := c.Do(ctx, http.MethodGet, "/api/v1/practice-areas", a, nil, &p)
	return p.Data, err
}

// Convert makes a PDF of a file through the core's conversion (convertFile, editor:run)
// and returns the new file.
func (c *Client) Convert(ctx context.Context, a Auth, file string) (FileInfo, error) {
	var out struct {
		File FileInfo `json:"file"`
	}
	err := c.Do(ctx, http.MethodPost, Path("/api/v1/files", file, "conversions"), a, map[string]string{"format": "pdf"}, &out)
	return out.File, err
}

// LinkFiles links from to to as an attachment (createFileLink).
func (c *Client) LinkFiles(ctx context.Context, a Auth, from, to string) error {
	return c.linkFiles(ctx, a, from, to, "attachment")
}

// LinkConversion records the original version's file as the source of a signing PDF.
func (c *Client) LinkConversion(ctx context.Context, a Auth, from, to string) error {
	return c.linkFiles(ctx, a, from, to, "conversion_of")
}

func (c *Client) linkFiles(ctx context.Context, a Auth, from, to, relationship string) error {
	return c.Do(ctx, http.MethodPost, Path("/api/v1/files", from, "links"), a, map[string]string{"to_file_id": to, "relationship": relationship}, nil)
}

// EditorRun reports whether the module may run the core's editor (editor:run granted):
// listEditorCommands is a read with no side effect, refused without the scope. The core
// checks the scope before it asks the editor for its commands, so any other refusal (the
// editor's own tool not answering) still means the scope is granted.
func (c *Client) EditorRun(ctx context.Context, a Auth) (bool, error) {
	err := c.Do(ctx, http.MethodGet, "/api/v1/editor/commands", a, nil, nil)
	if err == nil {
		return true, nil
	}
	if Is(err, http.StatusForbidden) || Is(err, http.StatusUnauthorized) {
		return false, nil
	}
	var ce *Error
	if errors.As(err, &ce) && ce.Status != http.StatusNotFound {
		return true, nil
	}
	return false, err
}

// DirectoryUser is one firm user (listUserDirectory, users:directory).
type DirectoryUser struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	WorkEmail string   `json:"work_email"`
	Roles     []string `json:"roles"`
	Active    bool     `json:"active"`
}

// Staff reports whether the user holds a firm role.
func (u DirectoryUser) Staff() bool {
	for _, r := range u.Roles {
		if r == "admin" || r == "attorney" || r == "staff" || r == "accountant" {
			return true
		}
	}
	return false
}

// Directory lists the firm's users, the first page the core allows.
func (c *Client) Directory(ctx context.Context, a Auth) ([]DirectoryUser, error) {
	var p page[DirectoryUser]
	err := c.Do(ctx, http.MethodGet, "/api/v1/user-directory", a, nil, &p)
	return p.Data, err
}

// MailUsers sends module mail to firm users (CORE-04).
func (c *Client) MailUsers(ctx context.Context, a Auth, matter string, users []string, subject, text, link string) ([]MailResult, error) {
	body := map[string]any{"to_user_ids": users, "subject": subject, "text": text}
	if matter != "" {
		body["matter_id"] = matter
	}
	if link != "" {
		body["link_path"] = link
	}
	var out struct {
		Results []MailResult `json:"results"`
	}
	err := c.Do(ctx, http.MethodPost, "/api/v1/mail/messages", a, body, &out)
	return out.Results, err
}

// NotifyUser sends one user a notification of the module's kind.
func (c *Client) NotifyUser(ctx context.Context, a Auth, kind, title, link, user, matter string) error {
	body := map[string]any{"kind": c.Module + "." + kind, "title": title, "link": link, "user_id": user}
	if matter != "" {
		body["matter_id"] = matter
	}
	return c.Do(ctx, http.MethodPost, "/api/v1/notifications", a, body, nil)
}

// ContractError is a provider's refusal in a contract answer ({"ok": false, "error"}).
type ContractError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *ContractError) Error() string { return fmt.Sprintf("contract %s: %s", e.Code, e.Message) }

// CallContract calls operation of contract through the core's broker (CORE-31) with the
// envelope {request_id, input}. A provider refusal is a *ContractError; a core refusal
// (no provider linked, scope not granted) is an *Error.
func (c *Client) CallContract(ctx context.Context, a Auth, contract, operation, requestID string, input, out any) error {
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *ContractError  `json:"error"`
	}
	if err := c.Do(ctx, http.MethodPost, Path("/api/v1/modules/contracts", contract, operation), a,
		map[string]any{"request_id": requestID, "input": input}, &env); err != nil {
		return err
	}
	if !env.OK {
		if env.Error == nil {
			return &ContractError{Code: "unavailable", Message: "The provider gave no answer."}
		}
		return env.Error
	}
	if out != nil && len(env.Result) > 0 {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

// PushContractEvent sends one provider event envelope to the contract's linked consumers.
func (c *Client) PushContractEvent(ctx context.Context, contract string, envelope json.RawMessage) error {
	return c.Do(ctx, http.MethodPost, Path("/api/v1/modules/contracts", contract, "events"), Service, envelope, nil)
}
