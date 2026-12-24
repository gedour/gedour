package route

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/gedour/gedour/pkg/db"
	"github.com/gedour/gedour/pkg/notify"
	"github.com/gedour/gedour/pkg/secret"
)

const (
	reminderEvery = time.Minute
	// reminderRetry is both the lease of a reminder being sent and the wait after every channel failed.
	reminderRetry = time.Hour
	// reminderTimeout bounds the sends of one pass, well under reminderRetry: no other replica takes them meanwhile.
	reminderTimeout  = 5 * time.Minute
	reminderParallel = 8
	// reminderLockKey is the claim's advisory lock; the purge's and goose's have their own.
	reminderLockKey = 7302301
)

// errTalkHeld skips a Talk channel paused after a 401, or with a delivery being sent, for this try.
var errTalkHeld = errors.New("held: the Nextcloud Talk channel is paused or busy")

// Reminder sends one message for the credentials about to expire that no digest warned of (023). It has no row in
// deliveries, which all belong to an event: its state is on the credentials.
type Reminder struct {
	pool   *pgxpool.Pool
	log    *zap.Logger
	box    *secret.Box
	sender *notify.Sender
	drain  time.Duration
	// clock reads the database's clock, the one replicas agree on; tests set their own.
	clock func(ctx context.Context, tx pgx.Tx) (time.Time, error)
}

// NewReminder builds the loop; on stop, sends in flight get drain to finish.
func NewReminder(pool *pgxpool.Pool, log *zap.Logger, box *secret.Box, sender *notify.Sender, drain time.Duration) *Reminder {
	return &Reminder{pool: pool, log: log, box: box, sender: sender, drain: drain, clock: func(ctx context.Context, tx pgx.Tx) (now time.Time, err error) {
		err = tx.QueryRow(ctx, `SELECT now()`).Scan(&now)
		return now, err
	}}
}

// Run makes a pass every minute until ctx ends.
func (r *Reminder) Run(ctx context.Context) {
	tick := time.NewTicker(reminderEvery)
	defer tick.Stop()
	for {
		r.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// remindAt is when the reminder of a credential expiring on date leaves: at the user's time, hm in loc, on the day half
// of its warn days are left, rounded up, and no later than the start of the date, when some forges refuse the token.
func remindAt(date time.Time, warn int, hm string, loc *time.Location) time.Time {
	day := date.AddDate(0, 0, -(warn+1)/2)
	at, _ := time.Parse("15:04", hm)
	t := wallTime(day.Year(), day.Month(), day.Day(), at.Hour(), at.Minute(), loc)
	if t.After(date) {
		return date
	}
	return t
}

// dueAt lists the credentials whose reminder time has come at now, among those cond keeps ($2 is arg).
func (r *Reminder) dueAt(ctx context.Context, tx pgx.Tx, now time.Time, cond string, arg any) ([]expiring, error) {
	// One day more than the half: a zone ahead of UTC reaches its time on the day before.
	rows, err := tx.Query(ctx, `SELECT c.id::text, c.owner_id::text, c.secret_nonce, c.name, c.expires_on, c.expires_on - d.today, c.expiry_warn_days, u.reminder_at, COALESCE(u.reminder_tz, 'UTC')
		FROM credentials c JOIN users u ON u.id = c.owner_id, (SELECT ($1::timestamptz AT TIME ZONE 'UTC')::date AS today) d
		WHERE u.disabled_at IS NULL AND c.expires_on - d.today BETWEEN 0 AND (c.expiry_warn_days + 1) / 2 + 1
			AND EXISTS (SELECT 1 FROM watches w WHERE w.credential_id = c.id) AND `+cond, now, arg)
	if err != nil {
		return nil, err
	}
	var out []expiring
	var x expiring
	var date time.Time
	var warn int
	var hm, tz string
	_, err = pgx.ForEachRow(rows, []any{&x.id, &x.owner, &x.nonce, &x.Name, &date, &x.Days, &warn, &hm, &tz}, func() error {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			r.log.Warn("reminder_zone_unknown", zap.String("user_id", x.owner), zap.String("tz", tz), zap.Error(err))
			loc = time.UTC
		}
		if now.Before(remindAt(date, warn, hm, loc)) {
			return nil
		}
		due := x
		due.Date = date.Format(time.DateOnly)
		out = append(out, due)
		return nil
	})
	return out, err
}

// claim takes the credentials due a reminder, by owner, and moves their next try one hour ahead (023-AC37, 023-AC40, 023-AC43).
func (r *Reminder) claim(ctx context.Context) (map[string][]expiring, error) {
	var out map[string][]expiring
	err := db.InTx(ctx, r.pool, func(tx pgx.Tx) error {
		out = map[string][]expiring{}
		var free bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, reminderLockKey).Scan(&free); err != nil || !free {
			return err // another replica is at it
		}
		now, err := r.clock(ctx, tx)
		if err != nil {
			return err
		}
		xs, err := r.dueAt(ctx, tx, now, `c.expiry_warned_at IS NULL AND (c.expiry_notice_at IS NULL OR c.expiry_notice_at <= $2)
			ORDER BY c.id FOR NO KEY UPDATE OF c`, now)
		if err != nil {
			return err
		}
		var ids []string
		for _, x := range xs {
			ids = append(ids, x.id)
			out[x.owner] = append(out[x.owner], x)
		}
		if len(ids) == 0 {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE credentials SET expiry_notice_at = $2 WHERE id = ANY($1)`, ids, now.Add(reminderRetry))
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("claim reminders: %w", err)
	}
	for _, xs := range out {
		slices.SortFunc(xs, comparePressing)
	}
	return out, nil
}

// stillDue reads xs, claimed from owner, again: the wait for a slot can outlast what made them due. A warning recorded
// since does not count, as another channel of the same pass may have sent it.
func (r *Reminder) stillDue(ctx context.Context, owner string, xs []expiring) ([]expiring, error) {
	var out []expiring
	err := db.InTx(ctx, r.pool, func(tx pgx.Tx) error {
		now, err := r.clock(ctx, tx)
		if err != nil {
			return err
		}
		out, err = r.dueAt(ctx, tx, now, `c.owner_id = $2`, owner)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("check reminders: %w", err)
	}
	out = slices.DeleteFunc(out, func(c expiring) bool {
		return !slices.ContainsFunc(xs, func(x expiring) bool { return x.id == c.id && x.Date == c.Date && bytes.Equal(x.nonce, c.nonce) })
	})
	slices.SortFunc(out, comparePressing)
	return out, nil
}

// channels are where owner's reminder goes: the digest rules' channels, or all the rules' without any (023-AC39).
func (r *Reminder) channels(ctx context.Context, owner string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `WITH ch AS (SELECT c.id, bool_or(ru.delivery = 'digest') AS digest
				FROM rules ru JOIN rule_channels rc ON rc.rule_id = ru.id JOIN channels c ON c.id = rc.channel_id AND c.owner_id = ru.owner_id
				WHERE ru.owner_id = $1 AND ru.enabled AND c.type = ANY($2) GROUP BY c.id)
			SELECT id::text FROM ch WHERE digest OR NOT EXISTS (SELECT 1 FROM ch WHERE digest) ORDER BY id`, owner, digestTypes)
	if err != nil {
		return nil, fmt.Errorf("reminder channels: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reminder channels: %w", err)
	}
	return ids, nil
}

// pass sends the reminders due now and waits for them. What a stop cuts, or no channel took, is tried again in an hour.
func (r *Reminder) pass(stop context.Context) {
	due, err := r.claim(stop)
	if err != nil {
		if stop.Err() == nil {
			r.log.Error("reminder_claim_failed", zap.Error(err))
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(stop), reminderTimeout)
	defer cancel()
	defer context.AfterFunc(stop, func() { time.AfterFunc(r.drain, cancel) })()
	sem := make(chan struct{}, reminderParallel)
	var wg sync.WaitGroup
	for owner, xs := range due {
		chans, err := r.channels(ctx, owner)
		if err != nil {
			r.log.Error("reminder_channels_failed", zap.String("user_id", owner), zap.Error(err))
			continue
		}
		for _, id := range chans {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				xs, err := r.stillDue(ctx, owner, xs)
				if err != nil {
					r.log.Info("reminder_failed", zap.String("channel_id", id), zap.Error(err))
					return
				}
				if len(xs) == 0 {
					return
				}
				log := r.log.With(zap.String("channel_id", id), zap.Int("credentials", len(xs)))
				if err := r.send(ctx, id, xs); err != nil {
					log.Info("reminder_failed", zap.Error(err))
					return
				}
				log.Info("reminder_sent")
				if err := recordWarned(context.WithoutCancel(ctx), r.pool, xs); err != nil {
					log.Error("credential_expiry_record_failed", zap.Error(err))
				}
			})
		}
	}
	wg.Wait()
}

// send is one channel's reminder; nil once the channel, or one Web Push device at least, accepted it (023-AC41).
func (r *Reminder) send(ctx context.Context, channel string, xs []expiring) error {
	ch, err := loadChannel(ctx, r.pool, r.box, channel)
	if err != nil {
		return err
	}
	switch ch.Type {
	case notify.TypeWebPush:
		n, err := pushFanOut(ctx, r.pool, r.box, r.sender, ch, nil, func(c notify.WebPushConfig) ([]byte, string) {
			return notify.PushExpiryPayload(notices(xs), ch.ID, c.Silent), notify.PushUrgency(c.Silent, nil)
		})
		if n > 0 {
			return nil
		}
		return err
	case notify.TypeNextcloudTalk:
		var held bool
		if err := r.pool.QueryRow(ctx, `SELECT `+talkPausedSQL+` OR EXISTS (SELECT 1 FROM deliveries WHERE channel_id = $1 AND leased_until > now())`,
			channel, talkPause.Seconds()).Scan(&held); err != nil {
			return fmt.Errorf("talk hold: %w", err)
		}
		if held {
			return errTalkHeld
		}
	}
	return r.sender.SendExpiry(ctx, ch, notices(xs))
}
