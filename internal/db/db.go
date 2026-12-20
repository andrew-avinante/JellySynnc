package db

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

type SyncedItem struct {
	MediaType      string    `db:"media_type"`
	ContentHash    string    `db:"content_hash"`
	ID             string    `db:"id"`
	RemoteID       string    `db:"remote_id"`
	JellyfinItemID string    `db:"jellyfin_item_id"`
	ProviderIDs    string    `db:"provider_ids"`
	Resolution     string    `db:"resolution"`
	Encoding       string    `db:"encoding"`
	StrmPath       string    `db:"strm_path"`
	CreatedAt      time.Time `db:"created_at"`
	UpdatedAt      time.Time `db:"updated_at"`
}

type SyncRun struct {
	ID           string     `db:"id"`
	StartedAt    time.Time  `db:"started_at"`
	CompletedAt  *time.Time `db:"completed_at"`
	Status       string     `db:"status"`
	ItemsAdded   int        `db:"items_added"`
	ItemsRemoved int        `db:"items_removed"`
	Error        *string    `db:"error"`
}

func Connect(dbPath string) (*sqlx.DB, error) {
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}

	database := sqlx.NewDb(sqlDB, "sqlite")

	var retErr error
	defer func() {
		if retErr != nil {
			database.Close()
		}
	}()

	if _, err := database.Exec("PRAGMA journal_mode=WAL"); err != nil {
		retErr = fmt.Errorf("setting WAL mode: %w", err)
		return nil, retErr
	}
	if _, err := database.Exec("PRAGMA foreign_keys=ON"); err != nil {
		retErr = fmt.Errorf("enabling foreign keys: %w", err)
		return nil, retErr
	}
	if err := database.Ping(); err != nil {
		retErr = fmt.Errorf("pinging db: %w", err)
		return nil, retErr
	}

	return database, nil
}

func InsertSyncedItem(db *sqlx.DB, item SyncedItem) error {
	_, err := db.NamedExec(`
		INSERT INTO synced_items (id, remote_id, jellyfin_item_id, provider_ids, resolution, encoding, strm_path, media_type, content_hash)
		VALUES (:id, :remote_id, :jellyfin_item_id, :provider_ids, :resolution, :encoding, :strm_path, :media_type, :content_hash)
	`, item)
	return err
}

func UpdateSyncedItem(db *sqlx.DB, item SyncedItem) error {
	_, err := db.NamedExec(`
		UPDATE synced_items
		SET remote_id = :remote_id, strm_path = :strm_path, encoding = :encoding,
 jellyfin_item_id=:jellyfin_item_id, provider_ids=:provider_ids, resolution=:resolution,
 media_type=:media_type, content_hash=:content_hash, updated_at = datetime('now')
		WHERE id = :id
	`, item)
	return err
}

func DeleteSyncedItem(db *sqlx.DB, id string) error {
	_, err := db.Exec(`DELETE FROM synced_items WHERE id = ?`, id)
	return err
}

func GetAllSyncedItems(db *sqlx.DB) ([]SyncedItem, error) {
	var items []SyncedItem
	err := db.Select(&items, `SELECT * FROM synced_items`)
	return items, err
}

func InsertSyncRun(db *sqlx.DB, run SyncRun) error {
	_, err := db.Exec(`
		INSERT INTO sync_runs (id, started_at, status)
		VALUES (?, ?, ?)
	`, run.ID, run.StartedAt, run.Status)
	return err
}

func FinalizeSyncRun(db *sqlx.DB, id string, status string, added, removed int, errMsg *string) error {
	_, err := db.Exec(`
		UPDATE sync_runs
		SET completed_at = datetime('now'), status = ?, items_added = ?, items_removed = ?, error = ?
		WHERE id = ?
	`, status, added, removed, errMsg, id)
	return err
}

// ConsolidateSyncedItems keeps the oldest record for each exact tracking
// identity. Rank and delete in one statement so a retry sees a consistent set.
func ConsolidateSyncedItems(database *sqlx.DB) (int64, error) {
	result, err := database.Exec(`
		DELETE FROM synced_items WHERE id IN (
			SELECT id FROM (
				SELECT id, ROW_NUMBER() OVER (
					PARTITION BY strm_path, remote_id, jellyfin_item_id, provider_ids,
						resolution, encoding, media_type, content_hash
					ORDER BY created_at, id
				) AS position
				FROM synced_items
			) WHERE position > 1
		)`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
