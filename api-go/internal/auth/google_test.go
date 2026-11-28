package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JamesWillian/loobby-api/api-go/internal/db"
	"github.com/JamesWillian/loobby-api/api-go/internal/dbtest"
	"github.com/JamesWillian/loobby-api/api-go/internal/httpx"
	"github.com/JamesWillian/loobby-api/api-go/internal/ids"
)

const googleClient = "web.apps.googleusercontent.com"

type fakeGoogle struct {
	key     *rsa.PrivateKey
	other   *rsa.PrivateKey // chave que o "Google" nao publica
	server  *httptest.Server
	fetches atomic.Int32
	down    atomic.Bool
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	g := &fakeGoogle{}
	var err error
	if g.key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	if g.other, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.fetches.Add(1)
		if g.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		b64 := base64.RawURLEncoding.EncodeToString
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "chave-1", "kty": "RSA", "alg": "RS256",
			"n": b64(g.key.N.Bytes()), "e": b64(big.NewInt(int64(g.key.E)).Bytes()),
		}}})
	}))
	t.Cleanup(g.server.Close)
	return g
}

func (g *fakeGoogle) verifier() *GoogleVerifier {
	return NewGoogleVerifier([]string{googleClient, " ios.apps.googleusercontent.com ", ""}, g.server.URL)
}

func (g *fakeGoogle) token(key *rsa.PrivateKey, header string, claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	signing := segment(header) + "." + segment(string(payload))
	digest := sha256.Sum256([]byte(signing))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func googleClaims(overrides map[string]any) map[string]any {
	now := time.Now().Unix()
	c := map[string]any{
		"iss": "https://accounts.google.com", "aud": googleClient, "sub": "1234567890",
		"email": "fulana@gmail.com", "name": "Fulana", "picture": "https://exemplo.com/f.png",
		"iat": now - 10, "exp": now + 3600,
	}
	for k, v := range overrides {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

const rs256 = `{"alg":"RS256","kid":"chave-1","typ":"JWT"}`

func TestGoogleTokenValido(t *testing.T) {
	g := newFakeGoogle(t)
	v := g.verifier()
	id, err := v.Verify(context.Background(), g.token(g.key, rs256, googleClaims(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if id.Subject != "1234567890" || *id.Email != "fulana@gmail.com" || *id.Name != "Fulana" || *id.Picture != "https://exemplo.com/f.png" {
		t.Errorf("identidade: %+v", id)
	}
	aceitos := map[string]map[string]any{
		"emissor sem https":           {"iss": "accounts.google.com"},
		"outro client id do app":      {"aud": "ios.apps.googleusercontent.com"},
		"audiencia em lista":          {"aud": []string{googleClient}},
		"vencido ha 4 minutos":        {"exp": time.Now().Unix() - 240, "iat": time.Now().Unix() - 4000},
		"emitido 4 minutos no futuro": {"iat": time.Now().Unix() + 240},
		"sem nome e sem foto":         {"name": nil, "picture": nil},
		"nome que nao e texto":        {"name": 42},
	}
	for name, o := range aceitos {
		if _, err := v.Verify(context.Background(), g.token(g.key, rs256, googleClaims(o))); err != nil {
			t.Errorf("%s: deveria ser aceito, veio %v", name, err)
		}
	}
	// chave sem "kid" conhecido: tenta todas, como a biblioteca do Google
	if _, err := v.Verify(context.Background(), g.token(g.key, `{"alg":"RS256","kid":"desconhecida"}`, googleClaims(nil))); err != nil {
		t.Errorf("kid desconhecido deveria tentar as chaves publicadas: %v", err)
	}
	if n := g.fetches.Load(); n != 1 {
		t.Errorf("as chaves do Google deveriam ser buscadas uma vez e guardadas; foram %d", n)
	}
	// `name` que nao e texto e ignorado (o `as? String` do Kotlin)
	id, _ = v.Verify(context.Background(), g.token(g.key, rs256, googleClaims(map[string]any{"name": 42})))
	if id == nil || id.Name != nil {
		t.Errorf("name numerico deveria virar nil: %+v", id)
	}
}

// Token legivel mas reprovado: sempre o mesmo 401, sem dizer o motivo.
func TestGoogleTokenReprovado(t *testing.T) {
	g := newFakeGoogle(t)
	v := g.verifier()
	now := time.Now().Unix()
	cases := map[string]string{
		"de outro app":         g.token(g.key, rs256, googleClaims(map[string]any{"aud": "outro.apps.googleusercontent.com"})),
		"lista com outro app":  g.token(g.key, rs256, googleClaims(map[string]any{"aud": []string{googleClient, "outro"}})),
		"sem audiencia":        g.token(g.key, rs256, googleClaims(map[string]any{"aud": nil})),
		"emissor errado":       g.token(g.key, rs256, googleClaims(map[string]any{"iss": "https://accounts.exemplo.com"})),
		"vencido ha 6 minutos": g.token(g.key, rs256, googleClaims(map[string]any{"exp": now - 360, "iat": now - 4000})),
		"emitido no futuro":    g.token(g.key, rs256, googleClaims(map[string]any{"iat": now + 360})),
		"sem exp":              g.token(g.key, rs256, googleClaims(map[string]any{"exp": nil})),
		"assinado por outra":   g.token(g.other, rs256, googleClaims(nil)),
		"algoritmo trocado":    g.token(g.key, `{"alg":"HS256","kid":"chave-1"}`, googleClaims(nil)),
	}
	for name, token := range cases {
		_, err := v.Verify(context.Background(), token)
		var he *httpx.Error
		if !errors.As(err, &he) || he.Status != 401 || *he.Message != "Token do Google inválido" {
			t.Errorf("%s: esperava 401 \"Token do Google inválido\", veio %v", name, err)
		}
	}
}

// Token ILEGIVEL: no Kotlin a biblioteca do Google estoura de formas
// diferentes, e cada uma vira uma resposta diferente (medido uma a uma).
func TestGoogleTokenIlegivel(t *testing.T) {
	g := newFakeGoogle(t)
	v := g.verifier()
	guava := "com.google.common.io.BaseEncoding$DecodingException: "
	cases := []struct {
		name, token string
		status      int
		message     *string // nil = message null no envelope
	}{
		{"sem pontos", "nao-e-um-token", 400, nil},
		{"um ponto so", segment(rs256) + ".abc", 400, nil},
		{"pontos demais", "nao.e.um.id.token", 400, nil},
		{"cabecalho sem alg", segment(`{"kid":"x"}`) + "." + segment(`{}`) + ".AAAA", 400, nil},
		{"caractere fora do base64", "a!b.cd.ef", 400, strPtr(guava + "Unrecognized character: !")},
		{"tamanho impossivel", "abcde.cd.ef", 400, strPtr(guava + "Invalid input length 5")},
		{"cabecalho que e JSON mas nao objeto", segment(`"texto"`) + "." + segment(`{}`) + ".AAAA", 400, strPtr("")},
	}
	for _, c := range cases {
		_, err := v.Verify(context.Background(), c.token)
		var he *httpx.Error
		if !errors.As(err, &he) || he.Status != c.status {
			t.Errorf("%s: esperava %d, veio %v", c.name, c.status, err)
			continue
		}
		if (he.Message == nil) != (c.message == nil) || (he.Message != nil && *he.Message != *c.message) {
			t.Errorf("%s: mensagem %v, esperava %v", c.name, deref(he.Message), deref(c.message))
		}
	}
	// trecho que nao e JSON: erro de leitura no Kotlin, 500 -- aqui, um erro comum
	_, err := v.Verify(context.Background(), segment(`isto nao e json`)+"."+segment(`{}`)+".AAAA")
	var he *httpx.Error
	if err == nil || errors.As(err, &he) {
		t.Errorf("cabecalho que nao e JSON deveria ser erro interno (500), veio %v", err)
	}
}

func strPtr(s string) *string { return &s }

func deref(s *string) string {
	if s == nil {
		return "<null>"
	}
	return *s
}

// Sem as chaves do Google nao ha como decidir: e erro interno (500), nunca um
// "token invalido" -- o usuario nao fez nada errado.
func TestGoogleForaDoAr(t *testing.T) {
	g := newFakeGoogle(t)
	g.down.Store(true)
	_, err := g.verifier().Verify(context.Background(), g.token(g.key, rs256, googleClaims(nil)))
	var he *httpx.Error
	if err == nil || errors.As(err, &he) {
		t.Errorf("esperava erro interno, veio %v", err)
	}
}

// generateUsername do Kotlin: minusculas, espaco vira "_", so letras, digitos e
// "_", 12 caracteres, e um sufixo de 4 hexadecimais.
func TestGoogleUsername(t *testing.T) {
	cases := map[string]string{
		"Fulana da Silva Sauro": "fulana_da_si",
		"fluxo.sem.nome":        "fluxosemnome",
		"José Ação":             "josé_ação",
		"A":                     "a",
		"!!!":                   "",
		"Jogador 😀 Um":          "jogador__um",
	}
	for name, base := range cases {
		got := googleUsername(name)
		if !regexp.MustCompile(`^` + regexp.QuoteMeta(base) + `_[0-9a-f]{4}$`).MatchString(got) {
			t.Errorf("googleUsername(%q) = %q, esperava %q + _xxxx", name, got, base)
		}
	}
}

// ---- conversao de anonimo em conta Google (ACHADOS.md §33) ----

// googleSetup e o servico com o verificador do Google falso.
func googleSetup(t *testing.T) (*Service, *pgxpool.Pool, *fakeGoogle) {
	t.Helper()
	s, pool, _ := testService(t, Options{})
	g := newFakeGoogle(t)
	s.google = g.verifier()
	return s, pool, g
}

// novaIdentidade sorteia um sub e um email, para os testes nao colidirem no
// banco compartilhado.
func novaIdentidade(overrides map[string]any) map[string]any {
	c := map[string]any{"sub": "sub-" + ids.New(), "email": ids.New()[:8] + "@teste.local", "name": "Fulana Google"}
	for k, v := range overrides {
		c[k] = v
	}
	return c
}

// googleLogin chama LoginWithGoogle e apaga, no fim, a conta que ela devolveu
// (se foi criada pelo login, o dbtest nao a conhece).
func googleLogin(t *testing.T, s *Service, pool *pgxpool.Pool, g *fakeGoogle, anonID string, identity map[string]any) authResponse {
	t.Helper()
	resp, err := s.LoginWithGoogle(context.Background(), g.token(g.key, rs256, googleClaims(identity)), anonID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dbtest.Delete(pool, resp.UserID) })
	return resp
}

func TestGoogleConverteOAnonimoNoMesmoUsuario(t *testing.T) {
	s, pool, g := googleSetup(t)
	ctx := context.Background()
	anon := dbtest.User(t, pool, 0)
	before, err := s.q.FindUser(ctx, anon)
	if err != nil {
		t.Fatal(err)
	}
	identity := novaIdentidade(map[string]any{"picture": "https://exemplo.com/g.png"})

	resp := googleLogin(t, s, pool, g, anon, identity)

	if resp.UserID != anon {
		t.Fatalf("o anonimo deveria virar a conta Google com o MESMO id: era %s, veio %s", anon, resp.UserID)
	}
	if len(resp.Roles) != 1 || resp.Roles[0] != "USER" {
		t.Errorf("depois de convertido nao e mais ANON: %v", resp.Roles)
	}
	if resp.Username != before.Username {
		t.Errorf("o username do anonimo fica: era %q, veio %q", before.Username, resp.Username)
	}
	claims, terr := s.tokens.Verify(resp.AccessToken)
	if terr != nil || claims.Subject != anon {
		t.Errorf("o token novo e do mesmo usuario: %+v %v", claims, terr)
	}

	u, err := s.q.FindUser(ctx, anon)
	if err != nil {
		t.Fatal(err)
	}
	if u.AuthProvider != 2 || u.Username != before.Username || u.Displayname != before.Displayname {
		t.Errorf("usuario depois: provider %d, %q/%q (antes %q/%q)", u.AuthProvider, u.Username, u.Displayname, before.Username, before.Displayname)
	}
	if deref(u.AvatarUrl) != "https://exemplo.com/g.png" {
		t.Errorf("sem avatar, fica com a foto do Google: %s", deref(u.AvatarUrl))
	}
	creds, err := s.q.FindGoogleCredentials(ctx, anon)
	if err != nil {
		t.Fatalf("as credenciais Google deveriam estar no usuario anonimo: %v", err)
	}
	if creds.GoogleID != identity["sub"] || creds.Email != identity["email"] {
		t.Errorf("credenciais: %+v, esperava %v", creds, identity)
	}

	// Entrar de novo com o mesmo Google, sem token, cai na mesma conta.
	again := googleLogin(t, s, pool, g, "", identity)
	if again.UserID != anon {
		t.Errorf("o login seguinte deveria entrar na conta convertida: %s", again.UserID)
	}
}

func TestGoogleConversaoNaoTrocaAvatarNemNomes(t *testing.T) {
	s, pool, g := googleSetup(t)
	ctx := context.Background()
	anon := dbtest.User(t, pool, 0)
	if _, err := pool.Exec(ctx, `UPDATE users SET avatar_url = 'https://exemplo.com/meu.png', displayname = 'Meu Nome' WHERE id = $1`, anon); err != nil {
		t.Fatal(err)
	}
	googleLogin(t, s, pool, g, anon, novaIdentidade(map[string]any{"picture": "https://exemplo.com/g.png", "name": "Nome Do Google"}))
	u, err := s.q.FindUser(ctx, anon)
	if err != nil {
		t.Fatal(err)
	}
	if deref(u.AvatarUrl) != "https://exemplo.com/meu.png" || u.Displayname != "Meu Nome" {
		t.Errorf("avatar e displayname do anonimo ficam: %s / %s", deref(u.AvatarUrl), u.Displayname)
	}
}

// Conta Google que ja existe: e login, e quem estava anonimo TROCA de usuario.
// O anonimo nao e tocado.
func TestGoogleJaConhecidoTrocaOAnonimo(t *testing.T) {
	s, pool, g := googleSetup(t)
	ctx := context.Background()
	identity := novaIdentidade(nil)
	existing := googleLogin(t, s, pool, g, "", identity) // cria a conta Google, sem token
	anon := dbtest.User(t, pool, 0)

	resp := googleLogin(t, s, pool, g, anon, identity)

	if resp.UserID != existing.UserID || resp.UserID == anon {
		t.Fatalf("deveria trocar para a conta Google %s, veio %s (anonimo %s)", existing.UserID, resp.UserID, anon)
	}
	u, err := s.q.FindUser(ctx, anon)
	if err != nil {
		t.Fatal(err)
	}
	if u.AuthProvider != 0 {
		t.Errorf("o anonimo continua anonimo, provider %d", u.AuthProvider)
	}
	if _, err := s.q.FindGoogleCredentials(ctx, anon); !db.NotFound(err) {
		t.Errorf("o anonimo nao ganha credenciais Google: %v", err)
	}
}

// Quem nao e anonimo nao e convertido: o Google desconhecido vira conta nova,
// como antes, e a conta de quem chamou nao muda.
func TestGoogleSoConverteAnonimoPuro(t *testing.T) {
	s, pool, g := googleSetup(t)
	ctx := context.Background()

	emailUser := dbtest.User(t, pool, 1)
	googleUser := dbtest.User(t, pool, 2)
	// dado antigo: auth_provider 0, mas com email e senha
	legacy, _ := registered(t, s, pool)
	if _, err := pool.Exec(ctx, `UPDATE users SET auth_provider = 0 WHERE id = $1`, legacy); err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"conta de email":         emailUser,
		"conta Google":           googleUser,
		"anonimo com senha":      legacy,
		"usuario que nao existe": ids.New(),
	}
	for name, caller := range cases {
		identity := novaIdentidade(nil)
		resp := googleLogin(t, s, pool, g, caller, identity)
		if resp.UserID == caller {
			t.Errorf("%s: nao deveria ser convertido", name)
			continue
		}
		creds, err := s.q.FindGoogleCredentials(ctx, resp.UserID)
		if err != nil || creds.GoogleID != identity["sub"] {
			t.Errorf("%s: a conta nova deveria ter as credenciais Google: %+v %v", name, creds, err)
		}
		if _, err := s.q.FindGoogleCredentials(ctx, caller); !db.NotFound(err) {
			t.Errorf("%s: quem chamou nao ganha credenciais Google: %v", name, err)
		}
	}
	if u, err := s.q.FindUser(ctx, legacy); err != nil || u.AuthProvider != 0 {
		t.Errorf("o dado antigo nao e tocado: %+v %v", u, err)
	}
}

// Pela rota: o token do anonimo, se veio, e o que decide quem vira a conta Google.
func TestGoogleRotaUsaOTokenDoAnonimo(t *testing.T) {
	s, pool, g := googleSetup(t)
	handler := NewFilter(s.tokens, false, func(string, string) bool { return true }).Wrap(func() http.Handler {
		mux := http.NewServeMux()
		NewHandler(s).Register(mux)
		return mux
	}())
	post := func(identity map[string]any, bearer string) authResponse {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"idToken": g.token(g.key, rs256, googleClaims(identity))})
		req := httptest.NewRequest(http.MethodPost, "/auth/google", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		var resp authResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dbtest.Delete(pool, resp.UserID) })
		return resp
	}

	anon := dbtest.User(t, pool, 0)
	token := s.tokens.Access(anon, "anon", []string{"ANON"})
	if got := post(novaIdentidade(nil), token); got.UserID != anon {
		t.Errorf("com o token do anonimo, a conta Google e a dele: %s", got.UserID)
	}

	if got := post(novaIdentidade(nil), ""); got.UserID == anon {
		t.Errorf("sem token nasce uma conta nova: %s", got.UserID)
	}
}
