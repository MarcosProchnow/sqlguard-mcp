package store

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Estes testes usam um PostgreSQL de verdade e só rodam com SQLGUARD_PG_DSN definido,
// por exemplo: postgres://postgres:postgres@localhost:5432/sqlguard?sslmode=disable
// O schema public do banco é apagado e recriado a cada teste: use um banco descartável.

func pgDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("SQLGUARD_PG_DSN")
	if dsn == "" {
		t.Skip("defina SQLGUARD_PG_DSN para rodar os testes com PostgreSQL")
	}
	return dsn
}

func openPG(t *testing.T, timeout time.Duration) *Store {
	t.Helper()
	dsn := pgDSN(t)
	script, err := os.ReadFile(filepath.Join("..", "..", "testdata", "loja.sql"))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(string(script)); err != nil {
		t.Fatal(err)
	}
	st, err := Open(dsn, timeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestPGTablesEDescribe(t *testing.T) {
	st := openPG(t, 5*time.Second)
	ctx := context.Background()

	tabs, err := st.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tabs.RowCount != 4 || tabs.Rows[0][0] != "public.clientes" {
		t.Errorf("tabelas inesperadas: %+v", tabs.Rows)
	}

	for _, nome := range []string{"pedidos", "public.pedidos"} {
		cols, err := st.Describe(ctx, nome)
		if err != nil {
			t.Fatalf("Describe(%q): %v", nome, err)
		}
		if cols.RowCount != 4 || cols.Rows[0][0] != "id" {
			t.Errorf("colunas de %q inesperadas: %+v", nome, cols.Rows)
		}
	}
	if _, err := st.Describe(ctx, "nao_existe"); err == nil {
		t.Error("esperava erro para tabela inexistente")
	}
}

// A transação READ ONLY do PostgreSQL é a segunda barreira, independente do guard.
func TestPGRecusaEscrita(t *testing.T) {
	st := openPG(t, 5*time.Second)
	ctx := context.Background()
	for _, q := range []string{
		"DELETE FROM clientes",
		"UPDATE produtos SET preco = 0",
		"DROP TABLE pedidos",
		"INSERT INTO clientes VALUES (99, 'x', 'y', 'z')",
		"TRUNCATE itens_pedido",
	} {
		_, err := st.Query(ctx, q, 10)
		if err == nil {
			t.Errorf("o banco deveria recusar %q", q)
			continue
		}
		if !strings.Contains(err.Error(), "read-only") {
			t.Errorf("erro de %q deveria citar read-only: %v", q, err)
		}
	}
	res, err := st.Query(ctx, "SELECT COUNT(*) FROM clientes", 1)
	if err != nil || res.Rows[0][0] != int64(6) {
		t.Errorf("dados deveriam estar intactos: %v %v", res, err)
	}
}

func TestPGLimiteETimeout(t *testing.T) {
	st := openPG(t, 5*time.Second)
	res, err := st.Query(context.Background(), "SELECT generate_series(1, 1000)", 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowCount != 10 || !res.Truncated {
		t.Errorf("RowCount=%d Truncated=%v, esperado 10 e true", res.RowCount, res.Truncated)
	}

	curto := openPG(t, 300*time.Millisecond)
	start := time.Now()
	if _, err := curto.Query(context.Background(), "SELECT pg_sleep(10)", 1); err == nil {
		t.Fatal("esperava erro de tempo esgotado")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("levou %v para interromper", d)
	}
}

// O aviso de privilégios: superusuário é o pior caso, e um usuário só com SELECT não gera aviso.
func TestPGAvisaPrivilegios(t *testing.T) {
	st := openPG(t, 5*time.Second)
	ctx := context.Background()

	warns, err := st.Warnings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) == 0 || !strings.Contains(warns[0], "superusuário") {
		t.Errorf("o usuário de teste é superusuário e deveria gerar aviso: %v", warns)
	}

	dsn := pgDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	for _, q := range []string{
		`DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'leitor') THEN DROP OWNED BY leitor; DROP ROLE leitor; END IF; END $$`,
		`CREATE ROLE leitor LOGIN PASSWORD 'leitor'`,
		`GRANT USAGE ON SCHEMA public TO leitor`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA public TO leitor`,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		admin.Exec("DROP OWNED BY leitor")
		admin.Exec("DROP ROLE IF EXISTS leitor")
	})

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("leitor", "leitor")
	leitor, err := Open(u.String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer leitor.Close()
	warns, err = leitor.Warnings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Errorf("um usuário só com SELECT não deveria gerar aviso: %v", warns)
	}
	if res, err := leitor.Query(ctx, "SELECT COUNT(*) FROM clientes", 1); err != nil || res.Rows[0][0] != int64(6) {
		t.Errorf("o leitor deveria conseguir consultar: %v %v", res, err)
	}

	// um usuário que pode escrever numa tabela gera aviso
	if _, err := admin.Exec(`GRANT UPDATE ON clientes TO leitor`); err != nil {
		t.Fatal(err)
	}
	warns, err = leitor.Warnings(ctx)
	if err != nil || len(warns) != 1 || !strings.Contains(warns[0], "escrever em 1 tabela") {
		t.Errorf("deveria avisar de 1 tabela com escrita: %v %v", warns, err)
	}
}

// Confirma no banco de verdade por que o guard recusa U&, marcas de $ e as funções que
// executam texto.
func TestPGLeituraDoSQL(t *testing.T) {
	st := openPG(t, 5*time.Second)
	ctx := context.Background()

	for q, esperado := range map[string]string{
		`SELECT U&"\0075pper"('a')`: "A",
		`SELECT $é$x$é$`:            "x",
	} {
		res, err := st.Query(ctx, q, 1)
		if err != nil || res.Rows[0][0] != esperado {
			t.Errorf("%s: esperado %q, veio %v %v", q, esperado, res, err)
		}
	}
	res, err := st.Query(ctx, "SELECT query_to_xml('SELECT upper(''executado'') AS v', true, true, '')::text", 1)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := res.Rows[0][0].(string); !strings.Contains(s, "EXECUTADO") {
		t.Errorf("query_to_xml deveria executar o texto: %v", res.Rows)
	}
	// mesmo sem o guard, o texto executado não escreve
	if _, err := st.Query(ctx, "SELECT query_to_xml('DELETE FROM itens_pedido', true, true, '')", 1); err == nil {
		t.Error("o banco deveria recusar escrita dentro de query_to_xml")
	}
}

// Um DSN com protocolo simples não pode desfazer a transação READ ONLY.
func TestPGProtocoloSimplesNoDSN(t *testing.T) {
	openPG(t, 5*time.Second) // recria a base
	ctx := context.Background()
	u, err := url.Parse(pgDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	params := u.Query()
	params.Set("default_query_exec_mode", "simple_protocol")
	u.RawQuery = params.Encode()

	const ataque = "SELECT 1; COMMIT; DELETE FROM itens_pedido"
	direto, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer direto.Close()
	contar := func() (n int) {
		t.Helper()
		if err := direto.QueryRowContext(ctx, "SELECT count(*) FROM itens_pedido").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	antes := contar()

	st, err := Open(u.String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Query(ctx, ataque, 1); err == nil {
		t.Error("o store deveria recusar várias instruções")
	}
	if n := contar(); n != antes {
		t.Fatalf("o store deixou escrever: %d linhas, eram %d", n, antes)
	}

	// controle: sem a proteção do store, o mesmo texto escapa da transação READ ONLY
	tx, err := direto.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, ataque)
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	tx.Rollback()
	if n := contar(); n != 0 {
		t.Errorf("o controle deveria ter apagado as linhas, restaram %d", n)
	}
}
