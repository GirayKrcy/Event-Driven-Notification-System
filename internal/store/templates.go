package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GirayKrcy/notifier/internal/domain"
)

const uniqueViolation = "23505"

func (s *Store) CreateTemplate(ctx context.Context, t domain.Template) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO templates (id, name, channel, body, created_at) VALUES ($1,$2,$3,$4,$5)`,
		t.ID, t.Name, string(t.Channel), t.Body, t.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return ErrTemplateNameTaken
	}
	return err
}

func (s *Store) GetTemplate(ctx context.Context, id string) (domain.Template, error) {
	var t domain.Template
	var ch string
	err := s.pool.QueryRow(ctx, `SELECT id, name, channel, body, created_at FROM templates WHERE id = $1`, id).
		Scan(&t.ID, &t.Name, &ch, &t.Body, &t.CreatedAt)
	t.Channel = domain.Channel(ch)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}
