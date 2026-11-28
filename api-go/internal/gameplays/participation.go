package gameplays

import (
	"context"
	"strings"

	"github.com/JamesWillian/loobby-api/api-go/internal/db"
	"github.com/JamesWillian/loobby-api/api-go/internal/db/sqlc"
)

// Respond e o Vou / Nao vou / Pendente. Passar para Pendente ou Nao vou apaga
// os votos da pessoa na rodada aberta; as rodadas que ja congelaram ficam como
// estavam.
func (s *Service) Respond(ctx context.Context, id, userID, status string) (gameplayResponse, error) {
	return s.mutate(ctx, id, userID, func(q *sqlc.Queries, st state) error {
		if err := st.requireAct(); err != nil {
			return err
		}
		err := q.UpsertParticipant(ctx, sqlc.UpsertParticipantParams{GameplayID: id, UserID: userID, Status: status})
		if err != nil {
			return err
		}
		if status != StatusGoing && st.g.Mode == ModeVoting {
			return clearMyVotes(ctx, q, st)
		}
		return nil
	})
}

func clearMyVotes(ctx context.Context, q *sqlc.Queries, st state) error {
	return q.DeleteMyRoundVotes(ctx, sqlc.DeleteMyRoundVotesParams{
		GameplayID: st.g.ID, VotingRound: int16(st.round()), UserID: st.me,
	})
}

func normalizeCode(code string) string { return strings.ToUpper(strings.TrimSpace(code)) }

// Preview: o que o convite da unica mostra antes de a pessoa entrar. Sai do
// mesmo item das listas, entao o jogo (game, ou leading e tie na votacao) e
// igual ao do Lobby.
func (s *Service) Preview(ctx context.Context, code, userID string) (invitePreview, error) {
	g, err := s.q.GetGameplayByInviteCode(ctx, normalizeCode(code))
	if db.NotFound(err) {
		return invitePreview{}, errInviteNotFound
	}
	if err != nil {
		return invitePreview{}, err
	}
	items, err := s.summaries(ctx, s.q, []sqlc.Gameplay{g}, userID, s.now())
	if err != nil {
		return invitePreview{}, err
	}
	rows, err := s.q.ListParticipantsOfGameplays(ctx, []string{g.ID})
	if err != nil {
		return invitePreview{}, err
	}
	it := items[0]
	p := invitePreview{
		ID: it.ID, Name: it.Name, Mode: it.Mode, Platforms: it.Platforms,
		ScheduledAt: it.ScheduledAt, AutoEndAt: it.AutoEndAt, Status: it.Status, EndedAt: it.EndedAt,
		Creator: it.Creator, GoingCount: it.GoingCount, Game: it.Game, Leading: it.Leading, Tie: it.Tie,
	}
	// o item diz Pendente tambem para quem nao esta na gameplay
	for _, r := range rows {
		if r.UserID == userID {
			p.Joined = true
			break
		}
	}
	return p, nil
}

// Join: entrar na unica pelo convite, como Pendente. Vale para anonimo, que
// entra e ve tudo. Quem ja estava continua como estava.
func (s *Service) Join(ctx context.Context, code, userID string) (gameplayResponse, error) {
	var resp gameplayResponse
	err := db.InTx(ctx, s.pool, func(q *sqlc.Queries) error {
		g, err := q.GetGameplayByInviteCode(ctx, normalizeCode(code))
		if db.NotFound(err) {
			return errInviteNotFound
		}
		if err != nil {
			return err
		}
		if g, err = q.LockGameplay(ctx, g.ID); err != nil {
			return err
		}
		_, err = q.GetParticipant(ctx, sqlc.GetParticipantParams{GameplayID: g.ID, UserID: userID})
		switch {
		case db.NotFound(err):
			if endedAt(g, s.now()) != nil {
				return errEnded
			}
			if _, err := q.FindUser(ctx, userID); db.NotFound(err) {
				return errUserNotFound
			} else if err != nil {
				return err
			}
			if err := q.JoinGameplay(ctx, sqlc.JoinGameplayParams{GameplayID: g.ID, UserID: userID}); err != nil {
				return err
			}
		case err != nil:
			return err
		}
		st, err := s.load(ctx, q, g.ID, userID, false)
		if err != nil {
			return err
		}
		resp, err = s.detail(ctx, q, st)
		return err
	})
	return resp, err
}

// Leave: sair da unica. Quem criou nao sai (encerra). Da gameplay do grupo
// ninguem sai: sai-se do grupo.
func (s *Service) Leave(ctx context.Context, id, userID string) error {
	return db.InTx(ctx, s.pool, func(q *sqlc.Queries) error {
		st, err := s.load(ctx, q, id, userID, true)
		if err != nil {
			return err
		}
		switch {
		case !st.single():
			return errGroupLeave
		case st.creator():
			return errCreatorLeaves
		case !st.active():
			return errEnded
		}
		if st.g.Mode == ModeVoting {
			if err := clearMyVotes(ctx, q, st); err != nil {
				return err
			}
		}
		return q.DeleteParticipant(ctx, sqlc.DeleteParticipantParams{GameplayID: id, UserID: userID})
	})
}
