package route

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gedour/gedour/pkg/notify"
	"github.com/gedour/gedour/pkg/watch"
)

// expiring is a credential to warn its owner of, with what tells it from its next secret, date or owner.
type expiring struct {
	notify.Expiry
	id, owner string
	nonce     []byte
}

func notices(xs []expiring) []notify.Expiry {
	out := make([]notify.Expiry, len(xs))
	for i, x := range xs {
		out[i] = x.Expiry
	}
	return out
}

// expiringOf lists owner's credentials in their warning period or past their date that a watch uses: those still to
// expire first, soonest first, then the expired ones, latest first (023-AC27 to 023-AC29).
func expiringOf(ctx context.Context, pool *pgxpool.Pool, owner string) ([]expiring, error) {
	// Its own bound: a read that hangs must not use up the send's (023-AC32).
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := pool.Query(ctx, `SELECT c.id::text, c.owner_id::text, c.secret_nonce, c.name, to_char(c.expires_on, 'YYYY-MM-DD'), c.expires_on - `+watch.UTCToday+` AS days
		FROM credentials c WHERE c.owner_id = $1 AND c.expires_on - `+watch.UTCToday+` <= c.expiry_warn_days
			AND EXISTS (SELECT 1 FROM watches w WHERE w.credential_id = c.id)`, owner)
	if err != nil {
		return nil, fmt.Errorf("expiring credentials: %w", err)
	}
	xs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (expiring, error) {
		var x expiring
		err := r.Scan(&x.id, &x.owner, &x.nonce, &x.Name, &x.Date, &x.Days)
		return x, err
	})
	if err != nil {
		return nil, fmt.Errorf("expiring credentials: %w", err)
	}
	slices.SortFunc(xs, comparePressing)
	return xs, nil
}

// comparePressing is expiringOf's order.
func comparePressing(a, b expiring) int {
	past := func(x expiring) int {
		if x.Days < 0 {
			return 1
		}
		return 0
	}
	return cmp.Or(cmp.Compare(past(a), past(b)), cmp.Compare(max(a.Days, -a.Days), max(b.Days, -b.Days)),
		cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.id, b.id))
}

// recordWarned marks xs as announced by an accepted message. One whose secret, date or owner changed since it was
// read stays unannounced (023-AC42). Locked in id order, on its own: credentials come last (AGENTS.md).
func recordWarned(ctx context.Context, pool *pgxpool.Pool, xs []expiring) error {
	if len(xs) == 0 {
		return nil
	}
	ids, owners, dates := make([]string, len(xs)), make([]string, len(xs)), make([]string, len(xs))
	nonces := make([][]byte, len(xs))
	for i, x := range xs {
		ids[i], owners[i], nonces[i], dates[i] = x.id, x.owner, x.nonce, x.Date
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := pool.Exec(ctx, `WITH same AS (SELECT c.id FROM credentials c
				JOIN unnest($1::uuid[], $2::uuid[], $3::bytea[], $4::text[]) x (id, owner, nonce, expires)
					ON x.id = c.id AND x.owner = c.owner_id AND x.nonce = c.secret_nonce AND x.expires::date = c.expires_on
				WHERE c.expiry_warned_at IS NULL ORDER BY c.id FOR NO KEY UPDATE OF c)
			UPDATE credentials c SET expiry_warned_at = now() FROM same WHERE c.id = same.id`, ids, owners, nonces, dates); err != nil {
		return fmt.Errorf("record expiry warning: %w", err)
	}
	return nil
}
