-- name: InsertNote :one
INSERT INTO notes (person_id, body, profile, created_at) VALUES (?, ?, ?, ?)
RETURNING id;

-- name: ListNotes :many
SELECT * FROM notes WHERE person_id = ? ORDER BY id;

-- name: DeleteNote :execrows
DELETE FROM notes WHERE person_id = ? AND id = ?;
