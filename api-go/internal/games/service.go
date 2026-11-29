package games

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/JamesWillian/loobby-api/api-go/internal/jackson"
)

var (
	// ErrSearchUnavailable vira 503: o RAWG esta fora e nenhum jogo ja gravado
	// casa com a busca (ver searchCached).
	ErrSearchUnavailable = errors.New("catalogo de jogos indisponivel")
	// ErrNotFound vira 404: nem o cache nem o RAWG tem o jogo (ou o RAWG esta
	// fora e o jogo nunca foi cacheado -- o Kotlin tambem responde 404 ai).
	ErrNotFound = errors.New("jogo nao encontrado")
)

// Rawg e o que o servico precisa do RawgClient (substituivel em teste).
type Rawg interface {
	Search(ctx context.Context, query string, page int) ([]byte, error)
	Game(ctx context.Context, id string) ([]byte, error)
}

// Service e a porta do GameService do Kotlin.
type Service struct {
	rawg    Rawg
	store   Store
	softTTL time.Duration // 7 dias: serve do cache e atualiza em segundo plano
	hardTTL time.Duration // 30 dias: atualiza antes de responder
	now     func() time.Time

	search *searchCache

	mu       sync.Mutex
	inflight map[string]bool
	slots    chan struct{}
	wg       sync.WaitGroup // so para os testes esperarem os refreshes
}

func NewService(rawg Rawg, store Store) *Service {
	return &Service{
		rawg:     rawg,
		store:    store,
		softTTL:  7 * 24 * time.Hour,
		hardTTL:  30 * 24 * time.Hour,
		now:      time.Now,
		search:   newSearchCache(searchCacheSize, searchCacheTTL),
		inflight: map[string]bool{},
		slots:    make(chan struct{}, 4),
	}
}

const (
	// O Kotlin guardava a busca por 10 minutos, ate 500 consultas. Um dia e de
	// proposito: o catalogo quase nao muda nesse prazo, e a busca e o que mais
	// gasta a cota do RAWG. Cada resposta tem ate 20 resumos (uns 5 KB), entao
	// 2000 consultas ficam em torno de 10 MB -- a maquina tem 1 GB.
	searchCacheTTL  = 24 * time.Hour
	searchCacheSize = 2000

	// searchWriteTimeout limita as gravacoes de uma busca depois que quem chamou
	// ja foi embora (ver Search).
	searchWriteTimeout = 10 * time.Second

	// cachedPageSize e o page_size da busca no RAWG (RawgConfig.SearchPageSize).
	cachedPageSize = 20
	// maxCachedPage: alem disso o OFFSET nao cabe no int32 da query.
	maxCachedPage = 1000
	// maxSearchWords limita quantas palavras viram padrao na busca local.
	maxSearchWords = 8
)

// Search: proxy da busca do RAWG. Cada resultado e gravado no cache local, e a
// resposta inteira fica um dia em memoria pela consulta normalizada.
//
// A chave do cache usa trim + minusculas, mas o RAWG recebe a consulta como
// veio -- igual ao @Cacheable do Kotlin. "Zelda" e "zelda " dividem a entrada,
// e quem chegou primeiro define a resposta.
//
// Diferente do Kotlin, de proposito:
//   - se quem chamou desiste antes do RAWG responder, devolve o erro do
//     contexto (o handler responde 499) sem cair na tabela: nao ha a quem
//     responder;
//   - com o RAWG fora de verdade (ou o circuito aberto), cai nos jogos ja
//     gravados (searchCached) em vez de responder 503 de cara;
//   - depois que o RAWG respondeu, grava tudo mesmo que quem chamou desista no
//     meio, e so guarda a resposta se nenhum item ficou de fora. Antes, o
//     cancelamento no meio das gravacoes fazia os itens sumirem e a resposta
//     incompleta ficava guardada (83 itens perdidos assim em producao ate
//     29/11/2026).
func (s *Service) Search(ctx context.Context, query string, page int) (SearchResponse, error) {
	key := strings.ToLower(strings.TrimSpace(query)) + ":" + itoa(page)
	if resp, ok := s.search.get(key, s.now()); ok {
		return resp, nil
	}

	body, err := s.rawg.Search(ctx, query, page)
	if err != nil {
		if ctx.Err() != nil {
			return SearchResponse{}, ctx.Err()
		}
		slog.Warn("RAWG indisponivel na busca", "q", query, "page", page, "err", err)
		return s.searchCached(ctx, query, page)
	}
	root, _ := parseNode(body)

	var items []json.RawMessage
	if root.kind("results") == '[' {
		_ = json.Unmarshal(root["results"], &items)
	}

	// O RAWG ja respondeu (e a cota ja foi gasta): gravar nao depende mais de
	// quem chamou continuar esperando.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), searchWriteTimeout)
	defer cancel()

	results := make([]Summary, 0, len(items))
	complete := true
	now := s.now()
	for _, item := range items {
		g, ok := parseGame(item)
		if !ok {
			continue
		}
		name, err := s.store.UpsertFromSearch(writeCtx, g, now)
		if err != nil {
			// como o runCatching do Kotlin: o item some da resposta, a busca segue
			slog.Warn("falha ao cachear item da busca", "id", g.ID, "err", err)
			complete = false
			continue
		}
		results = append(results, summaryOf(g, name))
	}

	resp := SearchResponse{Page: page, Count: root.asInt("count", len(results)), Results: results}
	if complete {
		s.search.put(key, resp, s.now())
	}
	return resp, nil
}

// searchCached e a reserva da busca: com o RAWG fora, procura pelo nome nos
// jogos que ja estao na tabela games (os que alguem ja buscou ou abriu). A
// resposta e parcial, entao nao entra no cache de buscas -- a proxima busca
// tenta o RAWG de novo. Sem nenhum resultado continua 503: "nenhum jogo
// encontrado" seria mentira, o jogo pode existir no RAWG.
func (s *Service) searchCached(ctx context.Context, query string, page int) (SearchResponse, error) {
	words := searchWords(query)
	if len(words) == 0 || page < 1 || page > maxCachedPage {
		return SearchResponse{}, ErrSearchUnavailable
	}
	rows, total, err := s.store.SearchCached(ctx, words, cachedPageSize, (page-1)*cachedPageSize)
	if err != nil {
		if ctx.Err() != nil {
			return SearchResponse{}, ctx.Err()
		}
		slog.Warn("busca na tabela games falhou", "q", query, "err", err)
		return SearchResponse{}, ErrSearchUnavailable
	}
	if len(rows) == 0 {
		return SearchResponse{}, ErrSearchUnavailable
	}
	results := make([]Summary, len(rows))
	for i, c := range rows {
		results[i] = summaryOfCached(c)
	}
	slog.Info("busca respondida pela tabela games", "q", query, "page", page, "total", total)
	return SearchResponse{Page: page, Count: total, Results: results}, nil
}

// searchWords quebra a consulta em palavras so de letras e digitos, em
// minusculas e sem repetir: "Dungeons & Dragons" -> [dungeons dragons].
func searchWords(query string) []string {
	fields := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := make(map[string]bool, len(fields))
	words := make([]string, 0, len(fields))
	for _, f := range fields {
		if seen[f] {
			continue
		}
		seen[f] = true
		words = append(words, f)
		if len(words) == maxSearchWords {
			break
		}
	}
	return words
}

// Details: read-through com TTL, exatamente na ordem de decisao do Kotlin.
func (s *Service) Details(ctx context.Context, id string) (Details, error) {
	c, found, err := s.store.Find(ctx, id)
	if err != nil {
		return Details{}, err
	}
	if found {
		age := s.now().Sub(c.RefreshedAt)
		switch {
		case c.DescriptionRaw == nil:
			// a tela de detalhe precisa da descricao: busca o completo agora
			return s.refreshOr(ctx, id, &c)
		case age <= s.softTTL:
			return detailsOf(c), nil
		case age <= s.hardTTL:
			s.refreshInBackground(id) // stale-while-revalidate
			return detailsOf(c), nil
		default:
			return s.refreshOr(ctx, id, &c)
		}
	}
	return s.refreshOr(ctx, id, nil)
}

// refreshOr busca no RAWG; se nao conseguir, devolve o cache (vencido ou sem
// descricao), ou ErrNotFound se nao houver cache.
func (s *Service) refreshOr(ctx context.Context, id string, fallback *cached) (Details, error) {
	d, ok, err := s.refresh(ctx, id)
	if err != nil {
		return Details{}, err // erro de banco: o Kotlin tambem deixa estourar (500)
	}
	if ok {
		return d, nil
	}
	if fallback != nil {
		return detailsOf(*fallback), nil
	}
	return Details{}, ErrNotFound
}

// refresh busca o detalhe completo e grava. ok=false quando o RAWG esta fora ou
// nao tem o jogo; err so para falha de banco.
//
// A resposta e montada com o que veio do RAWG, NAO relida do banco: e isso que
// faz o rating sair "0.0" aqui e "0.00" quando a proxima leitura vier do
// cache. Medido em producao (jogos 257, 64911, 21482): mesma rota, mesma hora,
// so a origem do dado muda.
func (s *Service) refresh(ctx context.Context, id string) (Details, bool, error) {
	body, err := s.rawg.Game(ctx, id)
	if err != nil {
		if ctx.Err() == nil { // quem chamou desistir nao e o RAWG fora
			slog.Warn("RAWG indisponivel ao buscar jogo", "id", id, "err", err)
		}
		return Details{}, false, nil
	}
	if body == nil {
		return Details{}, false, nil
	}
	g, ok := parseGame(body)
	if !ok {
		return Details{}, false, nil
	}
	desc := descriptionFromDetail(body)
	name, err := s.store.UpsertFromDetail(ctx, g, desc, s.now())
	if err != nil {
		return Details{}, false, err
	}
	return detailsFromRawg(g, name, desc), true, nil
}

// refreshInBackground: no maximo 4 ao mesmo tempo, e um por jogo. Se nao houver
// vaga, desiste -- a proxima leitura vencida tenta de novo. (O executor do
// Kotlin enfileira sem limite; aqui a maquina tem 1 GB.)
func (s *Service) refreshInBackground(id string) {
	s.background(id, func(ctx context.Context) {
		if _, _, err := s.refresh(ctx, id); err != nil {
			slog.Warn("refresh em segundo plano falhou", "id", id, "err", err)
		}
	})
}

// EnsureCached garante, em segundo plano, que o jogo esta no cache local. E
// chamado quando um evento de gameplay e criado ou alterado, para que a tela de
// detalhe do jogo ja o encontre. Melhor esforco: nunca bloqueia nem falha a
// criacao do evento. So busca no RAWG se o jogo nao esta no cache ou esta
// vencido alem do TTL rigido.
func (s *Service) EnsureCached(id string) {
	s.background(id, func(ctx context.Context) {
		c, found, err := s.store.Find(ctx, id)
		if err != nil {
			slog.Warn("ensureCached falhou", "id", id, "err", err)
			return
		}
		if found && s.now().Sub(c.RefreshedAt) <= s.hardTTL {
			return
		}
		if _, _, err := s.refresh(ctx, id); err != nil {
			slog.Warn("ensureCached falhou", "id", id, "err", err)
		}
	})
}

// background roda fn fora da requisicao, respeitando os limites de
// refreshInBackground.
func (s *Service) background(id string, fn func(ctx context.Context)) {
	s.mu.Lock()
	if s.inflight[id] {
		s.mu.Unlock()
		return
	}
	select {
	case s.slots <- struct{}{}:
	default:
		s.mu.Unlock()
		return
	}
	s.inflight[id] = true
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.inflight, id)
			s.mu.Unlock()
			<-s.slots
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		fn(ctx)
	}()
}

func summaryOf(g game, name string) Summary {
	return Summary{
		ID: g.ID, Slug: g.Slug, Name: name, BackgroundImage: g.BackgroundImage,
		Released: dateString(g.Released), Rating: numberOf(g.Rating), Metacritic: g.Metacritic,
	}
}

// summaryOfCached: o rating sai com a escala da coluna ("4.50"), como no
// detalhe servido do cache.
func summaryOfCached(c cached) Summary {
	return Summary{
		ID: c.ID, Slug: c.Slug, Name: c.Name, BackgroundImage: c.BackgroundImage,
		Released: dateString(c.Released), Rating: numberOf(c.Rating), Metacritic: c.Metacritic,
	}
}

func detailsFromRawg(g game, name string, desc *string) Details {
	return Details{
		ID: g.ID, Slug: g.Slug, Name: name, BackgroundImage: g.BackgroundImage,
		Released: dateString(g.Released), Rating: numberOf(g.Rating), Metacritic: g.Metacritic,
		DescriptionRaw: desc, Genres: rawJSON(g.Genres), Platforms: rawJSON(g.Platforms),
	}
}

func detailsOf(c cached) Details {
	return Details{
		ID: c.ID, Slug: c.Slug, Name: c.Name, BackgroundImage: c.BackgroundImage,
		Released: dateString(c.Released), Rating: numberOf(c.Rating), Metacritic: c.Metacritic,
		DescriptionRaw: c.DescriptionRaw, Genres: renormalize(c.Genres), Platforms: renormalize(c.Platforms),
	}
}

func rawJSON(s *string) json.RawMessage {
	if s == nil {
		return nil
	}
	return json.RawMessage(*s)
}

// renormalize: o jsonb chega como o Postgres escreve ({"id": 1, "slug": "a"});
// o Kotlin o le pelo Jackson e re-escreve compacto, na mesma ordem. JSON
// invalido vira null, como o runCatching do parseJson.
func renormalize(b []byte) json.RawMessage {
	if b == nil {
		return nil
	}
	out, err := jackson.Normalize(b)
	if err != nil {
		return nil
	}
	return out
}

func dateString(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format("2006-01-02") // LocalDate.toString()
	return &s
}
