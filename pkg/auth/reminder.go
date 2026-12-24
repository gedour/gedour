package auth

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"

	"github.com/gedour/gedour/pkg/audit"
	"github.com/gedour/gedour/pkg/db"
)

// Reminder is when a user gets their credential expiry reminders.
type Reminder struct {
	Time string  `json:"time" doc:"Local time of day, HH:MM"`
	TZ   *string `json:"tz" nullable:"true" doc:"IANA time zone; null until the user picks one, read as UTC"`
}

type updateMeInput struct {
	Body struct {
		Reminder struct {
			Time *string `json:"time,omitempty" doc:"Local time of day, HH:MM; absent keeps it"`
			TZ   *string `json:"tz,omitempty" doc:"IANA time zone, e.g. Europe/Paris; absent keeps it"`
		} `json:"reminder"`
	}
}

type updateMeOutput struct {
	Body struct {
		Reminder Reminder `json:"reminder"`
	}
}

var clockRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

func readReminder(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, user, lock string) (Reminder, error) {
	var r Reminder
	if err := q.QueryRow(ctx, `SELECT reminder_at, reminder_tz FROM users WHERE id = $1`+lock, user).Scan(&r.Time, &r.TZ); err != nil {
		return r, fmt.Errorf("read reminder: %w", err)
	}
	return r, nil
}

// updateMe changes the account the session runs as; an admin acting as someone is named in the audit row (023-AC45, 023-AC46).
func (s *Service) updateMe(ctx context.Context, in *updateMeInput) (*updateMeOutput, error) {
	sess, err := sessionOf(ctx)
	if err != nil {
		return nil, err
	}
	at, tz := in.Body.Reminder.Time, in.Body.Reminder.TZ
	var errs []error
	if at != nil && !clockRe.MatchString(*at) {
		errs = append(errs, &huma.ErrorDetail{Location: "body.reminder.time", Message: "a local time as HH:MM, e.g. 14:30", Value: *at})
	}
	if tz != nil {
		// Go reads "" as UTC and "Local" as the server's zone: neither is a place the user picked.
		if _, err := time.LoadLocation(*tz); err != nil || *tz == "" || *tz == "Local" {
			errs = append(errs, &huma.ErrorDetail{Location: "body.reminder.tz", Message: "an IANA time zone, e.g. Europe/Paris", Value: *tz})
		}
	}
	if len(errs) > 0 {
		return nil, huma.Error400BadRequest("invalid settings", errs...)
	}
	out := &updateMeOutput{}
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		before, err := readReminder(ctx, tx, sess.ID, " FOR NO KEY UPDATE")
		if err != nil {
			return err
		}
		after := before
		if at != nil {
			after.Time = *at
		}
		if tz != nil {
			after.TZ = tz
		}
		tag, err := tx.Exec(ctx, `UPDATE users SET reminder_at = $2, reminder_tz = $3 WHERE id = $1 AND purged_at IS NULL`, sess.ID, after.Time, after.TZ)
		if err != nil {
			return fmt.Errorf("store reminder: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return huma.Error409Conflict("the account is purged")
		}
		out.Body.Reminder = after
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: sess.ID, Action: "user.settings_updated", TargetType: "user", TargetID: sess.ID,
			Before: map[string]Reminder{"reminder": before}, After: map[string]Reminder{"reminder": after}})
	})
	if err != nil {
		return nil, s.apiFail("update-me", err)
	}
	return out, nil
}
