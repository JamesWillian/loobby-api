package games

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/JamesWillian/loobby-api/api-go/internal/db/sqlc"
)

// cached e uma linha da tabela games, como o cache a serve.
type cached struct {
	ID              string
	Slug            *string
	Name            string
	BackgroundImage *string
	Released        *time.Time
	Rating          *string // texto do Postgres, com a escala da coluna: "0.00"
	Metacritic      *int32
	DescriptionRaw  *string
	Genres          []byte // texto do jsonb, na ordem de chaves do Postgres
	Platforms       []byte
	RefreshedAt     time.Time
}

// Store e o que o servico precisa do banco. A implementacao real usa as
// queries geradas pelo sqlc (db/queries/games.sql).
type Store interface {
	Find(ctx context.Context, id string) (cached, bool, error)
	// Os upserts devolvem o nome que ficou gravado: quando o RAWG nao manda
	// nome, o registro mantem o que ja tinha -- e a resposta mostra esse.
	UpsertFromSearch(ctx context.Context, g game, now time.Time) (string, error)
	UpsertFromDetail(ctx context.Context, g game, description *string, now time.Time) (string, error)
	// SearchCached procura pelo nome so entre os jogos ja gravados: a reserva da
	// busca quando o RAWG esta fora. Devolve a pagina pedida e o total que casou.
	SearchCached(ctx context.Context, words []string, limit, offset int) ([]cached, int, error)
}

type pgStore struct{ q *sqlc.Queries }

func NewStore(db sqlc.DBTX) Store { return pgStore{sqlc.New(db)} }

func (s pgStore) Find(ctx context.Context, id string) (cached, bool, error) {
	row, err := s.q.FindGame(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return cached{}, false, nil
	}
	if err != nil {
		return cached{}, false, err
	}
	c := cached{
		ID: row.ID, Slug: row.Slug, Name: row.Name, BackgroundImage: row.BackgroundImage,
		Released: row.Released, Rating: row.Rating, Metacritic: row.Metacritic,
		DescriptionRaw: row.DescriptionRaw, Genres: row.Genres, Platforms: row.Platforms,
		RefreshedAt: row.RefreshedAt,
	}
	return c, true, nil
}

// SearchCached: words vem de searchWords -- so letras e digitos --, entao virar
// padrao LIKE nao pede escape, e o espaco serve de separador.
func (s pgStore) SearchCached(ctx context.Context, words []string, limit, offset int) ([]cached, int, error) {
	if len(words) == 0 {
		return nil, 0, nil
	}
	patterns := make([]string, len(words))
	for i, w := range words {
		patterns[i] = "%" + w + "%"
	}
	rows, err := s.q.SearchCachedGames(ctx, sqlc.SearchCachedGamesParams{
		Patterns: strings.Join(patterns, " "), Prefix: words[0] + "%",
		MaxResults: int32(limit), Skip: int32(offset),
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]cached, len(rows))
	total := 0
	for i, r := range rows {
		out[i] = cached{
			ID: r.ID, Slug: r.Slug, Name: r.Name, BackgroundImage: r.BackgroundImage,
			Released: r.Released, Rating: r.Rating, Metacritic: r.Metacritic,
		}
		total = int(r.Total)
	}
	return out, total, nil
}

func (s pgStore) UpsertFromSearch(ctx context.Context, g game, now time.Time) (string, error) {
	raw := g.RawPayload
	return s.q.UpsertGameFromSearch(ctx, sqlc.UpsertGameFromSearchParams{
		ID: g.ID, Slug: g.Slug, Name: g.Name, BackgroundImage: g.BackgroundImage,
		Released: g.Released, Rating: g.Rating, Metacritic: g.Metacritic,
		Genres: g.Genres, Platforms: g.Platforms, RawPayload: &raw, Now: now,
	})
}

func (s pgStore) UpsertFromDetail(ctx context.Context, g game, description *string, now time.Time) (string, error) {
	raw := g.RawPayload
	return s.q.UpsertGameFromDetail(ctx, sqlc.UpsertGameFromDetailParams{
		ID: g.ID, Slug: g.Slug, Name: g.Name, BackgroundImage: g.BackgroundImage,
		Released: g.Released, Rating: g.Rating, Metacritic: g.Metacritic,
		DescriptionRaw: description, Genres: g.Genres, Platforms: g.Platforms,
		RawPayload: &raw, Now: now,
	})
}
