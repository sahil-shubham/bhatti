package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type ImageRecord struct {
	ID            string    `json:"id"`
	UserID        string    `json:"user_id"` // "" = admin/global
	Name          string    `json:"name"`
	Source        string    `json:"source"`
	FilePath      string    `json:"-"`
	Node          string    `json:"-"`
	SizeMB        int       `json:"size_mb"`
	OCIDigest     string    `json:"oci_digest,omitempty"`
	OCIConfigJSON string    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
}

func (s *Store) CreateImage(ctx context.Context, img ImageRecord) error {
	a := createImageArgs{
		ID: img.ID, UserID: img.UserID, Name: img.Name, Source: img.Source, FilePath: img.FilePath,
		SizeMB: img.SizeMB, OCIDigest: img.OCIDigest, OCIConfigJSON: img.OCIConfigJSON,
		CreatedAt: commandSQLiteTime(img.CreatedAt),
	}
	if img.Node != "" {
		db, _, err := s.PendingMigrations(ctx)
		if err != nil {
			return err
		}
		if db >= placementSchemaVersion {
			return s.propose(ctx, cmdCreateImage, commandV2, createOwnedImageArgs{createImageArgs: a, Node: img.Node}, nil)
		}
	}
	return s.propose(ctx, cmdCreateImage, commandV1, a, nil)
}

type createImageArgs struct {
	ID, UserID, Name, Source, FilePath, OCIDigest, OCIConfigJSON, CreatedAt string
	SizeMB                                                                  int
}

func applyCreateImage(ctx context.Context, tx *sql.Tx, _ CommandHeader, img createImageArgs) error {
	_, err := tx.ExecContext(
		ctx, `INSERT INTO images (id, user_id, name, source, file_path, size_mb, oci_digest, oci_config_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		img.ID, img.UserID, img.Name, img.Source, img.FilePath,
		img.SizeMB, img.OCIDigest, img.OCIConfigJSON, img.CreatedAt,
	)
	return classify(err)
}

type createOwnedImageArgs struct {
	createImageArgs
	Node string
}

func applyCreateOwnedImage(ctx context.Context, tx *sql.Tx, _ CommandHeader, img createOwnedImageArgs) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO images
		(id, user_id, name, source, file_path, size_mb, oci_digest, oci_config_json, created_at, node)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		img.ID, img.UserID, img.Name, img.Source, img.FilePath,
		img.SizeMB, img.OCIDigest, img.OCIConfigJSON, img.CreatedAt, img.Node)
	return classify(err)
}

func (s *Store) imageNodeColumn(ctx context.Context, prefix string) (string, error) {
	db, err := schemaVersion(ctx, s.db, len(migrations))
	if err != nil {
		return "", err
	}
	if db < placementSchemaVersion {
		return "''", nil
	}
	return prefix + "node", nil
}

// GetImage retrieves an image by user and name: the user's own, else one
// shared with them, else a global admin image (user_id=”). A query that fails
// ends the search instead of reading as "not there", so it can't fall through
// to a different image.
func (s *Store) GetImage(ctx context.Context, userID, name string) (*ImageRecord, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var img ImageRecord
	node, err := s.imageNodeColumn(ctx, "")
	if err != nil {
		return nil, err
	}
	const cols = `id, user_id, name, source, file_path, size_mb, oci_digest, oci_config_json, created_at, `
	sharedNode := node
	if node == "node" {
		sharedNode = "i.node"
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT ` + cols + node + ` FROM images WHERE user_id = ? AND name = ?`, []any{userID, name}},
		{`SELECT i.id, i.user_id, i.name, i.source, i.file_path,
		i.size_mb, i.oci_digest, i.oci_config_json, i.created_at, ` + sharedNode + `
		FROM images i JOIN image_shares s ON s.image_id = i.id
		WHERE s.user_id = ? AND i.name = ?`, []any{userID, name}},
		{`SELECT ` + cols + node + ` FROM images WHERE user_id = '' AND name = ?`, []any{name}},
	} {
		err := s.db.QueryRowContext(ctx, q.sql, q.args...).Scan(&img.ID, &img.UserID, &img.Name, &img.Source, &img.FilePath,
			&img.SizeMB, &img.OCIDigest, &img.OCIConfigJSON, &img.CreatedAt, &img.Node)
		if err == nil {
			return &img, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return nil, wrap(ErrNotFound, "image %q not found", name)
}

// ListImages returns all images visible to a user (their own + shared + admin).
func (s *Store) ListImages(ctx context.Context, userID string) ([]ImageRecord, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	node, err := s.imageNodeColumn(ctx, "")
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(
		ctx, `SELECT id, user_id, name, source, file_path, size_mb, oci_digest, oci_config_json, created_at, `+node+`
		 FROM images
		 WHERE user_id = ?
		    OR user_id = ''
		    OR id IN (SELECT image_id FROM image_shares WHERE user_id = ?)
		 ORDER BY created_at DESC`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImageRecord
	for rows.Next() {
		var img ImageRecord
		if err := rows.Scan(&img.ID, &img.UserID, &img.Name, &img.Source, &img.FilePath,
			&img.SizeMB, &img.OCIDigest, &img.OCIConfigJSON, &img.CreatedAt, &img.Node); err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, rows.Err()
}

// DeleteImage removes an image record.
func (s *Store) DeleteImage(ctx context.Context, userID, name string) error {
	return s.propose(ctx, cmdDeleteImage, commandV1, ownedNameArgs{UserID: userID, Name: name}, nil)
}

func applyDeleteImage(ctx context.Context, tx *sql.Tx, _ CommandHeader, a ownedNameArgs) error {
	res, err := tx.ExecContext(ctx, `DELETE FROM images WHERE user_id = ? AND name = ?`, a.UserID, a.Name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return wrap(ErrNotFound, "image %q not found", a.Name)
	}
	return nil
}

// DeleteImageByID removes only the registration owned by a failed publisher.
// A missing identity is already clean; a same-name replacement is not ours.
func (s *Store) DeleteImageByID(ctx context.Context, id string) error {
	return s.propose(ctx, cmdDeleteImageByID, commandV1, id, nil)
}

func applyDeleteImageByID(ctx context.Context, tx *sql.Tx, _ CommandHeader, id string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM images WHERE id = ?`, id)
	return err
}

// --- Image Sharing ---

// ShareImage grants a user access to an image.
func (s *Store) ShareImage(ctx context.Context, imageID, userID string) error {
	return s.propose(ctx, cmdShareImage, commandV1, imageShareArgs{ImageID: imageID, UserID: userID}, nil)
}

type imageShareArgs struct{ ImageID, UserID string }

func applyShareImage(ctx context.Context, tx *sql.Tx, _ CommandHeader, a imageShareArgs) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO image_shares (image_id, user_id) VALUES (?, ?)`, a.ImageID, a.UserID)
	return err
}

// UnshareImage revokes a user's access to an image.
func (s *Store) UnshareImage(ctx context.Context, imageID, userID string) error {
	return s.propose(ctx, cmdUnshareImage, commandV1, imageShareArgs{ImageID: imageID, UserID: userID}, nil)
}

func applyUnshareImage(ctx context.Context, tx *sql.Tx, _ CommandHeader, a imageShareArgs) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM image_shares WHERE image_id = ? AND user_id = ?`, a.ImageID, a.UserID)
	return err
}

// ListImageShares returns user IDs that an image is shared with.
func (s *Store) ListImageShares(ctx context.Context, imageID string) ([]string, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT s.user_id, COALESCE(u.name, s.user_id)
		FROM image_shares s LEFT JOIN users u ON u.id = s.user_id
		WHERE s.image_id = ?`, imageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var uid, name string
		if err := rows.Scan(&uid, &name); err != nil {
			return nil, fmt.Errorf("store: scan image share: %w", err)
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// GetImageByName looks up an image by name regardless of owner.
func (s *Store) GetImageByName(ctx context.Context, name string) (*ImageRecord, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var img ImageRecord
	node, err := s.imageNodeColumn(ctx, "")
	if err != nil {
		return nil, err
	}
	err = s.db.QueryRowContext(
		ctx, `SELECT id, user_id, name, source, file_path, size_mb, oci_digest, oci_config_json, created_at, `+node+`
		 FROM images WHERE name = ? LIMIT 1`, name).Scan(
		&img.ID, &img.UserID, &img.Name, &img.Source, &img.FilePath,
		&img.SizeMB, &img.OCIDigest, &img.OCIConfigJSON, &img.CreatedAt, &img.Node)
	if err != nil {
		return nil, noRows(err, "image %q not found", name)
	}
	return &img, nil
}

// GetUserByName looks up a user by name.
