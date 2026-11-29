package games

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// emptyStore: a tabela games vazia, sem banco.
type emptyStore struct{}

func (emptyStore) Find(context.Context, string) (cached, bool, error) {
	return cached{}, false, nil
}

func (emptyStore) UpsertFromSearch(context.Context, game, time.Time) (string, error) {
	return "", nil
}

func (emptyStore) UpsertFromDetail(context.Context, game, *string, time.Time) (string, error) {
	return "", nil
}

func (emptyStore) SearchCached(context.Context, []string, int, int) ([]cached, int, error) {
	return nil, 0, nil
}

func serve(t *testing.T, rawg Rawg, ctx context.Context, path string) int {
	t.Helper()
	mux := http.NewServeMux()
	NewHandler(NewService(rawg, emptyStore{})).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
	return rec.Code
}

// O app desistiu: a linha "req" do log tem de mostrar 499, e nao um 503 ou um
// 404 que ninguem recebeu.
func TestClienteQueDesisteRecebe499(t *testing.T) {
	for _, path := range []string{"/games/search?q=zelda", "/games/123"} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := serve(t, &fakeRawg{}, ctx, path); got != statusClientClosedRequest {
			t.Errorf("%s: status %d, esperava 499", path, got)
		}
	}
	// Sem cancelamento, o RAWG fora e a tabela vazia continuam dando 503.
	if got := serve(t, &fakeRawg{down: true}, context.Background(), "/games/search?q=zelda"); got != 503 {
		t.Errorf("RAWG fora sem nada na tabela: status %d, esperava 503", got)
	}
}
