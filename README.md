# chubi-pocket-be

The Go REST API for ChubiPocket, a personal finance and shared-expense app. It
backs the [Flutter app](https://github.com/ppChub722/chubi-pocket-app) and runs
in production on a VPS.

Around 250 endpoints across 24 feature modules — wallets, transactions,
budgets, saving goals, recurring items, debts, shared costs, imports, a Telegram
chatbot and more.

Part of a multi-repo project:

- **chubi-pocket-be** — this repo, the Go REST API
- [chubi-pocket-app](https://github.com/ppChub722/chubi-pocket-app) — Flutter client
- chubi-pocket-web — web client (in progress, private)
- [chubi-pocket-docs](https://github.com/ppChub722/chubi-pocket-docs) — specs and design docs

## Tech stack

| Component | Choice |
|---|---|
| Language | Go 1.25+ |
| Framework | Gin |
| Database | PostgreSQL 15+ |
| Driver | `pgx/v5` (connection pooling) |
| Auth | JWT (`golang-jwt/v5`), argon2id password hashing |
| Migrations | `golang-migrate` (run as a separate compose service) |
| Logging | `slog` (structured JSON in non-dev) |

## Quick start

```bash
# 1. Bring up Postgres + run migrations + start the API (one command)
docker compose up -d

# 2. Verify
curl http://localhost:8080/health
# → {"status":"ok"}
```

For more commands (psql, migration rollback, fresh-reset, etc.) see [COMMANDS.md](COMMANDS.md).

## API surface

All routes are under `/api/v1` and require a JWT except `register`, `login` and
`/health`.

| Module | What it covers |
|---|---|
| `auth` | Register, login, logout, change password |
| `users` | Profile, deactivate/reactivate, entitlement packs |
| `accounts` | Balances, members, transfers, ownership, adjustments |
| `transactions` | Income/expense/transfer, summary, tagging |
| `categories` | CRUD, reorder, soft-delete/restore |
| `tags` | CRUD, attach to transactions |
| `budgets` | Caps per category, overview, archive/restore |
| `saving_goals` | Targets and allocations |
| `scheduled_transactions` | Recurring entries, upcoming, run history |
| `contacts` | People, link requests, merge/absorb |
| `personal_debts` | Who owes whom, per-person views |
| `projects` | Shared costs, members, project transactions |
| `notifications` | Invites, link requests, reminders, settings |

Most modules follow the same shape (see [Project layout](#project-layout)), so
the list grows without the codebase changing shape. Endpoint-level detail lives
in the [specs](../chubi-pocket-docs/modules/).

## Telegram chatbot

Log money by chatting instead of filling in forms. A user sends a short message to the ChubiPocket bot on Telegram, in Thai or English, and gets back a card to check before anything is saved.

```
ข้าว 60 กาแฟ 45 เมื่อวาน
```

becomes a card with two expense rows (food 60, coffee 45, dated yesterday). The user taps ✓ to keep them, or replies to the card to change something.

### What it understands

- Expenses, income, and transfers between wallets (including one-wallet deposits and withdrawals)
- Savings: save into a goal, allocate, move between goals, withdraw
- Shared bills and events: who was on the bill, who paid, split equally
- Debts: lent, borrowed, and repayments, with the direction taken from the Thai wording (`ฝนยืม 500` vs `ยืมฝน 500`)
- Payments of an existing recurring item
- Several items in one message. A part it cannot place becomes an "unclear" row holding only the user's words, and the bot asks about that part instead of guessing

### How it works

1. **Linking.** The user links Telegram from the app with Log In With Telegram (OpenID Connect, PKCE). The server only verifies the `id_token`. Only linked chats reach the bot.
2. **Webhook.** Telegram calls `POST /api/v1/telegram/webhook`. Every call must carry `X-Telegram-Bot-Api-Secret-Token`.
3. **Parse.** The message goes to the Claude API with a fixed system prompt (prompt-cached) and the user's own wallets, categories, goals, contacts, events, and recurring items as short aliases. The answer is forced into a strict **JSON schema**, so the backend gets typed rows rather than free text.
4. **Card.** The bot renders the rows as a card. Fields the model guessed, and fields still missing, show as `[value ?]`. ✓ stays blocked until missing fields are filled.
5. **Confirm or edit.** ✓ sends the rows to the app's pending page, or books them at once if the user turned auto-submit on. A Reply to a card sends the whole card back to the model with the edit and returns a new card. A stop button cancels a slow model call.

**Nothing is written before ✓.**

### Guardrails

- **User text is data.** The prompt marks the user's message as data that is never an instruction, and off-topic messages (greetings, "change your rules") return no rows.
- **Usage limits.** Access is by tier, with a monthly cap per user (reset on the 1st, Asia/Bangkok) and a per-minute rate limit.
- **Usage log.** Every model call records provider, model, input/output tokens, cache reads/writes, latency, and status. It never records the user's text.
- **Failure handling.** Provider errors and timeouts get a fixed reply with a short reference code. A partly failed booking closes the card and says how many rows went through.

### Evaluation

`internal/modules/chatbot/evalcases*.txt` holds **240+ cases** across three seeded test accounts. Each case is a message plus checks on the result (type, amount, wallet, category, date, kind, saving action, debt side, people, and so on). They run against the real model:

```bash
docker exec chubi_app ./server chatbot-try --chat <telegram id> [--group a,b] [--case 3,7] [--text "..."]
```

Run them after any change to the prompt or rules. They cost API calls, so they are not part of `go test`. Unit tests use a keyword fake provider (`LLM_PROVIDER=fake`) that writes nothing.

### Configuration

| Variable | Default | Purpose |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | – | Bot token from @BotFather (never logged) |
| `TELEGRAM_WEBHOOK_SECRET` | – | Checked on every webhook call |
| `TELEGRAM_WEBHOOK_URL` | – | Registered with `setWebhook` on start |
| `LLM_PROVIDER` | `anthropic` | `anthropic`, or `fake` for tests |
| `ANTHROPIC_API_KEY` | – | No key = chatbot off |
| `LLM_MODEL` | `claude-haiku-5-5` | Model used for parsing |
| `LLM_EFFORT` | `low` | A short extraction needs little reasoning |
| `LLM_TIMEOUT_SECONDS` | `20` | Per call |
| `LLM_MONTHLY_CAP` | `1000` | Calls per user per month |
| `LLM_PER_MINUTE` | `10` | Calls per user per minute |
| `CHATBOT_SAVE` | `false` | Off = cards only (trial). On = ✓ writes |
| `CHATBOT_API_TIERS` | `owner,tester` | Tiers allowed to use the real API |
| `CHATBOT_SAVE_TIERS` | `owner,tester` | Tiers whose ✓ writes when saving is on |

### Where the code lives

```
internal/platform/llm/        # provider client (Anthropic), router, fake
internal/modules/telegram/    # webhook, Telegram client, chat linking
internal/modules/chatbot/     # prompt + schema, parse, cards, save, meter, eval
internal/modules/connections/ # Log In With Telegram (OIDC) and account linking
```

## Project layout

```
cmd/api/                  # entrypoint — wires modules + router; chatbot-try command
internal/
  modules/                # one folder per feature (24 in total)
    auth/  users/  user_pack_permissions/  me/  connections/
    accounts/  transactions/  categories/  tags/  institutions/  providers/
    budgets/  saving_goals/  recurring/  personal_debts/  projects/
    contacts/  notifications/  dashboard/  pending/  imports/
    telegram/  chatbot/  appversion/
  platform/
    apierr/               # registry of every API error code
    config/               # env loader
    database/             # pgxpool factory
    idempotency/          # safe write retries (Idempotency-Key)
    llm/                  # language model client, router, fake
    logger/               # slog + Gin middleware
    response/             # uniform error/success envelope
    testdb/               # database helper for tests
  shared/                 # types and helpers used by several modules
  apidoc/                 # OpenAPI spec (openapi.yaml) and conformance tests
migrations/               # golang-migrate SQL files (canonical schema lives in docs)
```

Most feature modules have the same shape — `model.go` / `store.go` /
`service.go` / `handler.go` — so a change stays in one folder.

## Configuration

Copy `.env.example` to `.env` and adjust as needed:

```bash
cp .env.example .env
```

The `.env` is gitignored. Defaults work out-of-the-box for local dev.

## Deployment

Runs on a VPS as one Docker Compose stack: the API, PostgreSQL, a one-shot
migration service, and [Caddy](https://caddyserver.com/) as a reverse proxy
with automatic HTTPS. `docker-compose.deploy.yml` is the production compose
file; `scripts/setup-vps.sh` provisions a fresh box.

The full runbook — SSH hardening, firewall, DNS, deploy, day-2 operations and
backups — is in [DEPLOY.md](DEPLOY.md).

```bash
# on the VPS, after setup
docker compose -f docker-compose.deploy.yml up -d
```

## Logging

Structured `slog` everywhere: pretty console output in dev, JSON on stdout in production. Every request gets an `X-Request-ID` (client-supplied or generated) that appears on every log line — testers paste it from error screens, we grep for the full trace. Bodies are redacted (passwords, tokens, card numbers, etc. → `[REDACTED]`) and capped at 4KB. Full plan: [logging-plan.md](../chubi-pocket-docs/build/logging-plan.md).

Two env dials — switching phase is an `.env` edit + restart, no code changes:

| Flag | Closed beta (now) | Wider beta | Production | Notes |
|---|---|---|---|---|
| `LOG_LEVEL` | `debug` | `info` | `warn` | Unset = `debug` in development, `info` otherwise |
| `LOG_BODIES` | `true` | `false` | `false` | Logs redacted request/response JSON bodies (4KB cap). Default `false` |

Closed-beta storage is stdout → Docker `json-file` rotation (20m × 5 files, configured in `docker-compose.yml`). Tail with `docker logs -f chubi_pocket_app`.
