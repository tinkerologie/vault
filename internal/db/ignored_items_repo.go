package db

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
)

// ListIgnoredItems returns all persisted Ignored Items ordered deterministically
// by item_type and item_name.
func (d *DB) ListIgnoredItems() ([]IgnoredItem, error) {
	return d.ListIgnoredItemsContext(context.Background())
}

// ListIgnoredItemsContext returns all persisted Ignored Items ordered
// deterministically by item_type and item_name.
func (d *DB) ListIgnoredItemsContext(ctx context.Context) ([]IgnoredItem, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT item_type, item_name, created_at FROM ignored_items ORDER BY item_type, item_name`)
	if err != nil {
		return nil, fmt.Errorf("list ignored items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := []IgnoredItem{}
	for rows.Next() {
		var item IgnoredItem
		if err := rows.Scan(&item.ItemType, &item.ItemName, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan ignored item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate ignored items: %w", err)
	}
	return items, nil
}

// ListIgnoredItemKeysContext returns sorted "type:name" keys for all persisted
// Ignored Items. Never returns nil so JSON serialization always produces [].
func (d *DB) ListIgnoredItemKeysContext(ctx context.Context) ([]string, error) {
	items, err := d.ListIgnoredItemsContext(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(items))
	for _, it := range items {
		keys = append(keys, it.ItemType+":"+it.ItemName)
	}
	sort.Strings(keys)
	return keys, nil
}

// AddIgnoredItem idempotently records an Ignored Item. It returns the stored
// record and whether a new row was inserted.
func (d *DB) AddIgnoredItem(itemType, itemName string) (IgnoredItem, bool, error) {
	return d.AddIgnoredItemContext(context.Background(), itemType, itemName)
}

// AddIgnoredItemContext idempotently records an Ignored Item. It returns the
// stored record and whether a new row was inserted.
func (d *DB) AddIgnoredItemContext(ctx context.Context, itemType, itemName string) (IgnoredItem, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return IgnoredItem{}, false, fmt.Errorf("begin add ignored item: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO ignored_items (item_type, item_name) VALUES (?, ?) ON CONFLICT(item_type, item_name) DO NOTHING`,
		itemType, itemName)
	if err != nil {
		return IgnoredItem{}, false, fmt.Errorf("insert ignored item: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return IgnoredItem{}, false, fmt.Errorf("count inserted ignored item: %w", err)
	}

	var item IgnoredItem
	if err := tx.QueryRowContext(ctx,
		`SELECT item_type, item_name, created_at FROM ignored_items WHERE item_type = ? AND item_name = ?`,
		itemType, itemName).Scan(&item.ItemType, &item.ItemName, &item.CreatedAt); err != nil {
		return IgnoredItem{}, false, fmt.Errorf("read ignored item: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return IgnoredItem{}, false, fmt.Errorf("commit add ignored item: %w", err)
	}
	return item, affected > 0, nil
}

// DeleteIgnoredItem removes an Ignored Item by type and name. Returns
// ErrNotFound when no matching row exists.
func (d *DB) DeleteIgnoredItem(itemType, itemName string) error {
	return d.DeleteIgnoredItemContext(context.Background(), itemType, itemName)
}

// DeleteIgnoredItemContext removes an Ignored Item by type and name. Returns
// ErrNotFound when no matching row exists.
func (d *DB) DeleteIgnoredItemContext(ctx context.Context, itemType, itemName string) error {
	res, err := d.ExecContext(ctx,
		`DELETE FROM ignored_items WHERE item_type = ? AND item_name = ?`,
		itemType, itemName)
	if err != nil {
		return fmt.Errorf("delete ignored item: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("count deleted ignored item: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteIgnoredItemsForJobItemsTx removes any container or VM Job Items from
// ignored_items within an existing transaction so adding an Ignored Item to a
// Job atomically un-ignores it (#834).
func DeleteIgnoredItemsForJobItemsTx(ctx context.Context, tx *sql.Tx, items []JobItem) error {
	return deleteIgnoredItemsForJobItems(ctx, tx, items)
}

func deleteIgnoredItemsForJobItems(ctx context.Context, q jobSQL, items []JobItem) error {
	for _, item := range items {
		if item.ItemType != "container" && item.ItemType != "vm" {
			continue
		}
		if _, err := q.ExecContext(ctx,
			`DELETE FROM ignored_items WHERE item_type = ? AND item_name = ?`,
			item.ItemType, item.ItemName); err != nil {
			return fmt.Errorf("un-ignore job item %s:%s: %w", item.ItemType, item.ItemName, err)
		}
	}
	return nil
}
