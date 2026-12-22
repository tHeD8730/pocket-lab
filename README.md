# PocketLab

A small, mobile-first suite of personal apps behind a single login: a multiplayer game, an expense tracker, and a bill splitter. One Go server serves the pages, the APIs and the real-time WebSockets.

```
https://<your-service>.onrender.com
```

Every page requires an account. Each user's data is private to them. SplitEase groups are shared only with the members of that group.

---

## Apps

### Stick Off (Nim)
A two-player strategy game. Sticks sit in 4 to 11 rows (1, 3, 5, 7…). An optional **inner cut** rule lets players take adjacent sticks from the middle of a row. On each turn a player takes any number of sticks from one row. **Whoever takes the last stick loses.**

- **Local mode**: two players on one device, with custom names and a choice of who goes first (or random).
- **Online mode**: create a room, share the 5-letter code, and play live over WebSockets.
- Swipe across a row to select sticks.
- Play-again flow and a "How to play" screen.
- If your opponent leaves, the host goes back to waiting with the same room code.

### Spendly (expense tracker)
- Add expenses with an amount, date, note and category: **Need, Want, Investment, Subscription, Miscellaneous**.
- **Recurring expenses** (weekly / monthly) are filled in automatically, including months missed while the app was closed.
- **Monthly income/salary** entries.
- **Dashboard** with a spending breakdown donut chart, savings summary and budget alerts.
- **Period filters**: 1 month, 3 months, 6 months, or a custom date range.
- **Budget limits** per category, scaled to the selected period.
- Transaction search and category filter.
- **Split with SplitEase**: after saving an expense (or later, from Transactions) add it to a group or 1-on-1. What others owe shows under "Yet to receive". Settling in either app clears it in both, and money paid back no longer counts as spent.
- **CSV export** for any period.
- Currency picker: ₹, $, €, £.
- Data is stored on the server per account, so it syncs across devices. Changes save automatically after you stop editing, and failed saves are retried.
- Data saved in the browser before accounts existed is imported once on first login.

### SplitEase (Splitwise-style bill splitting)
- **Groups** or **1-on-1** splits, joined with a 6-character code or a shareable invite link (`/split.html?join=CODE`).
- **Real-time sync**: every member sees changes instantly over WebSockets.
- Add people by name before they join. When they join with that name (any name in a 1-on-1), they take over their existing balance.
- Four split types: **equal, exact amounts, percentages, shares**.
- **Simplify debts** toggle, which settles everything in the fewest transactions.
- Record settlements, comment on expenses, and an activity feed.
- **Member view**: tap a member to see their history and balance, and export it to CSV.
- **Dashboard** of all your groups and 1-on-1 splits with your balance in each, synced across devices.
- **Export**: CSV or HTML report, filtered by member and date range.
- Members are tied to accounts, so nobody can impersonate someone else by typing their name.

### Admin panel
- Stats, users, split groups, maintenance mode and an audit log at `/admin.html`.
- **Broadcasts** to all users or selected users.
- **Block / unblock** any account except the primary admin and your own. Blocking logs them out immediately.
- **Sign-ups**: turn new accounts off, or turn off auto-approve so each one waits for an admin.
- **Login duration**: how many days a login lasts (1–365, default 30).
- Any admin can make or remove other admins. The primary admin (`ADMIN_EMAIL`) can't be demoted, reset or impersonated by others.
- Passwords are stored only as hashes, so nobody can view them. Admins can set a new one instead.

---

## Security

- Passwords are hashed with bcrypt and must be 8–72 characters.
- Sessions use an HttpOnly cookie valid for 30 days by default (set in the admin panel), marked `Secure` automatically behind HTTPS.
- Login and registration are rate-limited to 20 attempts per IP per 10 minutes.
- All user text is escaped before rendering, and CSV exports are protected against spreadsheet formula injection.
- WebSocket origin checks are on, and request bodies are size-limited.
- Server input is validated (amounts, split totals, membership, dates).
- Security headers are set: `nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy`, and HSTS on HTTPS.

---

## Deploying on Render

The repo includes a `Dockerfile`, so Render can build it directly.

### 1. Create a free Turso database
Render's free tier wipes the disk on every deploy or restart. To keep users and data, store them in [Turso](https://turso.tech) (free tier, SQLite-compatible):

```bash
curl -sSfL https://get.tur.so/install.sh | bash
turso auth login
turso db create pocketlab
turso db show pocketlab --url        # → TURSO_DB_URL
turso db tokens create pocketlab     # → TURSO_AUTH_TOKEN
```

The tables are created automatically on first start.

### 2. Create the web service
1. In Render, choose **New → Web Service** and connect this repository.
2. Set **Runtime** to **Docker** (Render detects the `Dockerfile`).
3. Set **Health check path** to `/health`.

### 3. Set environment variables

| Variable | Required | Purpose |
|---|---|---|
| `TURSO_DB_URL` | Yes, on Render | e.g. `libsql://pocketlab-<you>.turso.io` |
| `TURSO_AUTH_TOKEN` | Yes, on Render | Token from `turso db tokens create` |
| `APP_URL` | Recommended | Your Render URL, e.g. `https://pocket-lab.onrender.com`. The server pings `/health` every 10 minutes so the free instance doesn't fall asleep. |
| `ADMIN_EMAIL` | No | Primary admin account. Defaults to `admin@pocketlab.com`. Register it, then restart the server to activate it. |
| `PORT` | No | Render sets it automatically. Defaults to `8080`. |
| `DATA_DIR` | No | Local SQLite folder, used only when Turso isn't configured. |
| `FRONTEND_DIR` | No | Location of the HTML files. The Dockerfile already sets it. |

> **Without the Turso variables**, the server falls back to a local SQLite file. It works, but every account, expense and group is lost on each redeploy or restart.

### 4. Deploy
Push to the connected branch. Render builds the image and restarts the service. The server shuts down cleanly on `SIGTERM`, so in-flight requests finish before a redeploy.

Check that it's running:
```bash
curl https://<your-service>.onrender.com/health
# {"status":"ok","time":"..."}
```

---

## Running locally

Requirements: **Go 1.26+**.

```bash
cd server
go run .
```

Open <http://localhost:8080>, create an account, and you're in. With no Turso variables set, data is stored in `data/pocketlab.db`.

To use Turso locally as well:
```bash
TURSO_DB_URL=libsql://... TURSO_AUTH_TOKEN=... go run .
```

Run the tests:
```bash
cd server
go test -race ./...
```

To run the Docker image locally:
```bash
docker build -t pocket-lab .
docker run -p 8080:8080 pocket-lab
```

---

## Project structure

```
pocket-lab/
├── Dockerfile            # Multi-stage build → small Alpine image, runs as non-root
├── frontend/             # Single-file vanilla HTML/CSS/JS apps (no build step)
│   ├── index.html        # Launcher + Stick Off game
│   ├── login.html        # Sign in / create account
│   ├── admin.html        # Admin panel
│   ├── expense.html      # Spendly
│   └── split.html        # SplitEase
└── server/               # Go backend
    ├── main.go           # Routes, static files, graceful shutdown
    ├── auth.go           # Accounts, sessions, rate limiting, DB setup, Spendly API
    ├── split.go          # SplitEase groups, persistence, WebSocket sync
    ├── links.go          # Spendly ↔ SplitEase links, who still owes what
    ├── admin.go          # Admin panel API and broadcasts
    ├── room.go           # Stick Off rooms and matchmaking
    ├── game.go           # Nim game rules
    ├── client.go         # Stick Off WebSocket client
    └── server_test.go    # Integration tests
```

## API reference

| Method | Path | Auth | Description |
|---|---|---|---|
| POST | `/auth/register` | — | `{email, displayName, password}` → creates an account and signs in |
| GET | `/auth/signup` | — | Whether sign-ups are open and auto-approved |
| POST | `/auth/login` | — | `{email, password}` → signs in |
| POST | `/auth/logout` | — | Ends the session |
| GET | `/auth/me` | ✓ | Current user |
| GET / PUT | `/api/spendly/{expenses\|income\|budgets\|currency\|recurring}` | ✓ | Read or replace a Spendly dataset |
| POST | `/split/create` | ✓ | `{groupName, memberName, type}` → `{code, memberId}` |
| GET | `/api/split/groups` | ✓ | Your groups with balances |
| POST | `/api/split/leave` | ✓ | `{code}` hides a group from your dashboard |
| POST | `/api/split/member` | ✓ | `{code, name}` adds someone by name before they join |
| GET | `/api/split/links` | ✓ | Your expenses added from Spendly, with what is still owed |
| POST | `/api/split/expense` | ✓ | `{code, txnId, expense}` adds a Spendly transaction to a group |
| POST | `/api/split/expense/settle` | ✓ | `{code, expenseId}` marks it as fully paid back |
| GET | `/api/broadcasts` | ✓ | Active messages for you |
| WS | `/split/ws` | ✓ | SplitEase real-time channel (`join`, `add_expense`, `delete_expense`, `settle`, `add_comment`) |
| WS | `/ws` | — | Stick Off game channel (`create_room`, `join_room`, `make_move`, `play_again`) |
| GET | `/health` | — | Health check |

## Tech stack

- **Backend**: Go standard library `net/http`, `nhooyr.io/websocket`, `golang.org/x/crypto/bcrypt`
- **Database**: Turso / libSQL in production, pure-Go SQLite (`modernc.org/sqlite`) locally
- **Frontend**: vanilla JavaScript, Syne + Inter fonts, canvas charts, no frameworks and no build step
