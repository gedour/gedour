package watch

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/gedour/gedour/pkg/audit"
	"github.com/gedour/gedour/pkg/db"
	"github.com/gedour/gedour/pkg/secret"
)

// Credential is a stored credential as the API returns it: its metadata and how its watches are doing.
type Credential struct {
	CredentialSpec
	FailingCount  int  `json:"failing_count" doc:"Unpaused watches using this credential whose last run failed"`
	PendingCount  int  `json:"pending_count" doc:"Unpaused watches using this credential that are due, running or held by a rate limit; 0 for a disabled owner"`
	ExpiresInDays *int `json:"expires_in_days" nullable:"true" doc:"Days from today to expires_on, in UTC; negative once expired, null without a date"`
	// Out of CredentialSpec: the audit log cannot erase a secret pasted here by mistake (023-AC25).
	Note string `json:"note" doc:"Free text, stored in clear"`
}

// CredentialSpec is a stored secret's metadata. It has no field for the secret itself, so neither the API
// nor the audit log (which records this type) can carry it. 001-AC6.
type CredentialSpec struct {
	ID             string    `json:"id" format:"uuid"`
	Name           string    `json:"name"`
	Kind           string    `json:"kind" enum:"github_token,gitlab_token,registry_basic"`
	Username       *string   `json:"username" nullable:"true" doc:"registry_basic only"`
	Last4          string    `json:"last4" doc:"Last 4 characters of the secret; empty for secrets under 16 characters"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	UsedByCount    int       `json:"used_by_count" doc:"Watches using this credential"`
	ExpiresOn      *string   `json:"expires_on" format:"date" nullable:"true" doc:"When the secret expires, as typed by the user"`
	ExpiryWarnDays int       `json:"expiry_warn_days" doc:"Days before expires_on the warning starts"`
}

// credentialChange is a changed credential as the audit log records it.
type credentialChange struct {
	CredentialSpec
	NoteChanged bool `json:"note_changed"`
}

const defaultWarnDays = 14

// credentialSettings are the optional fields a user may edit without the secret.
type credentialSettings struct {
	expiresOn *string
	warnDays  int
	note      string
}

func (c Credential) settings() credentialSettings {
	return credentialSettings{expiresOn: c.ExpiresOn, warnDays: c.ExpiryWarnDays, note: c.Note}
}

// with applies the fields a request sent over s: nil keeps, an empty date or note clears.
func (s credentialSettings) with(expiresOn *string, warnDays *int, note *string) (credentialSettings, []error) {
	var errs []error
	if expiresOn != nil {
		s.expiresOn = nil
		if *expiresOn != "" {
			// PostgreSQL has no year 0.
			if d, err := time.Parse(time.DateOnly, *expiresOn); err != nil || d.Year() < 1 {
				errs = append(errs, &huma.ErrorDetail{Location: "body.expires_on", Message: "a date as YYYY-MM-DD, or empty for none", Value: *expiresOn})
			}
			s.expiresOn = expiresOn
		}
	}
	if warnDays != nil {
		s.warnDays = *warnDays
	}
	if note != nil {
		if strings.Contains(*note, "\x00") {
			errs = append(errs, &huma.ErrorDetail{Location: "body.note", Message: "must not hold a NUL byte"})
		}
		s.note = *note
	}
	return s, errs
}

type credentialOutput struct {
	Body Credential
}

type listCredentialsInput struct {
	Kind string `query:"kind" enum:"github_token,gitlab_token,registry_basic" doc:"Only credentials of this kind"`
}

type listCredentialsOutput struct {
	Body struct {
		Items []Credential `json:"items" doc:"Sorted by name"`
	}
}

type createCredentialInput struct {
	Body struct {
		Name           string  `json:"name" minLength:"1" maxLength:"200"`
		Kind           string  `json:"kind" enum:"github_token,gitlab_token,registry_basic"`
		Username       string  `json:"username,omitempty" maxLength:"256" doc:"Required for registry_basic, refused otherwise"`
		Secret         string  `json:"secret" minLength:"8" maxLength:"8192" doc:"Write-only, never returned"`
		ExpiresOn      *string `json:"expires_on,omitempty" doc:"Date the secret expires, YYYY-MM-DD; absent or empty: none"`
		ExpiryWarnDays *int    `json:"expiry_warn_days,omitempty" minimum:"1" maximum:"365" doc:"Days before expires_on the warning starts; 14 by default"`
		Note           *string `json:"note,omitempty" maxLength:"1000" doc:"Free text, stored in clear: no secret here"`
	}
}

type updateCredentialInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		ExpiresOn      *string `json:"expires_on,omitempty" doc:"YYYY-MM-DD; empty clears it, absent keeps it"`
		ExpiryWarnDays *int    `json:"expiry_warn_days,omitempty" minimum:"1" maximum:"365" doc:"Days before expires_on the warning starts"`
		Note           *string `json:"note,omitempty" maxLength:"1000" doc:"Free text, stored in clear: no secret here; empty clears it"`
	}
}

type rotateSecretInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Secret         string  `json:"secret" minLength:"8" maxLength:"8192" doc:"Write-only, never returned"`
		Username       *string `json:"username,omitempty" maxLength:"256" doc:"registry_basic only; absent keeps the stored one"`
		ExpiresOn      *string `json:"expires_on,omitempty" doc:"Date the new secret expires, YYYY-MM-DD; absent or empty: none, the old date never stays"`
		ExpiryWarnDays *int    `json:"expiry_warn_days,omitempty" minimum:"1" maximum:"365" doc:"Absent keeps the stored one"`
		Note           *string `json:"note,omitempty" maxLength:"1000" doc:"Absent keeps the stored one"`
	}
}

// UTCToday is today in UTC in SQL, whatever the database session's zone: expiry dates are counted in UTC, as forges do.
const UTCToday = `(now() AT TIME ZONE 'UTC')::date`

//nolint:gosec // G101 false positive: a query, not a credential
const credentialSelect = `SELECT c.id::text, c.name, c.kind, c.username, c.last4, c.created_at, c.updated_at,
		n.used, n.failing, CASE WHEN EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND u.disabled_at IS NULL) THEN n.pending ELSE 0 END,
		to_char(c.expires_on, 'YYYY-MM-DD'), c.expiry_warn_days, c.expires_on - ` + UTCToday + `, c.note
	FROM credentials c CROSS JOIN LATERAL (SELECT count(*) AS used,
			count(*) FILTER (WHERE NOT w.paused AND w.last_status = 'error') AS failing,
			count(*) FILTER (WHERE NOT w.paused AND (w.next_run_at <= now() OR w.leased_until > now() OR w.last_status = 'rate_limited')) AS pending
		FROM watches w WHERE w.credential_id = c.id) n
	WHERE c.owner_id = @owner`

// last4 shows a hint of long secrets only: 4 characters of a short password give too much away.
func last4(s string) string {
	if utf8.RuneCountInString(s) < 16 {
		return ""
	}
	r := []rune(s)
	return string(r[len(r)-4:])
}

// ownCredential loads one of owner's credentials; anyone else's is a 404, like a missing one.
// Row lock strengths for ownCredential. A rotation leaves the key alone, so it must not block a session attach
// (FOR KEY SHARE); a key attach also takes NO KEY UPDATE and serializes with it; a delete waits for every attach in flight.
const (
	lockNone      = ""
	lockNoKeyUpd  = " FOR NO KEY UPDATE OF c"
	lockForDelete = " FOR UPDATE OF c"
)

func ownCredential(ctx context.Context, q querier, owner, id, lock string) (Credential, error) {
	sql := credentialSelect + " AND c.id = @id" + lock
	rows, err := q.Query(ctx, sql, pgx.NamedArgs{"owner": owner, "id": id})
	if err != nil {
		return Credential{}, err
	}
	cs, err := scanCredentials(rows)
	if err != nil {
		return Credential{}, err
	}
	if len(cs) == 0 {
		return Credential{}, huma.Error404NotFound("credential not found")
	}
	return cs[0], nil
}

func scanCredentials(rows pgx.Rows) ([]Credential, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Credential, error) {
		var c Credential
		err := r.Scan(&c.ID, &c.Name, &c.Kind, &c.Username, &c.Last4, &c.CreatedAt, &c.UpdatedAt, &c.UsedByCount, &c.FailingCount, &c.PendingCount,
			&c.ExpiresOn, &c.ExpiryWarnDays, &c.ExpiresInDays, &c.Note)
		return c, err
	})
}

func (s *Service) registerCredentials(api huma.API) {
	tags := []string{"credentials"}
	huma.Register(api, huma.Operation{
		OperationID: "list-credentials", Method: http.MethodGet, Path: "/api/v1/credentials",
		Summary: "The caller's credentials; secrets are never returned", Tags: tags,
	}, s.listCredentials)
	huma.Register(api, huma.Operation{
		OperationID: "get-credential", Method: http.MethodGet, Path: "/api/v1/credentials/{id}",
		Summary: "One of the caller's credentials", Tags: tags,
	}, func(ctx context.Context, in *idPath) (*credentialOutput, error) {
		me, err := s.me(ctx)
		if err != nil {
			return nil, err
		}
		c, err := ownCredential(ctx, s.pool, me, in.ID, lockNone)
		if err != nil {
			return nil, s.fail("get-credential", err)
		}
		return &credentialOutput{Body: c}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "create-credential", Method: http.MethodPost, Path: "/api/v1/credentials",
		Summary: "Store a credential, encrypted at rest", Tags: tags, DefaultStatus: http.StatusCreated,
	}, s.createCredential)
	huma.Register(api, huma.Operation{
		OperationID: "rotate-credential-secret", Method: http.MethodPut, Path: "/api/v1/credentials/{id}/secret",
		Summary: "Replace a credential's secret and run its unpaused watches now", Tags: tags,
	}, s.rotateSecret)
	huma.Register(api, huma.Operation{
		OperationID: "update-credential", Method: http.MethodPatch, Path: "/api/v1/credentials/{id}",
		Summary: "Change a credential's expiry date, warning days or note; the secret and the watches stay", Tags: tags,
	}, s.updateCredential)
	huma.Register(api, huma.Operation{
		OperationID: "delete-credential", Method: http.MethodDelete, Path: "/api/v1/credentials/{id}",
		Summary: "Delete a credential no watch uses", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, s.deleteCredential)
}

func (s *Service) listCredentials(ctx context.Context, in *listCredentialsInput) (*listCredentialsOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	sql := credentialSelect
	args := pgx.NamedArgs{"owner": me}
	if in.Kind != "" {
		sql += " AND c.kind = @kind"
		args["kind"] = in.Kind
	}
	rows, err := s.pool.Query(ctx, sql+" ORDER BY lower(c.name), c.id", args)
	if err != nil {
		return nil, s.fail("list-credentials", err)
	}
	out := &listCredentialsOutput{}
	if out.Body.Items, err = scanCredentials(rows); err != nil {
		return nil, s.fail("list-credentials", err)
	}
	if out.Body.Items == nil {
		out.Body.Items = []Credential{}
	}
	return out, nil
}

const usernameRefused = "only registry_basic credentials have a username"

// usernameError says what is wrong with a trimmed username for kind; empty when it fits.
func usernameError(kind, u string) string {
	switch {
	case strings.Contains(u, "\x00"):
		return "must not hold a NUL byte"
	case kind == CredRegistryBasic && u == "":
		return "required for registry_basic"
	case kind != CredRegistryBasic && u != "":
		return usernameRefused
	}
	return ""
}

func (s *Service) createCredential(ctx context.Context, in *createCredentialInput) (*credentialOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	name := strings.TrimSpace(b.Name)
	var errs []error
	if name == "" {
		errs = append(errs, &huma.ErrorDetail{Location: "body.name", Message: "must not be blank"})
	}
	var username *string
	u := strings.TrimSpace(b.Username)
	if msg := usernameError(b.Kind, u); msg != "" {
		errs = append(errs, &huma.ErrorDetail{Location: "body.username", Message: msg})
	} else if u != "" {
		username = &u
	}
	set, serrs := credentialSettings{warnDays: defaultWarnDays}.with(b.ExpiresOn, b.ExpiryWarnDays, b.Note)
	errs = append(errs, serrs...)
	if len(errs) > 0 {
		return nil, huma.Error400BadRequest("invalid credential", errs...)
	}
	id := uuid.NewString()
	ct, nonce := s.box.Seal([]byte(b.Secret), []byte(id))
	var c Credential
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO credentials (id, owner_id, name, kind, username, secret_ciphertext, secret_nonce, key_version, last4,
				expires_on, expiry_warn_days, note)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text::date, $11, $12)`, id, me, name, b.Kind, username, ct, nonce, secret.KeyVersion, last4(b.Secret),
			set.expiresOn, set.warnDays, set.note)
		if isUniqueViolation(err) {
			return huma.Error409Conflict("a credential with this name exists",
				&huma.ErrorDetail{Location: "body.name", Message: "you already have a credential with this name", Value: name})
		}
		if err != nil {
			return err
		}
		if c, err = ownCredential(ctx, tx, me, id, lockNone); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "credential.created", TargetType: "credential", TargetID: id, After: c.CredentialSpec})
	})
	if err != nil {
		return nil, s.fail("create-credential", err)
	}
	return &credentialOutput{Body: c}, nil
}

func (s *Service) rotateSecret(ctx context.Context, in *rotateSecretInput) (*credentialOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	ct, nonce := s.box.Seal([]byte(in.Body.Secret), []byte(in.ID))
	var after Credential
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Watches before their credential (AGENTS.md): a transfer, a purge or a key's retarget holds the watch and waits for the credential.
		rows, err := tx.Query(ctx, `SELECT id::text FROM watches WHERE credential_id = $1 AND owner_id = $2 AND NOT paused ORDER BY watches.id FOR NO KEY UPDATE`, in.ID, me)
		if err != nil {
			return err
		}
		watches, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		before, err := ownCredential(ctx, tx, me, in.ID, lockNoKeyUpd)
		if err != nil {
			return err
		}
		// From no date: the stored one was the old secret's.
		set, errs := credentialSettings{warnDays: before.ExpiryWarnDays, note: before.Note}.with(in.Body.ExpiresOn, in.Body.ExpiryWarnDays, in.Body.Note)
		username := before.Username
		if in.Body.Username != nil {
			u := strings.TrimSpace(*in.Body.Username)
			if msg := usernameError(before.Kind, u); msg != "" || before.Kind != CredRegistryBasic {
				errs = append(errs, &huma.ErrorDetail{Location: "body.username", Message: cmp.Or(msg, usernameRefused)})
			}
			username = &u
		}
		if len(errs) > 0 {
			return huma.Error400BadRequest("invalid credential", errs...)
		}
		if _, err := tx.Exec(ctx, `UPDATE credentials SET secret_ciphertext = $2, secret_nonce = $3, key_version = $4, last4 = $5, username = $6,
				expires_on = $7::text::date, expiry_warn_days = $8, note = $9, expiry_warned_at = NULL, expiry_notice_at = NULL, updated_at = now()
			WHERE id = $1`, in.ID, ct, nonce, secret.KeyVersion, last4(in.Body.Secret), username, set.expiresOn, set.warnDays, set.note); err != nil {
			return err
		}
		// Only the rows locked above: selecting by credential again could wait on a watch attached since, under the credential's lock.
		if _, err := tx.Exec(ctx, `UPDATE watches SET next_run_at = now() WHERE id = ANY($1)`, watches); err != nil {
			return err
		}
		if after, err = ownCredential(ctx, tx, me, in.ID, lockNone); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "credential.secret_rotated", TargetType: "credential", TargetID: in.ID,
			Before: before.CredentialSpec, After: credentialChange{after.CredentialSpec, after.Note != before.Note}})
	})
	if err != nil {
		return nil, s.fail("rotate-credential-secret", err)
	}
	return &credentialOutput{Body: after}, nil
}

func (s *Service) updateCredential(ctx context.Context, in *updateCredentialInput) (*credentialOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	var after Credential
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		before, err := ownCredential(ctx, tx, me, in.ID, lockNoKeyUpd)
		if err != nil {
			return err
		}
		set, errs := before.settings().with(in.Body.ExpiresOn, in.Body.ExpiryWarnDays, in.Body.Note)
		if len(errs) > 0 {
			return huma.Error400BadRequest("invalid credential", errs...)
		}
		// A new date starts its warnings over.
		if _, err := tx.Exec(ctx, `UPDATE credentials SET expires_on = $2::text::date, expiry_warn_days = $3, note = $4, updated_at = now(),
				expiry_warned_at = CASE WHEN expires_on IS NOT DISTINCT FROM $2::text::date THEN expiry_warned_at END,
				expiry_notice_at = CASE WHEN expires_on IS NOT DISTINCT FROM $2::text::date THEN expiry_notice_at END
			WHERE id = $1`, in.ID, set.expiresOn, set.warnDays, set.note); err != nil {
			return err
		}
		if after, err = ownCredential(ctx, tx, me, in.ID, lockNone); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "credential.updated", TargetType: "credential", TargetID: in.ID,
			Before: before.CredentialSpec, After: credentialChange{after.CredentialSpec, after.Note != before.Note}})
	})
	if err != nil {
		return nil, s.fail("update-credential", err)
	}
	return &credentialOutput{Body: after}, nil
}

func (s *Service) deleteCredential(ctx context.Context, in *idPath) (*struct{}, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		before, err := ownCredential(ctx, tx, me, in.ID, lockForDelete)
		if err != nil {
			return err
		}
		// A credential only attaches to its owner's watches, so every user of it is visible to the caller.
		rows, err := tx.Query(ctx, `SELECT name FROM watches WHERE credential_id = $1 AND owner_id = $2 ORDER BY lower(name)`, in.ID, me)
		if err != nil {
			return err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(names) > 0 {
			details := make([]error, len(names))
			for i, n := range names {
				details[i] = &huma.ErrorDetail{Location: "watches", Message: "uses this credential", Value: n}
			}
			return huma.Error409Conflict("used by "+strings.Join(names, ", ")+": detach it from these watches first", details...)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM credentials WHERE id = $1`, in.ID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "credential.deleted", TargetType: "credential", TargetID: in.ID, Before: before.CredentialSpec})
	})
	if err != nil {
		return nil, s.fail("delete-credential", err)
	}
	return nil, nil
}
