package lawpaydocuseal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/CharitonMedia/togavsu-lawpay-docuseal/adapters"
	"github.com/CharitonMedia/togavsu-lawpay-docuseal/internal/coreapi"
)

// DocuSeal templates, their maps, and saved field layouts (PRD 11.3 and 11.4).

// RoleMapEntry maps one DocuSeal role to a signer type: client, other or firm.
type RoleMapEntry struct {
	Role       string `json:"role"`
	SignerType string `json:"signer_type"`
}

// FieldMapEntry fills one DocuSeal field with a value from the documents vocabulary.
type FieldMapEntry struct {
	Field string `json:"field"`
	Token string `json:"token"`
}

// TemplateMap is a DocuSeal template mapped for use in Togavsu.
type TemplateMap struct {
	ID                 string          `json:"id"`
	DocuSealTemplateID int64           `json:"docuseal_template_id"`
	Name               string          `json:"name"`
	PracticeAreaIDs    []string        `json:"practice_area_ids"`
	RoleMap            []RoleMapEntry  `json:"role_map"`
	FieldMap           []FieldMapEntry `json:"field_map"`
	Active             bool            `json:"active"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// mapTokens are the documents module's tokens (documents SPEC 7.3) the module can fill
// from the core when it sends a template.
var mapTokens = []string{"matter_number", "matter_name", "matter_case_number", "client_full_name", "client_first_name",
	"client_last_name", "client_address_line_1", "client_address_line_2", "client_city", "client_state", "client_zip",
	"firm_name", "attorney_name", "today_long"}

func knownToken(t string) bool {
	for _, k := range mapTokens {
		if k == t {
			return true
		}
	}
	return false
}

func (v viewer) admin() bool { return v.Has("admin") }

// TemplateRow is a DocuSeal template as the mapping screen lists it, with its map if any.
type TemplateRow struct {
	adapters.Template
	Map *TemplateMap `json:"map"`
}

// Templates lists the firm's DocuSeal templates with their maps (GET /templates).
func (s *Server) Templates(ctx context.Context, v viewer) ([]TemplateRow, error) {
	if !v.canEdit() {
		return nil, errForbidden
	}
	st, err := s.settings(ctx)
	if err != nil {
		return nil, err
	}
	if !st.DocumentsReady() {
		return nil, errNoDocuSeal
	}
	ts, err := s.docuseal(st).Templates(ctx)
	if err != nil {
		return nil, fail(http.StatusBadGateway, "docuseal_failed", "DocuSeal couldn't list the templates: "+docusealMessage(err))
	}
	maps, err := s.templateMaps(ctx, false)
	if err != nil {
		return nil, err
	}
	by := map[int64]*TemplateMap{}
	for i := range maps {
		by[maps[i].DocuSealTemplateID] = &maps[i]
	}
	out := []TemplateRow{}
	for _, t := range ts {
		out = append(out, TemplateRow{Template: t, Map: by[t.ID]})
	}
	return out, nil
}

const templateMapCols = `id, docuseal_template_id, name, array_to_string(practice_area_ids, ','), role_map, field_map, active, updated_at`

func scanTemplateMap(r scanner) (TemplateMap, error) {
	var tm TemplateMap
	var areas string
	var roles, fields []byte
	err := r.Scan(&tm.ID, &tm.DocuSealTemplateID, &tm.Name, &areas, &roles, &fields, &tm.Active, &tm.UpdatedAt)
	if err != nil {
		return tm, err
	}
	tm.PracticeAreaIDs = []string{}
	if areas != "" {
		tm.PracticeAreaIDs = strings.Split(areas, ",")
	}
	if err := json.Unmarshal(roles, &tm.RoleMap); err != nil {
		return tm, err
	}
	err = json.Unmarshal(fields, &tm.FieldMap)
	tm.UpdatedAt = tm.UpdatedAt.UTC()
	return tm, err
}

func (s *Server) templateMaps(ctx context.Context, activeOnly bool) ([]TemplateMap, error) {
	where := `true`
	if activeOnly {
		where = `active`
	}
	rows, err := s.c.DB.QueryContext(ctx, `SELECT `+templateMapCols+` FROM template_maps WHERE `+where+` ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TemplateMap{}
	for rows.Next() {
		tm, err := scanTemplateMap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tm)
	}
	return out, rows.Err()
}

// TemplateMaps lists the maps (GET /template-maps).
func (s *Server) TemplateMaps(ctx context.Context, v viewer) ([]TemplateMap, error) {
	if !v.staff() {
		return nil, errNotFound
	}
	return s.templateMaps(ctx, false)
}

// templateMapFor finds an active map by its id or its DocuSeal template id.
func (s *Server) templateMapFor(ctx context.Context, id string, docuseal int64) (TemplateMap, error) {
	col, val := "id", any(id)
	if id == "" {
		col, val = "docuseal_template_id", docuseal
	}
	tm, err := scanTemplateMap(s.c.DB.QueryRowContext(ctx, `SELECT `+templateMapCols+` FROM template_maps WHERE `+col+` = $1`, val))
	if errors.Is(err, errNoRows) || (err == nil && !tm.Active) {
		return tm, invalidInput("template_not_mapped", "That DocuSeal template isn't mapped for use in Togavsu. An admin maps it in Settings.", "template_map_id")
	}
	return tm, err
}

// TemplateMapInput saves a map. DocuSealTemplateID picks the template; a second save for
// the same template replaces its map.
type TemplateMapInput struct {
	DocuSealTemplateID int64           `json:"docuseal_template_id"`
	Name               string          `json:"name"`
	PracticeAreaIDs    []string        `json:"practice_area_ids"`
	RoleMap            []RoleMapEntry  `json:"role_map"`
	FieldMap           []FieldMapEntry `json:"field_map"`
	Active             *bool           `json:"active"`
}

// SaveTemplateMap maps a DocuSeal template (admins only). Every DocuSeal role gets a
// signer type and every mapped field is one of the template's, with a known token.
func (s *Server) SaveTemplateMap(ctx context.Context, v viewer, in TemplateMapInput) (TemplateMap, error) {
	if !v.admin() {
		return TemplateMap{}, errForbidden
	}
	st, err := s.settings(ctx)
	if err != nil {
		return TemplateMap{}, err
	}
	if !st.DocumentsReady() {
		return TemplateMap{}, errNoDocuSeal
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > maxTitleRunes {
		return TemplateMap{}, invalidInput("validation_failed", "Give the template a name of at most 200 characters.", "name")
	}
	tpl, err := s.docuseal(st).TemplateDetail(ctx, in.DocuSealTemplateID)
	if err != nil {
		if adapters.DocuSealNotFound(err) {
			return TemplateMap{}, invalidInput("validation_failed", "DocuSeal has no such template.", "docuseal_template_id")
		}
		return TemplateMap{}, fail(http.StatusBadGateway, "docuseal_failed", "DocuSeal couldn't read the template: "+docusealMessage(err))
	}
	roles := map[string]bool{}
	for _, r := range tpl.Roles {
		roles[r] = true
	}
	mapped := map[string]bool{}
	for _, rm := range in.RoleMap {
		if !roles[rm.Role] {
			return TemplateMap{}, invalidInput("validation_failed", "The template has no role "+rm.Role+".", "role_map")
		}
		if rm.SignerType != kindClient && rm.SignerType != kindOther && rm.SignerType != kindFirm {
			return TemplateMap{}, invalidInput("validation_failed", "A role maps to client, other or firm.", "role_map")
		}
		if mapped[rm.Role] {
			return TemplateMap{}, invalidInput("validation_failed", "Map each role once.", "role_map")
		}
		mapped[rm.Role] = true
	}
	for _, r := range tpl.Roles {
		if !mapped[r] {
			return TemplateMap{}, invalidInput("validation_failed", "Map the template's "+r+" role to a signer type.", "role_map")
		}
	}
	fields := map[string]bool{}
	for _, f := range tpl.Fields {
		fields[f.Name] = true
	}
	seen := map[string]bool{}
	for _, fm := range in.FieldMap {
		if !fields[fm.Field] {
			return TemplateMap{}, invalidInput("validation_failed", "The template has no field "+fm.Field+".", "field_map")
		}
		if !knownToken(fm.Token) {
			return TemplateMap{}, invalidInput("validation_failed", "A field maps to one of: "+strings.Join(mapTokens, ", ")+".", "field_map")
		}
		if seen[fm.Field] {
			return TemplateMap{}, invalidInput("validation_failed", "Map each field once.", "field_map")
		}
		seen[fm.Field] = true
	}
	areas := in.PracticeAreaIDs
	if areas == nil {
		areas = []string{}
	}
	roleJSON, _ := json.Marshal(nonNil(in.RoleMap))
	fieldJSON, _ := json.Marshal(nonNil(in.FieldMap))
	active := true
	if in.Active != nil {
		active = *in.Active
	}
	now := s.now()
	_, err = s.c.DB.ExecContext(ctx, `INSERT INTO template_maps (id, docuseal_template_id, name, practice_area_ids, role_map, field_map, active,
		updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		ON CONFLICT (docuseal_template_id) DO UPDATE SET name = $3, practice_area_ids = $4, role_map = $5, field_map = $6, active = $7,
		updated_by = $8, updated_at = $9`, s.id(), in.DocuSealTemplateID, name, areas, roleJSON, fieldJSON, active, v.UserID, now)
	if err != nil {
		return TemplateMap{}, err
	}
	return s.templateMapByTemplate(ctx, in.DocuSealTemplateID)
}

func (s *Server) templateMapByTemplate(ctx context.Context, id int64) (TemplateMap, error) {
	return scanTemplateMap(s.c.DB.QueryRowContext(ctx, `SELECT `+templateMapCols+` FROM template_maps WHERE docuseal_template_id = $1`, id))
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// tokenValues computes the mapped tokens for a matter: the matter, its client, the firm,
// the responsible attorney and today's date in the firm's time zone.
func (s *Server) tokenValues(ctx context.Context, a actor, m coreapi.Matter, signers []resolvedSigner, sentAt time.Time) (map[string]string, error) {
	out := map[string]string{"matter_number": m.Number, "matter_name": m.Name, "matter_case_number": m.CaseNumber}
	p, err := s.core.GetBooksProfile(ctx)
	if err == nil {
		out["firm_name"] = p.FirmName
	}
	loc := time.UTC
	if l, err := time.LoadLocation(p.TimeZone); err == nil && p.TimeZone != "" {
		loc = l
	}
	out["today_long"] = sentAt.In(loc).Format("January 2, 2006")
	client := ""
	for _, sg := range signers {
		if sg.kind == kindClient {
			client = sg.ContactID
			break
		}
	}
	if client == "" {
		client, err = s.core.ClientParty(ctx, a.auth, m.ID)
		if err != nil {
			return nil, err
		}
	}
	if client != "" {
		c, err := s.core.GetContact(ctx, a.auth, client)
		if err != nil {
			return nil, notFoundAs(err)
		}
		d, err := s.core.ContactDetails(ctx, a.auth, client)
		if err != nil {
			return nil, err
		}
		out["client_full_name"], out["client_first_name"], out["client_last_name"] = c.Name(), c.GivenName, c.FamilyName
		out["client_address_line_1"], out["client_address_line_2"] = d.Address.Line1, d.Address.Line2
		out["client_city"], out["client_state"], out["client_zip"] = d.Address.City, d.Address.Region, d.Address.PostalCode
	}
	if m.ResponsibleAttorneyUserID != nil {
		if users, err := s.core.Directory(ctx, a.auth); err == nil {
			for _, u := range users {
				if u.ID == *m.ResponsibleAttorneyUserID {
					out["attorney_name"] = u.Name
				}
			}
		}
	}
	return out, nil
}

// ---- layouts ----

// LayoutSigner is one signer slot of a saved layout.
type LayoutSigner struct {
	Key   string `json:"key"`
	Role  string `json:"role"`
	Color string `json:"color"`
}

// Layout is a file's saved field placements.
type Layout struct {
	FileID    string         `json:"file_id"`
	VersionID string         `json:"version_id"`
	Signers   []LayoutSigner `json:"signers"`
	Fields    []FieldInput   `json:"fields"`
	UpdatedAt time.Time      `json:"updated_at"`
}

func (s *Server) layout(ctx context.Context, file string) (Layout, bool, error) {
	l := Layout{FileID: file}
	var signers, fields []byte
	err := s.c.DB.QueryRowContext(ctx, `SELECT version_id, signers, fields, updated_at FROM field_layouts WHERE file_id = $1`, file).
		Scan(&l.VersionID, &signers, &fields, &l.UpdatedAt)
	if errors.Is(err, errNoRows) {
		return l, false, nil
	}
	if err != nil {
		return l, false, err
	}
	if err := json.Unmarshal(signers, &l.Signers); err != nil {
		return l, false, err
	}
	l.UpdatedAt = l.UpdatedAt.UTC()
	return l, true, json.Unmarshal(fields, &l.Fields)
}

// GetLayout reads a file's saved layout.
func (s *Server) GetLayout(ctx context.Context, v viewer, file string) (Layout, error) {
	if !v.staff() {
		return Layout{}, errNotFound
	}
	if _, err := s.core.GetFileInfo(ctx, v.auth(), file); err != nil {
		return Layout{}, notFoundAs(err)
	}
	l, found, err := s.layout(ctx, file)
	if err == nil && !found {
		err = errNotFound
	}
	return l, err
}

// SaveLayout saves field placements on a file so a later version reuses them.
func (s *Server) SaveLayout(ctx context.Context, v viewer, file string, in Layout) (Layout, error) {
	if !v.canEdit() {
		return Layout{}, errForbidden
	}
	f, err := s.core.GetFileInfo(ctx, v.auth(), file)
	if err != nil {
		return Layout{}, notFoundAs(err)
	}
	if k := f.Kind(); k != "pdf" && k != "docx" {
		return Layout{}, invalidInput("file_not_signable", "Only a PDF or DOCX can carry a layout.", "file_id")
	}
	if len(in.Signers) == zero {
		return Layout{}, invalidInput("validation_failed", "Add at least one signer.", "signers")
	}
	var rs []resolvedSigner
	keys := map[string]bool{}
	for _, sg := range in.Signers {
		if sg.Key == "" || keys[sg.Key] || strings.TrimSpace(sg.Role) == "" {
			return Layout{}, invalidInput("validation_failed", "Each signer needs its own key and a role label.", "signers")
		}
		keys[sg.Key] = true
		rs = append(rs, resolvedSigner{SignerInput: SignerInput{Key: sg.Key, Role: sg.Role}})
	}
	if _, err := placeFields(in.Fields, rs); err != nil {
		return Layout{}, err
	}
	signers, _ := json.Marshal(in.Signers)
	fields, _ := json.Marshal(in.Fields)
	now := s.now()
	if _, err := s.c.DB.ExecContext(ctx, `INSERT INTO field_layouts (file_id, version_id, signers, fields, saved_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $6) ON CONFLICT (file_id) DO UPDATE SET version_id = $2, signers = $3, fields = $4, saved_by = $5,
		updated_at = $6`, file, f.CurrentVersionID, signers, fields, v.UserID, now); err != nil {
		return Layout{}, err
	}
	l, _, err := s.layout(ctx, file)
	return l, err
}

// ---- what the send screen needs ----

// SendOptions is what the send screen shows for a matter.
type SendOptions struct {
	Edition        string         `json:"edition"`
	CanSendAnyFile bool           `json:"can_send_any_file"`
	ProMessage     string         `json:"pro_message,omitempty"`
	EditorRun      bool           `json:"editor_run"`
	Templates      []TemplateMap  `json:"templates"`
	Defaults       map[string]any `json:"defaults"`
	Parties        []OptionPerson `json:"parties"`
	FirmUsers      []OptionPerson `json:"firm_users"`
	Tokens         []string       `json:"tokens"`
}

// OptionPerson is a signer the screen can offer. Email and phone are shown only as
// whether they are on file.
type OptionPerson struct {
	ContactID    string `json:"contact_id,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	Name         string `json:"name"`
	Role         string `json:"role"`
	Kind         string `json:"kind"`
	HasEmail     bool   `json:"has_email"`
	HasMobile    bool   `json:"has_mobile"`
	PortalAccess bool   `json:"portal_access"`
}

// SendOptionsFor reads the edition, the mapped templates for the matter's practice area,
// the defaults, the matter's parties and the firm users.
func (s *Server) SendOptionsFor(ctx context.Context, v viewer, matter string) (SendOptions, error) {
	if !v.canEdit() {
		return SendOptions{}, errForbidden
	}
	st, err := s.settings(ctx)
	if err != nil {
		return SendOptions{}, err
	}
	if !st.DocumentsReady() {
		return SendOptions{}, errNoDocuSeal
	}
	m, err := s.core.GetMatter(ctx, v.auth(), matter)
	if err != nil {
		return SendOptions{}, notFoundAs(err)
	}
	o := SendOptions{Edition: st.Edition, CanSendAnyFile: st.Pro(), Templates: []TemplateMap{}, Parties: []OptionPerson{},
		FirmUsers: []OptionPerson{}, Tokens: mapTokens,
		Defaults: map[string]any{"order": st.Order, "expire_days": st.DocExpireDays, "reminder_every_days": st.ReminderEvery,
			"reminder_max": st.ReminderMax, "subject": st.EmailSubject, "message": st.EmailBody}}
	if !st.Pro() {
		o.ProMessage = errNeedsPro.Message
	}
	o.EditorRun, err = s.core.EditorRun(ctx, v.auth())
	if err != nil {
		return SendOptions{}, err
	}
	maps, err := s.templateMaps(ctx, true)
	if err != nil {
		return SendOptions{}, err
	}
	for _, tm := range maps {
		if len(tm.PracticeAreaIDs) == zero || (m.PracticeAreaID != nil && has(tm.PracticeAreaIDs, *m.PracticeAreaID)) {
			o.Templates = append(o.Templates, tm)
		}
	}
	parties, err := s.core.Parties(ctx, v.auth(), matter)
	if err != nil {
		return SendOptions{}, err
	}
	// The core lists parties in no set order. The send form names its signer rows by
	// position, so list them the same way every time: clients first, the primary client
	// before the others, then by party ID.
	sort.SliceStable(parties, func(i, j int) bool {
		a, b := parties[i], parties[j]
		if (a.Role == kindClient) != (b.Role == kindClient) {
			return a.Role == kindClient
		}
		if a.Primary != b.Primary {
			return a.Primary
		}
		return a.ID < b.ID
	})
	// A contact on the matter twice is a client when either role is client, as the send
	// takes them.
	isClient := map[string]bool{}
	for _, p := range parties {
		if p.Role == kindClient {
			isClient[p.ContactID] = true
		}
	}
	seen := map[string]bool{}
	for _, p := range parties {
		if seen[p.ContactID] {
			continue
		}
		seen[p.ContactID] = true
		c, err := s.core.GetContact(ctx, v.auth(), p.ContactID)
		if err != nil {
			continue
		}
		d, err := s.core.ContactDetails(ctx, v.auth(), p.ContactID)
		if err != nil {
			return SendOptions{}, err
		}
		kind := kindOther
		if isClient[p.ContactID] {
			kind = kindClient
		}
		// Portal access counts only for a client party here: the core lets a contact into
		// the portal for this matter only as its client, so access from another matter
		// doesn't let them sign this one there.
		portal := false
		if kind == kindClient {
			access, aerr := s.core.GetClientAccess(ctx, v.auth(), p.ContactID)
			portal = aerr == nil && access.Active
		}
		o.Parties = append(o.Parties, OptionPerson{ContactID: p.ContactID, Name: c.Name(), Role: p.Role, Kind: kind,
			HasEmail: emailRe.MatchString(strings.TrimSpace(d.Email)), HasMobile: e164Re.MatchString(strings.TrimSpace(d.Phone)),
			PortalAccess: portal})
	}
	if users, err := s.core.Directory(ctx, v.auth()); err == nil {
		for _, u := range users {
			if u.Active && u.Staff() {
				o.FirmUsers = append(o.FirmUsers, OptionPerson{UserID: u.ID, Name: u.Name, Role: strings.Join(u.Roles, ", "), Kind: kindFirm,
					HasEmail: emailRe.MatchString(u.WorkEmail)})
			}
		}
	}
	sort.SliceStable(o.FirmUsers, func(i, j int) bool { return o.FirmUsers[i].Name < o.FirmUsers[j].Name })
	return o, nil
}

// SignableFile is a matter file the send screen can pick.
type SignableFile struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	VersionID string `json:"version_id"`
	HasLayout bool   `json:"has_layout"`
}

// SignableFiles lists the matter's PDFs, and its DOCX files when editor:run is granted.
func (s *Server) SignableFiles(ctx context.Context, v viewer, matter string) ([]SignableFile, error) {
	if !v.canEdit() {
		return nil, errForbidden
	}
	if _, err := s.core.GetMatter(ctx, v.auth(), matter); err != nil {
		return nil, notFoundAs(err)
	}
	editor, err := s.core.EditorRun(ctx, v.auth())
	if err != nil {
		return nil, err
	}
	files, err := s.core.MatterFiles(ctx, v.auth(), matter)
	if err != nil {
		return nil, err
	}
	out := []SignableFile{}
	for _, f := range files {
		k := f.Kind()
		if k != "pdf" && !(k == "docx" && editor) {
			continue
		}
		_, found, err := s.layout(ctx, f.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, SignableFile{ID: f.ID, Name: f.Name, Kind: k, VersionID: f.CurrentVersionID, HasLayout: found})
	}
	return out, nil
}
