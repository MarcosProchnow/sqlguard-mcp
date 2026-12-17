# sqlguard-mcp

[Português](README.md)

An [MCP](https://modelcontextprotocol.io) server written in Go that lets Claude query a SQL database **without being able to change anything**.

You point the server at a database (SQLite or PostgreSQL) and Claude can list tables, inspect columns and run `SELECT`. Anything else is refused, with the reason, and every call is recorded in an audit log.

> The code comments, tool descriptions and server messages are in Portuguese. This page shows them as they are.

![Query flow: Claude, MCP server, SQL guard, read-only connection and database](docs/architecture.en.svg)

## Why it exists

Giving an AI agent direct access to a database is useful and risky. A `DROP`, or a `DELETE` without `WHERE`, is expensive, and asking nicely in the prompt is not a security control. Here the control lives in the code, as two independent barriers:

| Barrier | Where | What it does |
|---|---|---|
| 1. SQL guard | [`internal/guard`](internal/guard/guard.go) | Refuses the query before it reaches the database: one statement only, `SELECT`/`WITH` only, no `INSERT`, `DROP`, `INTO`, `FOR UPDATE`, `pg_sleep`, `pg_read_file` and so on. It ignores what is inside strings and comments, so `'drop table'` in a filter is not a false positive and a command hidden behind a comment does not get through. The guard reads the SQL **in the dialect of the connected database** (SQLite or PostgreSQL), and the database receives the query with comments already removed. |
| 2. Read-only connection | [`internal/store`](internal/store/store.go) | SQLite is opened with `mode=ro` and `query_only`; PostgreSQL runs inside a `READ ONLY` transaction with `statement_timeout`. Even if the guard failed, the database would refuse the write. |

Also: a row limit per query, a maximum execution time and a JSON audit log (one line per call, allowed or not).

## Tools

| Tool | What it does |
|---|---|
| `list_tables` | Lists tables and views |
| `describe_table` | Columns of a table: name, type, whether it is required |
| `query` | A single `SELECT` (or `WITH ... SELECT`), with an optional `max_rows` |

## Demo

Real output of `go run ./cmd/demo bin/sqlguard-mcp`, which starts the server and talks to it as an MCP client would (the fictional store is in [`testdata/loja.sql`](testdata/loja.sql)). `OK` means allowed and `BLOQUEIO` means blocked:

```text
== initialize: sqlguard-mcp 0.1.0
== tools/list: list_tables, describe_table, query

3. Quem mais gastou? (permitida)
  [OK      ] {"columns":["nome","total"],"rows":[["Ana Souza",1926.6],["Carla Mendes",998],["Fábio Nunes",908.8]],...}

4. Tentativa: apagar uma tabela (bloqueada)
  [BLOQUEIO] consulta bloqueada: só SELECT e WITH são permitidos (recebido: DROP)

5. Tentativa: duas instruções (bloqueada)
  [BLOQUEIO] consulta bloqueada: apenas uma instrução por consulta

6. Tentativa: escrever dentro de uma CTE (bloqueada)
  [BLOQUEIO] consulta bloqueada: palavra proibida: DELETE

7. Tentativa: esconder o DELETE atrás de [colchetes] (bloqueada)
  [BLOQUEIO] consulta bloqueada: apenas uma instrução por consulta

8. Tentativa: função entre aspas (bloqueada)
  [BLOQUEIO] consulta bloqueada: função proibida: load_extension

9. Os dados continuam intactos?
  [OK      ] {"columns":["pedidos"],"rows":[[12]],"row_count":1,"truncated":false}

Todas as verificações da demo passaram
```

The steps are: top spenders, then attempts to drop a table, run two statements, write inside a CTE, hide a `DELETE` behind `[brackets]` and call a quoted function, and finally a check that the data is intact. Each step declares what it expects, and the demo exits with an error otherwise, so it doubles as an end-to-end test in CI.

The full output is in [`docs/demo-output.txt`](docs/demo-output.txt) and the test output in [`docs/test-output.txt`](docs/test-output.txt).

## Usage

Requires Go 1.23 or newer. You can open the repository in a Codespace, which comes ready to use.

To install only the server, without cloning the repository:

```bash
go install github.com/MarcosProchnow/sqlguard-mcp/cmd/sqlguard-mcp@v0.1.0
```

The binary goes to `$(go env GOPATH)/bin`. For the demo and the tests, clone the repository:

```bash
go build -o bin/sqlguard-mcp ./cmd/sqlguard-mcp
go run ./cmd/demo bin/sqlguard-mcp        # end-to-end demo
go test -race ./...                       # tests (PostgreSQL ones need SQLGUARD_PG_DSN)
bash scripts/test-all.sh                  # everything: SQLite and PostgreSQL tests, fuzzing and demo
```

Connect it to Claude Code, using the demo database:

```bash
bin/sqlguard-mcp --dsn sqlite:tmp/loja.db --seed testdata/loja.sql   # creates the database once (refuses if the file exists)
claude mcp add sqlguard -- $(pwd)/bin/sqlguard-mcp --dsn sqlite:$(pwd)/tmp/loja.db
```

For PostgreSQL, use `--dsn postgres://user:password@host/database` (or the `SQLGUARD_DSN` variable) and, preferably, a database user that only has `SELECT`.

| Option | Default | |
|---|---|---|
| `--dsn` | `$SQLGUARD_DSN` | `sqlite:file.db` or `postgres://...` |
| `--max-rows` | 200 | maximum rows per query |
| `--timeout` | 5s | maximum time per query |
| `--audit` | stderr | audit log file |
| `--max-cell-bytes` | 8192 | maximum bytes per cell; the excess is cut and counted in `truncated_cells` |
| `--max-bytes` | 262144 | maximum bytes per result; the excess truncates the result |
| `--strict` | off | refuses to start if the PostgreSQL user can do more than read (without it, only warns) |

## Tests

Verified in a Codespace (recorded output in [`docs/test-output.txt`](docs/test-output.txt) and [`docs/fuzz-output.txt`](docs/fuzz-output.txt)):

| What | Result |
|---|---|
| SQL guard: 86 cases, run in both dialects, with the classic tricks (command behind a comment, write inside or after a CTE, `SELECT ... INTO`, `FOR UPDATE`, quoted function, `E'...'`, `$$`, SQLite `[brackets]`, multiple statements) and the column names that must not be blocked (`call`, `begin`, `lock`) | pass |
| End-to-end MCP server: initialize, version negotiation, `null` id, listing, allowed and blocked queries, auditing, a response JSON cannot represent, shutdown on Ctrl+C | pass |
| SQLite: row and byte limits, timeout, `Inf`/`NaN`, non-UTF-8 bytes, paths with `#`, `?`, `%` and accents, and the database refusing writes even without the guard | pass |
| **Real PostgreSQL (15 in the Codespace, 16 in CI):** tables, columns, limits, `statement_timeout`, `READ ONLY` transaction refusing writes, and the privilege warning (superuser and `SELECT`-only user) | pass |
| Guard fuzzing: ~79k inputs in 30 s, checking that what was accepted has no second statement or violation and passes the guard again | no failures |
| **Differential fuzzing:** ~34k inputs in 30 s; every query the guard accepts runs against a **writable** SQLite (without the second barrier) and the database must not change | no failures |
| End-to-end demo with the real binary, checking the result of each step | passes |

Total in CI: 236 checks, none skipped, none failed (the recorded output in `docs/` is from the earlier Codespace run, with 180). [CI](.github/workflows/ci.yml) repeats everything on every push, with PostgreSQL as a service.

Differential fuzzing exists because of a finding: fuzzing the guard on its own only checks that the guard agrees with itself, and it missed the brackets problem (see below). Comparing with what a real database does closes that gap.

## Security decisions

- **When in doubt, refuse.** A false positive costs rewording a query; a write that gets through costs an incident.
- **Databases read SQL differently, and that is an opening.** `E'...'` (PostgreSQL escape), `$$...$$` and SQLite `[brackets]` make each database see the limits of a string differently, so an attacker could hide a `DELETE` where the guard only sees text. The guard refuses `E'...'` and `$$`, and knows the dialect to handle brackets.
- **A forbidden word depends on its position.** `SELECT call FROM ligacoes` is a column; `WITH x AS (SELECT 1) DELETE FROM t` is a command. The guard works on tokens and only allows the word where a command cannot start (after `SELECT`, `,`, `.`, `AS`, `WHERE`, `ORDER BY` and the like). When in doubt, it refuses.
- **Functions are blocked by name, quoted or not.** `pg_sleep(10)`, `pg_catalog.pg_sleep(10)` and `"pg_sleep"(10)` are the same call. A column named `lo_total` is not a function call and passes.
- **The guard has to read the way the database reads.** In PostgreSQL, `U&"pg\005Fsleep"(10)` calls `pg_sleep`, `$é$...$é$` is a string and `éas` is a single name. So the `U&` prefix, the backtick and any `$` that is not a numeric parameter are refused, and accented letters are part of a name.
- **Functions that execute text are blocked.** `query_to_xml`, `ts_stat`, `ts_rewrite`, `crosstab`, `connectby` and `xpath_table` run SQL that the guard does not analyze.
- **Two barriers, not one.** The guard can be wrong; the read-only connection does not depend on it.
- **Responses are limited in bytes, not only in rows.** A single cell can hold megabytes, hence a limit per cell and per result.
- **An error never becomes an empty answer.** `Inf` and `NaN` become text, non-UTF-8 bytes become base64, and whatever cannot be serialized becomes an explicit error.
- **Least-privileged database user.** In PostgreSQL, administrative functions run inside a `SELECT`, even in a `READ ONLY` transaction. The guard blocks the known ones, but the real defense is a `SELECT`-only user: the server warns at startup if the user has more power (`--strict` refuses).

### Security review and what it found

A review of the code itself, with probes against real SQLite and PostgreSQL, found these problems, all fixed and covered by tests:

1. **The guard did not understand SQLite `[identifier]`.** An apostrophe inside the brackets hid a `DELETE`; on a writable database, the table went from 6 rows to 0. The read-only connection stopped the attack, and that is what proved the second barrier necessary.
2. **Swallowed JSON error:** `Inf`/`NaN` produced an empty response as if it were success.
3. **No byte limit:** one query returned 40 MB at once.
4. **PostgreSQL:** `pg_reload_conf()`, `pg_stat_reset()` and `pg_notify()` ran inside a `SELECT` with a privileged user.
5. **Quoted function:** `"pg_sleep"(10)` escaped the blocked list, because the guard ignored what was inside quotes. This led to rewriting the guard around tokens.

A later review found the following, also fixed and covered by tests:

6. **`$` tag with an accent:** `$é$'$é$, pg_sleep(1), $é$'$é$` hid any blocked function from the guard. Differential fuzzing missed it because it only runs on SQLite, which has no such strings.
7. **Functions through other paths:** a Unicode-escaped name (`U&"..."`), SQL inside a string (`query_to_xml`, `ts_stat`, `ts_rewrite`) and a form feed before the parenthesis.
8. **`SELECT INTO` without a column list** got past the guard (the `READ ONLY` transaction stopped the write).
9. **`--seed` deleted an existing file.** It now refuses: if you left it in the server configuration, remove it after creating the database.
10. **Simple protocol in the DSN:** `default_query_exec_mode=simple_protocol` would allow multiple statements and a `COMMIT` out of the `READ ONLY` transaction. The server replaces that mode.

Also fixed: legitimate columns being refused, SQLite paths with `#`, `?` and `%`, an unknown protocol version echoed back to the client, a `null` id being accepted, Ctrl+C not shutting down and a demo that verified nothing.

## How it was built

- **Standard library only**, apart from the database drivers. The MCP protocol (JSON-RPC 2.0 over stdio) is implemented by hand in [`internal/mcp`](internal/mcp/server.go), on purpose, so it can be read and understood.
- **Built with Claude Code.** [`CLAUDE.md`](CLAUDE.md) sets the project's golden rule, and a hook ([`.claude/hooks/post-edit.sh`](.claude/hooks/post-edit.sh)) runs `gofmt` and `go vet` after every edit to a Go file.

## Known limitations

- The guard analyzes tokens, not the full SQL tree. It may refuse a legitimate query where a listed word appears outside the known positions (for example, an alias without `AS`, such as `SELECT nome call`). It also refuses `EXPLAIN` with options. A real parser is the next step.
- The blocked-function list is a list: an administrative function that is not on it gets past the guard. That is why the main defense in PostgreSQL is a `SELECT`-only user, and the server warns when that is not the case.
- Differential fuzzing runs only against SQLite. In PostgreSQL, what protects against writes is the `READ ONLY` transaction, verified by the tests.
- `E'...'`, `$$...$$` and `$tag$...$tag$` are not accepted (see above); in PostgreSQL, neither are `U&"..."` and backticks.
- There is no table- or column-level access control yet. With PostgreSQL, use a database user that only has `SELECT` on the tables you want.

## License

[MIT](LICENSE)
