package db

import (
	"context"
	"slices"
	"strconv"

	entsql "entgo.io/ent/dialect/sql"
)

// WithAdvisoryLock runs fn while holding a non-blocking session-level advisory
// lock on key. The lock is acquired and released on the same dedicated
// connection: pg_advisory_lock is session-scoped, so releasing it from a
// different pooled connection would leave the lock held until that connection
// is closed.
//
// The lock is released even when ctx is cancelled, and the connection is
// returned to the pool afterwards. If another session already holds the lock,
// ErrLockBusy is returned without waiting.
func (db *DB) WithAdvisoryLock(ctx context.Context, key int64, fn func(context.Context) error) error {
	conn, err := db.sql.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var got bool
	if err = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&got); err != nil {
		return err
	}
	if !got {
		return ErrLockBusy
	}

	defer func() {
		// Unlock must run even after ctx is cancelled, otherwise the lock
		// stays held for the lifetime of the connection.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", key)
	}()

	return fn(ctx)
}

// lockIncidentRows takes row locks on the given incidents until the surrounding
// transaction ends. Rows are locked in ascending id order so transactions that
// touch the same pair cannot deadlock. Only the named rows are locked: two
// extractions from different incidents that share a component stay unserialized,
// which is accepted and out of scope here.
func lockIncidentRows(ctx context.Context, raw entsql.ExecQuerier, ids ...uint) error {
	ordered := slices.Clone(ids)
	slices.Sort(ordered)

	for _, id := range ordered {
		if _, err := raw.ExecContext(
			ctx, "SELECT id FROM incident WHERE id = $1 FOR UPDATE", int(id),
		); err != nil {
			return err
		}
	}

	return nil
}

// lockComponentName serializes component creation for one (name, region) pair
// until the surrounding transaction ends. The key is hashed in Postgres so its
// length stays constant; a hash collision only makes unrelated inserts wait.
func lockComponentName(ctx context.Context, raw entsql.ExecQuerier, name, region string) error {
	_, err := raw.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", name+"|"+region)
	return err
}

// lockSystemIncident serializes creation of a system incident for one impact
// until the surrounding transaction ends. The key is hashed in Postgres so its
// length stays constant; a hash collision only makes unrelated creations wait.
func lockSystemIncident(ctx context.Context, raw entsql.ExecQuerier, impact int) error {
	_, err := raw.ExecContext(
		ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "system-incident|"+strconv.Itoa(impact),
	)
	return err
}

// WithSystemIncidentLock runs fn in a transaction holding the advisory lock
// that serializes system incident creation for impact. The lookup and the
// insert must happen inside fn: a competing caller waits for the lock and then
// observes the committed incident instead of creating a duplicate.
func (db *DB) WithSystemIncidentLock(ctx context.Context, impact int, fn func(tx *Tx) error) error {
	return db.WithTx(ctx, func(tx *Tx) error {
		if err := lockSystemIncident(ctx, db.rawFor(tx), impact); err != nil {
			return err
		}
		return fn(tx)
	})
}
