package route

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/gedour/gedour/pkg/audit"
	"github.com/gedour/gedour/pkg/db"
	"github.com/gedour/gedour/pkg/filter"
	"github.com/gedour/gedour/pkg/notify"
	"github.com/gedour/gedour/pkg/script"
	"github.com/gedour/gedour/pkg/watch"
)

// MaxRuleChannels caps the channels of one rule.
const MaxRuleChannels = 20

// previewEvents is how many recent events a preview evaluates.
const previewEvents = 20

const (
	priorityNormal = "normal"
	priorityHigh   = "high"
)

// Rule is a routing rule: events of its scope that pass its filter go to the owner's inbox and channels.
type Rule struct {
	ID         string          `json:"id" format:"uuid"`
	Name       string          `json:"name"`
	WatchIDs   []string        `json:"watch_ids" doc:"Sorted; empty: every watch of the owner"`
	Watches    []RuleWatch     `json:"watches" doc:"The listed watches, sorted like watch_ids"`
	WatchID    *string         `json:"watch_id" format:"uuid" nullable:"true" deprecated:"true" doc:"Deprecated, use watch_ids: the watch of a one-watch rule, null for all watches and for several; a reader of this field alone takes a several-watch rule for all watches"`
	WatchName  *string         `json:"watch_name" nullable:"true" deprecated:"true" doc:"Deprecated, use watches: the name of a one-watch rule's watch, null otherwise or while the owner no longer owns it"`
	Filter     string          `json:"filter" doc:"expr expression over event and watch; empty matches every event"`
	Enabled    bool            `json:"enabled"`
	Priority   string          `json:"priority" enum:"normal,high" doc:"high marks the inbox items of the events this rule takes; set at routing, existing items keep theirs"`
	ChannelIDs []string        `json:"channel_ids" doc:"Channels besides the inbox, which is always on"`
	Delivery   string          `json:"delivery" enum:"immediate,digest" doc:"digest: Telegram, Nextcloud Talk, email and Web Push channels get this rule's events in one message at the schedule's times; webhook and script channels still get each at once"`
	Schedule   []ScheduleEntry `json:"schedule" doc:"Digest: the send times, sorted, one per time; empty when immediate"`
	TZ         string          `json:"tz" doc:"Digest: the IANA time zone of schedule; empty when immediate"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

type ruleOutput struct {
	Body Rule
}

type listRulesOutput struct {
	Body struct {
		Items []Rule `json:"items" doc:"Sorted by name"`
	}
}

type createRuleInput struct {
	Body struct {
		Name       string               `json:"name" minLength:"1" maxLength:"200"`
		WatchIDs   []string             `json:"watch_ids,omitempty" maxItems:"500" doc:"The caller's watches; absent or empty for all of them"`
		WatchID    *string              `json:"watch_id,omitempty" deprecated:"true" doc:"Deprecated, use watch_ids: one of the caller's watches, empty for all of them; not with watch_ids"`
		Filter     string               `json:"filter,omitempty" maxLength:"2000"`
		Enabled    *bool                `json:"enabled,omitempty" doc:"Defaults to true"`
		Priority   string               `json:"priority,omitempty" enum:"normal,high" default:"normal"`
		ChannelIDs []string             `json:"channel_ids,omitempty" maxItems:"20" doc:"The caller's channels"`
		Delivery   string               `json:"delivery,omitempty" enum:"immediate,digest" default:"immediate" doc:"digest needs schedule, and priority normal"`
		Schedule   []ScheduleEntryInput `json:"schedule,omitempty" maxItems:"168" doc:"Digest only: 1 to 24 distinct times; entries of one time merge their days"`
		TZ         string               `json:"tz,omitempty" doc:"Digest only: IANA time zone, default UTC"`
	}
}

type updateRuleInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Name       *string              `json:"name,omitempty" minLength:"1" maxLength:"200"`
		WatchIDs   []string             `json:"watch_ids,omitempty" maxItems:"500" doc:"Replaces the list; [] for all the caller's watches; absent keeps it"`
		WatchID    *string              `json:"watch_id,omitempty" deprecated:"true" doc:"Deprecated, use watch_ids: one watch, empty string for all the caller's watches; not with watch_ids"`
		Filter     *string              `json:"filter,omitempty" maxLength:"2000"`
		Enabled    *bool                `json:"enabled,omitempty"`
		Priority   *string              `json:"priority,omitempty" enum:"normal,high"`
		ChannelIDs []string             `json:"channel_ids,omitempty" maxItems:"20" doc:"Replaces the list; [] keeps the inbox only"`
		Delivery   *string              `json:"delivery,omitempty" enum:"immediate,digest" doc:"immediate clears schedule and tz"`
		Schedule   []ScheduleEntryInput `json:"schedule,omitempty" maxItems:"168" doc:"Digest only: replaces the whole schedule"`
		TZ         *string              `json:"tz,omitempty" doc:"Digest only: empty string for UTC"`
	}
}

type previewInput struct {
	Body struct {
		WatchIDs []string `json:"watch_ids,omitempty" maxItems:"500" doc:"Scope like a rule's; absent or empty for all the caller's watches"`
		WatchID  *string  `json:"watch_id,omitempty" deprecated:"true" doc:"Deprecated, use watch_ids: one watch, empty for all; not with watch_ids"`
		Filter   string   `json:"filter" maxLength:"2000"`
	}
}

// WatchRef names a watch inside another resource.
type WatchRef struct {
	ID   string `json:"id" format:"uuid"`
	Name string `json:"name"`
	Kind string `json:"kind" enum:"github_repo,github_pr,github_issue,github_discussion,github_schedules,gitlab_release,gitlab_mr,oci_tags"`
}

// PreviewItem is the outcome of a filter on one recent event.
type PreviewItem struct {
	Event   watch.Event `json:"event"`
	Watch   WatchRef    `json:"watch"`
	Matched bool        `json:"matched"`
	Error   string      `json:"error,omitempty" doc:"Evaluation error; the rule would treat the event as not matching"`
}

type referenceOutput struct {
	Body filter.Ref
}

type previewOutput struct {
	Body struct {
		Items []PreviewItem `json:"items" doc:"The last 20 events in scope, newest first"`
	}
}

type testRuleInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		EventID int64 `json:"event_id" minimum:"1" doc:"An event of the rule's scope; the filter is not checked"`
	}
}

// RuleTestItem is the outcome of a rule test on one of its channels.
type RuleTestItem struct {
	ChannelID   string `json:"channel_id" format:"uuid"`
	ChannelName string `json:"channel_name"`
	SendOutcome
}

type testRuleOutput struct {
	Body struct {
		Items []RuleTestItem `json:"items" doc:"One per channel of the rule, in the rule's channel order"`
	}
}

const ruleTestLate = "not sent: the test ran out of time before this channel"

const ruleTestGone = "channel deleted since the test started"

// RuleWatch is a watch a rule lists.
type RuleWatch struct {
	ID   string  `json:"id" format:"uuid"`
	Name *string `json:"name" nullable:"true" doc:"Null while the rule's owner does not own this watch"`
}

// ruleSelect names a rule's watches only while the rule's owner owns them.
var ruleSelect = `SELECT r.id::text, r.name,
		COALESCE((SELECT array_agg(rw.watch_id::text ORDER BY rw.watch_id) FROM rule_watches rw WHERE rw.rule_id = r.id), '{}'),
		COALESCE((SELECT array_agg(w.name ORDER BY rw.watch_id) FROM rule_watches rw
			LEFT JOIN watches w ON w.id = rw.watch_id AND ` + watch.ReadableSQL("w", "@owner") + ` WHERE rw.rule_id = r.id), '{}'),
		r.filter, r.enabled, r.priority,
		COALESCE((SELECT array_agg(rc.channel_id::text ORDER BY rc.channel_id) FROM rule_channels rc WHERE rc.rule_id = r.id), '{}'),
		r.delivery, COALESCE(r.digest_at, '{}'), ` + digestDaysSQL + `, COALESCE(r.digest_tz, ''), r.created_at, r.updated_at
	FROM rules r
	WHERE r.owner_id = @owner`

func scanRules(rows pgx.Rows) ([]Rule, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Rule, error) {
		var x Rule
		var names []*string
		var s schedule
		if err := r.Scan(&x.ID, &x.Name, &x.WatchIDs, &names, &x.Filter, &x.Enabled, &x.Priority, &x.ChannelIDs, &x.Delivery, &s.At, &s.Days, &x.TZ, &x.CreatedAt, &x.UpdatedAt); err != nil {
			return x, err
		}
		x.Schedule = s.entries()
		x.Watches = make([]RuleWatch, len(x.WatchIDs))
		for i, id := range x.WatchIDs {
			x.Watches[i] = RuleWatch{ID: id, Name: names[i]}
		}
		if len(x.Watches) == 1 {
			x.WatchID, x.WatchName = &x.Watches[0].ID, x.Watches[0].Name
		}
		return x, nil
	})
}

func ownRule(ctx context.Context, q querier, owner, id string, lock bool) (Rule, error) {
	args := pgx.NamedArgs{"owner": owner, "id": id}
	if lock {
		// A statement of its own: the read below then sees what an edit committed while this lock waited.
		rows, err := q.Query(ctx, `SELECT 1 FROM rules WHERE id = @id AND owner_id = @owner FOR UPDATE`, args)
		if err != nil {
			return Rule{}, err
		}
		if locked, err := pgx.CollectRows(rows, pgx.RowTo[int]); err != nil || len(locked) == 0 {
			if err == nil {
				err = huma.Error404NotFound("rule not found")
			}
			return Rule{}, err
		}
	}
	rows, err := q.Query(ctx, ruleSelect+" AND r.id = @id", args)
	if err != nil {
		return Rule{}, err
	}
	rs, err := scanRules(rows)
	if err != nil {
		return Rule{}, err
	}
	if len(rs) == 0 {
		return Rule{}, huma.Error404NotFound("rule not found")
	}
	return rs[0], nil
}

// filterError is the 400 of a filter that does not compile, its position in the detail's value.
func filterError(src string) error {
	_, err := filter.Compile(src)
	var fe *filter.Error
	if !errors.As(err, &fe) {
		return nil
	}
	return &huma.ErrorDetail{Location: "body.filter", Message: fe.Error(), Value: map[string]int{"line": fe.Line, "column": fe.Column}}
}

// ruleSchedule validates a rule's delivery against its priority: nil for immediate (012-AC13, 012-AC14).
func ruleSchedule(delivery, priority string, entries []ScheduleEntryInput, tz string) (*schedule, []error) {
	if delivery != deliveryDigest {
		var errs []error
		if len(entries) > 0 {
			errs = append(errs, &huma.ErrorDetail{Location: "body.schedule", Message: "only with delivery digest", Value: entries})
		}
		if tz != "" {
			errs = append(errs, &huma.ErrorDetail{Location: "body.tz", Message: "only with delivery digest", Value: tz})
		}
		return nil, errs
	}
	s, errs := checkSchedule(entries, tz)
	if priority == priorityHigh {
		errs = append(errs, &huma.ErrorDetail{Location: "body.delivery", Message: "a high priority rule already sends at once: digest needs priority normal", Value: delivery})
	}
	return s, errs
}

// scheduleArgs are a schedule's digest_at, digest_days and digest_tz column values, NULL for immediate.
func scheduleArgs(s *schedule) (at []string, days []int16, tz *string) {
	if s == nil {
		return nil, nil, nil
	}
	return s.At, s.Days, &s.TZ
}

// inputs is a stored schedule sent again, as an update that keeps it.
func inputs(entries []ScheduleEntry) []ScheduleEntryInput {
	out := make([]ScheduleEntryInput, len(entries))
	for i, e := range entries {
		out[i] = ScheduleEntryInput(e)
	}
	return out
}

// watchScope is the scope a body asks for.
type watchScope struct {
	set bool                        // false: the body sends neither watch_ids nor watch_id
	ids []string                    // canonical, deduplicated, in body order; empty: all the caller's watches
	bad map[string]huma.ErrorDetail // each id's refusal: its first location in the body, the value sent
}

const noSuchWatch = "no such watch among your watches"

// parseScope reads watch_ids or its deprecated alias watch_id, never both (014-AC3, 014-AC4).
func parseScope(ids []string, alias *string) (watchScope, []error) {
	if ids != nil && alias != nil {
		return watchScope{}, []error{&huma.ErrorDetail{Location: "body.watch_id", Message: "send watch_ids or watch_id, not both", Value: *alias}}
	}
	sc := watchScope{set: ids != nil || alias != nil, ids: []string{}, bad: map[string]huma.ErrorDetail{}}
	if alias != nil && *alias != "" {
		ids = []string{*alias}
	}
	var errs []error
	for i, raw := range ids {
		loc := "body.watch_ids[" + strconv.Itoa(i) + "]"
		if alias != nil {
			loc = "body.watch_id"
		}
		u, err := uuid.Parse(raw)
		if err != nil {
			errs = append(errs, &huma.ErrorDetail{Location: loc, Message: noSuchWatch, Value: raw})
			continue
		}
		// Canonical, as w.id::text: an upper-case or braced id is the same watch.
		id := u.String()
		if _, ok := sc.bad[id]; ok {
			continue
		}
		sc.bad[id] = huma.ErrorDetail{Location: loc, Message: noSuchWatch, Value: raw}
		sc.ids = append(sc.ids, id)
	}
	return sc, errs
}

// check verifies owner owns every watch of the scope, except those in kept: the rule already lists them, and
// keeps a transferred one until it comes back (014-AC8).
func (sc watchScope) check(ctx context.Context, tx pgx.Tx, owner string, kept []string) error {
	if len(sc.ids) == 0 {
		return nil
	}
	// KEY SHARE by id (lock order in AGENTS.md): a concurrent delete of a watch waits for this rule to land.
	rows, err := tx.Query(ctx, `SELECT w.id::text FROM watches w WHERE w.id = ANY($1::uuid[])
		AND (`+watch.ReadableSQL("w", "$2::uuid")+` OR w.id = ANY($3::uuid[]))
		ORDER BY w.id FOR KEY SHARE OF w`, sc.ids, owner, kept)
	if err != nil {
		return err
	}
	owned, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range sc.ids {
		if !slices.Contains(owned, id) {
			d := sc.bad[id]
			errs = append(errs, &d)
		}
	}
	if len(errs) > 0 {
		return huma.Error400BadRequest("invalid rule", errs...)
	}
	return nil
}

// setWatches replaces the rule's scope with ids, empty for all the owner's watches.
func setWatches(ctx context.Context, tx pgx.Tx, ruleID string, ids []string) error {
	if _, err := tx.Exec(ctx, `UPDATE rules SET all_watches = $2 WHERE id = $1`, ruleID, len(ids) == 0); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rule_watches WHERE rule_id = $1`, ruleID); err != nil {
		return err
	}
	return insertWatches(ctx, tx, ruleID, ids)
}

// insertWatches lists ids in the rule's scope.
func insertWatches(ctx context.Context, tx pgx.Tx, ruleID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO rule_watches (rule_id, watch_id) SELECT $1, unnest($2::uuid[])`, ruleID, ids)
	return err
}

// setChannels replaces the rule's channels, each one of owner's.
func setChannels(ctx context.Context, tx pgx.Tx, owner, ruleID string, ids []string) error {
	var errs []error
	seen := map[string]bool{}
	var keep []string
	for i, raw := range ids {
		id := raw
		u, err := uuid.Parse(raw)
		if err == nil {
			// Canonical: Postgres refuses the urn:uuid: spelling, and two spellings of one channel are one row.
			id = u.String()
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		bad := &huma.ErrorDetail{Location: "body.channel_ids[" + strconv.Itoa(i) + "]", Message: "no such channel among yours", Value: raw}
		if err != nil {
			errs = append(errs, bad)
			continue
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM channels WHERE id = $1 AND owner_id = $2 FOR KEY SHARE)`, id, owner).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			errs = append(errs, bad)
			continue
		}
		keep = append(keep, id)
	}
	if len(errs) > 0 {
		return huma.Error400BadRequest("invalid rule", errs...)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rule_channels WHERE rule_id = $1`, ruleID); err != nil {
		return err
	}
	if len(keep) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO rule_channels (rule_id, channel_id) SELECT $1, unnest($2::uuid[])`, ruleID, keep)
	return err
}

func (s *Service) registerRules(api huma.API) {
	tags := []string{"rules"}
	huma.Register(api, huma.Operation{
		OperationID: "list-rules", Method: http.MethodGet, Path: "/api/v1/rules",
		Summary: "The caller's routing rules", Tags: tags,
	}, s.listRules)
	huma.Register(api, huma.Operation{
		OperationID: "get-rule", Method: http.MethodGet, Path: "/api/v1/rules/{id}",
		Summary: "One of the caller's rules", Tags: tags,
	}, func(ctx context.Context, in *idPath) (*ruleOutput, error) {
		me, err := s.me(ctx)
		if err != nil {
			return nil, err
		}
		r, err := ownRule(ctx, s.pool, me, in.ID, false)
		if err != nil {
			return nil, s.fail("get-rule", err)
		}
		return &ruleOutput{Body: r}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "create-rule", Method: http.MethodPost, Path: "/api/v1/rules",
		Summary: "Create a rule; its filter is compiled first", Tags: tags, DefaultStatus: http.StatusCreated,
	}, s.createRule)
	huma.Register(api, huma.Operation{
		OperationID: "update-rule", Method: http.MethodPatch, Path: "/api/v1/rules/{id}",
		Summary: "Change a rule", Tags: tags,
	}, s.updateRule)
	huma.Register(api, huma.Operation{
		OperationID: "delete-rule", Method: http.MethodDelete, Path: "/api/v1/rules/{id}",
		Summary: "Delete a rule", Tags: tags, DefaultStatus: http.StatusNoContent,
	}, s.deleteRule)
	huma.Register(api, huma.Operation{
		OperationID: "get-filter-reference", Method: http.MethodGet, Path: "/api/v1/filters/reference",
		Summary: "What a filter may use, and its limits", Tags: tags,
	}, func(ctx context.Context, _ *struct{}) (*referenceOutput, error) {
		if _, err := s.me(ctx); err != nil {
			return nil, err
		}
		return &referenceOutput{Body: filter.Reference()}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "preview-rule", Method: http.MethodPost, Path: "/api/v1/rules/preview",
		Summary: "Evaluate a filter against the last 20 events in scope, without saving", Tags: tags,
	}, s.previewRule)
	huma.Register(api, huma.Operation{
		OperationID: "test-rule", Method: http.MethodPost, Path: "/api/v1/rules/{id}/test",
		Summary: "Send an event through the saved rule's channels now, marked as a test (one test per 10 s per user, channel tests included)", Tags: tags,
	}, s.testRule)
}

func (s *Service) listRules(ctx context.Context, _ *struct{}) (*listRulesOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, ruleSelect+" ORDER BY lower(r.name), r.id", pgx.NamedArgs{"owner": me})
	if err != nil {
		return nil, s.fail("list-rules", err)
	}
	out := &listRulesOutput{}
	if out.Body.Items, err = scanRules(rows); err != nil {
		return nil, s.fail("list-rules", err)
	}
	if out.Body.Items == nil {
		out.Body.Items = []Rule{}
	}
	return out, nil
}

func ruleNameError(name string) error {
	return huma.Error409Conflict("a rule with this name exists",
		&huma.ErrorDetail{Location: "body.name", Message: "you already have a rule with this name", Value: name})
}

func (s *Service) createRule(ctx context.Context, in *createRuleInput) (*ruleOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	var errs []error
	name := strings.TrimSpace(b.Name)
	if name == "" {
		errs = append(errs, &huma.ErrorDetail{Location: "body.name", Message: "must not be blank"})
	}
	src := strings.TrimSpace(b.Filter)
	if fe := filterError(src); fe != nil {
		errs = append(errs, fe)
	}
	scope, werrs := parseScope(b.WatchIDs, b.WatchID)
	errs = append(errs, werrs...)
	sched, serrs := ruleSchedule(b.Delivery, b.Priority, b.Schedule, b.TZ)
	if errs = append(errs, serrs...); len(errs) > 0 {
		return nil, huma.Error400BadRequest("invalid rule", errs...)
	}
	at, days, tz := scheduleArgs(sched)
	enabled := b.Enabled == nil || *b.Enabled
	var r Rule
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := underCap(ctx, tx, me, "rules", "rules", MaxRules); err != nil {
			return err
		}
		if err := scope.check(ctx, tx, me, []string{}); err != nil {
			return err
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO rules (owner_id, name, all_watches, filter, enabled, priority, delivery, digest_at, digest_days, digest_tz)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id::text`,
			me, name, len(scope.ids) == 0, src, enabled, b.Priority, b.Delivery, at, days, tz).Scan(&id)
		if isUniqueViolation(err) {
			return ruleNameError(name)
		}
		if err != nil {
			return err
		}
		if err := insertWatches(ctx, tx, id, scope.ids); err != nil {
			return err
		}
		if err := setChannels(ctx, tx, me, id, b.ChannelIDs); err != nil {
			return err
		}
		if r, err = ownRule(ctx, tx, me, id, false); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "rule.created", TargetType: "rule", TargetID: id, After: r})
	})
	if err != nil {
		return nil, s.fail("create-rule", err)
	}
	return &ruleOutput{Body: r}, nil
}

func (s *Service) updateRule(ctx context.Context, in *updateRuleInput) (*ruleOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	b := in.Body
	scope, werrs := parseScope(b.WatchIDs, b.WatchID)
	var after Rule
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		before, err := ownRule(ctx, tx, me, in.ID, true)
		if err != nil {
			return err
		}
		next := before
		errs := slices.Clone(werrs)
		if b.Name != nil {
			if next.Name = strings.TrimSpace(*b.Name); next.Name == "" {
				errs = append(errs, &huma.ErrorDetail{Location: "body.name", Message: "must not be blank"})
			}
		}
		if b.Filter != nil {
			next.Filter = strings.TrimSpace(*b.Filter)
			if fe := filterError(next.Filter); fe != nil {
				errs = append(errs, fe)
			}
		}
		if b.Enabled != nil {
			next.Enabled = *b.Enabled
		}
		if b.Priority != nil {
			next.Priority = *b.Priority
		}
		entries := inputs(before.Schedule)
		if b.Delivery != nil {
			if next.Delivery = *b.Delivery; next.Delivery != deliveryDigest {
				entries, next.TZ = nil, ""
			}
		}
		if b.Schedule != nil {
			entries = b.Schedule
		}
		if b.TZ != nil {
			next.TZ = *b.TZ
		}
		sched, serrs := ruleSchedule(next.Delivery, next.Priority, entries, next.TZ)
		if errs = append(errs, serrs...); len(errs) > 0 {
			return huma.Error400BadRequest("invalid rule", errs...)
		}
		if err := scope.check(ctx, tx, me, before.WatchIDs); err != nil {
			return err
		}
		at, days, tz := scheduleArgs(sched)
		_, err = tx.Exec(ctx, `UPDATE rules SET name = $2, filter = $3, enabled = $4, priority = $5, delivery = $6, digest_at = $7, digest_days = $8,
			digest_tz = $9, updated_at = now() WHERE id = $1`,
			in.ID, next.Name, next.Filter, next.Enabled, next.Priority, next.Delivery, at, days, tz)
		if isUniqueViolation(err) {
			return ruleNameError(next.Name)
		}
		if err != nil {
			return err
		}
		if scope.set {
			if err := setWatches(ctx, tx, in.ID, scope.ids); err != nil {
				return err
			}
		}
		if before.Delivery == deliveryDigest && before.Enabled && !next.Enabled {
			// A disabled rule's schedule no longer applies: what it holds goes out at once (012-AC18).
			sched = nil
		}
		// A days change alone moves them too (018-AC9).
		if before.Delivery == deliveryDigest && (sched == nil || !reflect.DeepEqual(before.Schedule, sched.entries()) || before.TZ != sched.TZ) {
			if err := reschedule(ctx, tx, in.ID, sched); err != nil {
				return err
			}
		}
		if b.ChannelIDs != nil {
			if err := setChannels(ctx, tx, me, in.ID, b.ChannelIDs); err != nil {
				return err
			}
		}
		if after, err = ownRule(ctx, tx, me, in.ID, false); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "rule.updated", TargetType: "rule", TargetID: in.ID, Before: before, After: after})
	})
	if err != nil {
		return nil, s.fail("update-rule", err)
	}
	return &ruleOutput{Body: after}, nil
}

func (s *Service) deleteRule(ctx context.Context, in *idPath) (*struct{}, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		before, err := ownRule(ctx, tx, me, in.ID, true)
		if err != nil {
			return err
		}
		// Before the delete, which sets their rule_id NULL: nothing could move them after (012-AC18).
		if before.Delivery == deliveryDigest {
			if err := reschedule(ctx, tx, in.ID, nil); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM rules WHERE id = $1`, in.ID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "rule.deleted", TargetType: "rule", TargetID: in.ID, Before: before})
	})
	if err != nil {
		return nil, s.fail("delete-rule", err)
	}
	return nil, nil
}

// previewRule evaluates the filter exactly as the router would, on events of the caller's watches.
// 001-AC13.
func (s *Service) previewRule(ctx context.Context, in *previewInput) (*previewOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	if !s.previews.Allow(me) {
		return nil, huma.ErrorWithHeaders(huma.Error429TooManyRequests("too many previews: slow down"), http.Header{"Retry-After": {"1"}})
	}
	src := strings.TrimSpace(in.Body.Filter)
	if fe := filterError(src); fe != nil {
		return nil, huma.Error400BadRequest("invalid filter", fe)
	}
	prog, _ := filter.Compile(src)
	sql := `SELECT e.id, e.type, e.occurred_at, e.observed_at, e.payload, w.id::text, w.name, w.kind
		FROM events e JOIN watches w ON w.id = e.watch_id WHERE ` + watch.ReadableSQL("w", "@viewer")
	args := pgx.NamedArgs{"viewer": me, "limit": previewEvents}
	scope, werrs := parseScope(in.Body.WatchIDs, in.Body.WatchID)
	if len(werrs) > 0 {
		return nil, huma.Error400BadRequest("invalid preview", werrs...)
	}
	if len(scope.ids) > 0 {
		sql += " AND w.id = ANY(@watches::uuid[])"
		args["watches"] = scope.ids
	}
	rows, err := s.pool.Query(ctx, sql+" ORDER BY e.id DESC LIMIT @limit", args)
	if err != nil {
		return nil, s.fail("preview-rule", err)
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (PreviewItem, error) {
		var it PreviewItem
		e := &it.Event
		err := r.Scan(&e.ID, &e.Type, &e.OccurredAt, &e.ObservedAt, &e.Payload, &it.Watch.ID, &it.Watch.Name, &it.Watch.Kind)
		return it, err
	})
	if err != nil {
		return nil, s.fail("preview-rule", err)
	}
	for i := range items {
		it := &items[i]
		matched, err := filter.Match(prog, envOf(it.Event, it.Watch))
		it.Matched = matched
		if err != nil {
			it.Error = err.Error()
		}
		// Evaluated on the whole notes, returned without them: 20 events of 64 KiB for a list that never shows them.
		delete(it.Event.Payload, "body")
	}
	out := &previewOutput{}
	out.Body.Items = items
	if out.Body.Items == nil {
		out.Body.Items = []PreviewItem{}
	}
	return out, nil
}

type ruleChannel struct{ id, name string }

// testRule sends one event of the rule's scope to each of its channels now, as routing would but marked as
// a test, without a delivery or an inbox change (013-AC1, 013-AC5). Like testChannel, the audit row is the
// rate limit and the sends run after the commit.
func (s *Service) testRule(ctx context.Context, in *testRuleInput) (*testRuleOutput, error) {
	me, err := s.me(ctx)
	if err != nil {
		return nil, err
	}
	var nd notify.Delivery
	var chans []ruleChannel
	err = db.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		// The user row lock first, as testChannel: one lock order, and this user's tests run one at a time.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, me); err != nil {
			return err
		}
		r, err := ownRule(ctx, tx, me, in.ID, false)
		if err != nil {
			return err
		}
		nd = notify.Delivery{Rule: &notify.Rule{ID: r.ID, Name: r.Name, Priority: r.Priority}, Test: true}
		// The router's scope, read from all_watches as it does: a rule whose list emptied by mistake matches no
		// event rather than all of them (013-AC6, 014-AC1).
		err = tx.QueryRow(ctx, `SELECT `+deliveryColumns+` FROM events e JOIN watches w ON w.id = e.watch_id
			JOIN rules r ON r.id = $2
			WHERE e.id = $1 AND (r.all_watches OR EXISTS (SELECT 1 FROM rule_watches rw WHERE rw.rule_id = r.id AND rw.watch_id = w.id))
			AND `+watch.ReadableSQL("w", "$3::uuid"),
			in.Body.EventID, r.ID, me).Scan(deliveryFields(&nd)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return huma.Error404NotFound("event not found in the rule's scope")
		}
		if err != nil {
			return err
		}
		if err := testWait(ctx, tx, me); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.id::text, c.name FROM rule_channels rc JOIN channels c ON c.id = rc.channel_id
			WHERE rc.rule_id = $1 ORDER BY rc.channel_id`, in.ID)
		if err != nil {
			return err
		}
		if chans, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ruleChannel, error) {
			var c ruleChannel
			return c, r.Scan(&c.id, &c.name)
		}); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ActorUserID: me, Action: "rule.tested", TargetType: "rule", TargetID: in.ID,
			After: map[string]int64{"event_id": in.Body.EventID}})
	})
	if soon := tooSoon(err); soon != nil {
		return nil, soon
	}
	if err != nil {
		return nil, s.fail("test-rule", err)
	}
	ctx, cancel := context.WithTimeout(ctx, pushTestTimeout)
	defer cancel()
	out := &testRuleOutput{}
	out.Body.Items = make([]RuleTestItem, 0, len(chans))
	for _, c := range chans {
		it := RuleTestItem{ChannelID: c.id, ChannelName: c.name, Error: ruleTestLate}
		if ctx.Err() == nil {
			var sendErr error
			it.Logs, it.Accepted, sendErr = s.testSend(ctx, c.id, nd)
			it.OK, it.Error = testOutcome(sendErr)
		}
		out.Body.Items = append(out.Body.Items, it)
	}
	return out, nil
}

// testSend sends d through channel id now, holding no delivery: a script takes a free interactive sandbox or
// fails busy without holding back the other channels (013-AC8).
func (s *Service) testSend(ctx context.Context, id string, d notify.Delivery) ([]string, *int, error) {
	ch, err := loadChannel(ctx, s.pool, s.box, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errors.New(ruleTestGone)
	}
	if err != nil {
		// A database or secret error stays in the log, as s.fail does: the item says no more than a 500.
		s.log.Error("route_api_failed", zap.String("operation", "test-rule"), zap.String("channel_id", id), zap.Error(err))
		return nil, nil, errors.New("internal error")
	}
	switch ch.Type {
	case notify.TypeWebPush:
		n, err := pushSend(ctx, s.pool, s.box, s.sender, ch, d)
		return nil, &n, err
	case notify.TypeScript:
		release, ok := s.runner.TryReserve()
		if !ok {
			return nil, nil, script.ErrBusy
		}
		defer release()
	}
	logs, err := send(ctx, s.pool, s.sender, s.runner, ch, d, true)
	return logs, nil, err
}

// envOf is what a filter sees of an event: a bounded copy of its payload, and its upstream time when
// known, else when gedour saw it.
func envOf(e watch.Event, w WatchRef) filter.Env {
	at := e.ObservedAt
	if e.OccurredAt != nil {
		at = *e.OccurredAt
	}
	// Sanitize returns a copy: these defaults reach no stored or delivered payload. Only releases and advisories
	// carry the fields, and len(nil), lower(nil) or nil >= 9 would fail a rule on all watches at every other event.
	payload := filter.Sanitize(e.Payload)
	if payload["cves"] == nil {
		payload["cves"] = []any{}
	}
	if payload["body"] == nil {
		payload["body"] = ""
	}
	if payload["cvss_score"] == nil {
		payload["cvss_score"] = 0.0
	}
	return filter.Env{
		Event: filter.Event{Type: e.Type, Payload: payload, OccurredAt: at},
		Watch: filter.Watch{ID: w.ID, Name: w.Name, Kind: w.Kind},
	}
}
