package service

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/store"
)

// shareSyncCursorKey is the key_values entry holding the last change counter
// the reconciler has processed. It is seeded by migration 0002 at the
// pre-fan-out change head.
const shareSyncCursorKey = "share_sync.cursor"

const (
	// shareSyncBatchSize is how many change rows one reconciler pass walks.
	shareSyncBatchSize = 100
	// shareSyncRepairEvery runs the missing-user_items repair pass once every
	// N RunOnce cycles as a reconciliation net against lost fan-out rows.
	shareSyncRepairEvery = 120
)

// ShareSync is the access reconciler. It walks the global change log and makes
// each touched item's user_items rows match its share audience — granting
// access to new members, revoking it from removed ones, and collapsing an item
// back to its owner when its share is gone. Every mutation is idempotent
// (grants via InsertIgnore, changes emitted only when a row actually changed),
// so replaying a batch after a crash is a no-op, and the reconciler's own
// emitted changes reprocess to a fixed point without looping.
type ShareSync struct {
	st       store.Store
	log      *slog.Logger
	interval time.Duration
	nudge    chan struct{}
	now      func() int64
	cycles   int
	// onPass, when set, is called with each pass's duration for metrics.
	onPass func(time.Duration)
}

// SetOnPass registers a callback invoked with the duration of each reconciler
// pass (for metrics). Safe to call before Schedule; not safe concurrently.
func (rs *ShareSync) SetOnPass(fn func(time.Duration)) { rs.onPass = fn }

// NewShareSync builds a reconciler polling every interval (default 5s), with a
// buffered nudge channel (cap 1) the item write path pings after touching a
// shared item.
func NewShareSync(st store.Store, log *slog.Logger, interval time.Duration) *ShareSync {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &ShareSync{
		st:       st,
		log:      log,
		interval: interval,
		nudge:    make(chan struct{}, 1),
		now:      func() int64 { return time.Now().UnixMilli() },
	}
}

// Nudge returns the send side of the nudge channel, wired into Items via
// Items.SetShareSyncNudge so a shared-item write triggers a prompt pass.
func (rs *ShareSync) Nudge() chan<- struct{} { return rs.nudge }

// Schedule runs RunOnce on every tick or nudge until ctx is canceled, plus a
// periodic missing-user_items repair pass. Errors are logged, not fatal.
func (rs *ShareSync) Schedule(ctx context.Context) {
	ticker := time.NewTicker(rs.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-rs.nudge:
		}
		passStart := time.Now()
		if err := rs.RunOnce(ctx); err != nil {
			rs.log.Error("share sync pass failed", "error", err)
		}
		if rs.onPass != nil {
			rs.onPass(time.Since(passStart))
		}
		rs.cycles++
		if rs.cycles%shareSyncRepairEvery == 0 {
			if err := rs.checkForMissingUserItems(ctx); err != nil {
				rs.log.Error("share sync repair failed", "error", err)
			}
		}
	}
}

// RunOnce processes the change log in batches until a short batch is reached.
// For each batch it reconciles every distinct item touched, then persists the
// cursor AFTER the work — so a crash between processing and persistence simply
// replays the batch (idempotently) on restart.
func (rs *ShareSync) RunOnce(ctx context.Context) error {
	for {
		cursor, err := rs.readCursor(ctx)
		if err != nil {
			return err
		}
		batch, err := rs.st.Read().ChangesAfterGlobal(ctx, cursor, shareSyncBatchSize)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}

		// Collect distinct item ids in first-seen order, remembering the latest
		// change row's name + previous_share_id for each (the batch is ordered
		// by counter ascending, so later rows overwrite earlier ones).
		type latest struct {
			name            string
			previousShareID string
		}
		order := make([]string, 0, len(batch))
		latestByItem := make(map[string]latest, len(batch))
		var maxCounter int64
		for i := range batch {
			ch := &batch[i]
			if ch.Counter > maxCounter {
				maxCounter = ch.Counter
			}
			if _, seen := latestByItem[ch.ItemID]; !seen {
				order = append(order, ch.ItemID)
			}
			latestByItem[ch.ItemID] = latest{name: ch.ItemName, previousShareID: ch.PreviousShareID}
		}

		for _, itemID := range order {
			l := latestByItem[itemID]
			if err := rs.reconcileItem(ctx, itemID, l.name, l.previousShareID); err != nil {
				return err
			}
		}

		// Persist the cursor only after every item in the batch is reconciled.
		now := rs.now()
		if err := rs.st.WriteTx(ctx, func(q store.Q) error {
			return q.KVSet(ctx, shareSyncCursorKey, strconv.FormatInt(maxCounter, 10), now)
		}); err != nil {
			return err
		}

		if len(batch) < shareSyncBatchSize {
			return nil
		}
	}
}

// reconcileItem makes one item's user_items rows match its desired audience in
// a single write transaction.
func (rs *ShareSync) reconcileItem(ctx context.Context, itemID, itemName, previousShareID string) error {
	now := rs.now()
	return rs.st.WriteTx(ctx, func(q store.Q) error {
		it, err := q.ItemMetaByID(ctx, itemID)
		if err != nil {
			return err
		}

		if it == nil {
			// Deleted item: self-heal any lingering access rows. Normally empty
			// because Items.Delete already cleaned up; this closes the gap if a
			// fan-out delete was ever lost.
			users, err := q.UserIDsByItem(ctx, itemID)
			if err != nil {
				return err
			}
			for _, uid := range users {
				deleted, err := q.DeleteUserItem(ctx, uid, itemID)
				if err != nil {
					return err
				}
				if deleted {
					if err := recordChange(ctx, q, model.ChangeDelete,
						itemRef{ID: itemID, Name: itemName}, []string{uid}, previousShareID, now); err != nil {
						return err
					}
				}
			}
			return nil
		}

		// Compute the desired audience: members of the item's share (plus
		// owners) when a live share exists, otherwise the owner alone.
		var desired []string
		if it.JopShareID != "" {
			share, err := q.ShareByID(ctx, it.JopShareID)
			if err != nil {
				return err
			}
			if share != nil {
				desired, err = audienceForShare(ctx, q, share.ID, it.UserID)
				if err != nil {
					return err
				}
			}
		}
		if desired == nil {
			desired = []string{it.UserID}
		}

		current, err := q.UserIDsByItem(ctx, itemID)
		if err != nil {
			return err
		}
		desiredSet := make(map[string]bool, len(desired))
		for _, id := range desired {
			desiredSet[id] = true
		}
		currentSet := make(map[string]bool, len(current))
		for _, id := range current {
			currentSet[id] = true
		}

		// Grant access to members that should see the item but don't yet.
		for _, id := range desired {
			if currentSet[id] {
				continue
			}
			created, err := q.CreateUserItem(ctx, id, itemID, now)
			if err != nil {
				return err
			}
			if created {
				if err := recordChange(ctx, q, model.ChangeCreate,
					itemRef{ID: itemID, Name: itemName}, []string{id}, "", now); err != nil {
					return err
				}
			}
		}
		// Revoke access from users who no longer belong to the audience.
		for _, id := range current {
			if desiredSet[id] {
				continue
			}
			deleted, err := q.DeleteUserItem(ctx, id, itemID)
			if err != nil {
				return err
			}
			if deleted {
				if err := recordChange(ctx, q, model.ChangeDelete,
					itemRef{ID: itemID, Name: itemName}, []string{id}, it.JopShareID, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// checkForMissingUserItems is the reconciliation net: for every folder share it
// verifies each item is granted to every audience member and repairs any gaps.
// Idempotent — it only inserts (and records a change) when a row was missing.
func (rs *ShareSync) checkForMissingUserItems(ctx context.Context) error {
	shares, err := rs.st.Read().AllShares(ctx)
	if err != nil {
		return err
	}
	now := rs.now()
	for i := range shares {
		share := shares[i]
		if share.Type != model.ShareFolder {
			continue
		}
		items, err := rs.st.Read().ItemMetasByShareID(ctx, share.ID)
		if err != nil {
			return err
		}
		for j := range items {
			it := items[j]
			desired, err := audienceForShare(ctx, rs.st.Read(), share.ID, it.UserID)
			if err != nil {
				return err
			}
			err = rs.st.WriteTx(ctx, func(q store.Q) error {
				for _, uid := range desired {
					exists, err := q.UserItemExists(ctx, uid, it.ID)
					if err != nil {
						return err
					}
					if exists {
						continue
					}
					created, err := q.CreateUserItem(ctx, uid, it.ID, now)
					if err != nil {
						return err
					}
					if created {
						if err := recordChange(ctx, q, model.ChangeCreate,
							itemRef{ID: it.ID, Name: it.Name}, []string{uid}, "", now); err != nil {
							return err
						}
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (rs *ShareSync) readCursor(ctx context.Context) (int64, error) {
	val, ok, err := rs.st.Read().KVGet(ctx, shareSyncCursorKey)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		// A corrupt cursor value defaults to 0 (full replay) rather than
		// wedging the reconciler.
		return 0, nil
	}
	return n, nil
}
