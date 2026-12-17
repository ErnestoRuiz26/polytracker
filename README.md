# 🐋 Polytracker

**Real-time whale trade detection for [Polymarket](https://polymarket.com) prediction markets.**

Polytracker is a zero-dependency Go service that polls Polymarket's public APIs, detects trades whose USD value exceeds a configurable percentage of a market's open interest, and outputs enriched JSON alerts with order book depth and top-holder context.

---

## Quick Start

```bash
# Requires Go 1.22+
git clone https://github.com/nesto/polytracker.git
cd polytracker
go build -o polytracker .

# Show help instructions
./polytracker help

# Track all active markets for whale trades (default mode)
./polytracker track

# Track trade history and new trades for a specific wallet
./polytracker track --wallet=0xd81fbc5c53593e4e2923a641ff2bc7e2d9866b75

# Summarize a wallet's realized P&L and win rate across resolved positions
./polytracker wallet-history 0xd81fbc5c53593e4e2923a641ff2bc7e2d9866b75

# Rank several wallets side by side to decide which are worth copying
./polytracker compare 0xWALLET_A 0xWALLET_B 0xWALLET_C

# Join recorded alerts with what happened next (event study + outcome table)
./polytracker backfill

# Local web dashboard: watchlist, alerts, backfill results
./polytracker serve            # http://127.0.0.1:8787
```

When tracking a specific wallet, the tool retrieves and paginates historical trades 10 at a time (sorted latest to oldest). Pressing `[Enter]` transitions to real-time tracking, polling every `poll_interval`. Log files are saved under `logs/` with names following `session_command_flag_DATE_TIME.log`.

### `wallet-history <wallet>`

Prints a one-shot summary of a wallet's **realized P&L** and **win rate by entry-price bucket** across all of its *resolved* positions:

```
══════════════════════════════════════════════════════════════
 Wallet history: 0xd81f...
══════════════════════════════════════════════════════════════
 Positions scanned:     76
 Resolved positions:    4
 Total realized P&L:    $-84.04
 Overall win rate:      0.0% (0/4)
──────────────────────────────────────────────────────────────
 Win rate by entry price (win = position P&L > 0)
──────────────────────────────────────────────────────────────
 Price          N     Win%            P&L
 0.0-0.1        2       0%       $-40.18
 0.3-0.4        1       0%       $-33.30
 0.4-0.5        1       0%       $-10.56
══════════════════════════════════════════════════════════════
```

- **Resolved** = the market reports `closed=true` (CLOB). Markets that are past their listed end date but still accepting orders are *not* counted — Polymarket has not settled them.
- **Realized P&L per position** = `realizedPnl + cashPnl` (profit locked in from earlier sells, plus the settled value of shares held to resolution). The total is the sum across resolved positions.
- **Win** = a resolved position with positive total P&L. Buckets group positions by entry price (`avgPrice`) into deciles, so you can see whether buying cheap longshots or expensive favorites tends to pay off for this wallet.
- All positions are pulled via `/v2/positions` (OPEN, REDEEMABLE, REDEEMABLE_LOST and CLOSED, deduped by `token_id`, so sold/settled/unredeemed-loser positions aren't hidden); resolution is checked with batched Gamma lookups (100 markets per request).
- **ROI** = total realized P&L ÷ estimated total invested (`avgPrice × totalBought` summed over resolved positions).

### `compare <wallet> <wallet> [wallet…]`

Builds the same resolved-position history for each wallet and prints a table ranked by realized P&L, with a copy-worthiness verdict:

```
════════════════════════════════════════════════════════════════════════════════
 Wallet comparison — ranked by realized P&L (resolved positions only)
════════════════════════════════════════════════════════════════════════════════
 Wallet                Resolved   Win%            P&L      ROI  Verdict
────────────────────────────────────────────────────────────────────────────────
 0xa1b2c3d4e5f6a7           142    61%     $+12480.55   +23.4%  WATCH
 0x0152d72b39ad3a             5     0%         $-6.00  -100.0%  LOW SAMPLE
 0x3a3319a27c1cac            34     0%        $-75.39  -100.0%  AVOID
════════════════════════════════════════════════════════════════════════════════
```

Verdicts: **WATCH** = profitable with ≥55% win rate over ≥20 resolved bets — worth tracking live (`track --wallet=…`). **OK** = profitable but weaker win rate. **SKIP / AVOID** = unprofitable. **LOW SAMPLE** = fewer than 20 resolved bets, not enough evidence either way.

### Auto-scout (on by default in `track` mode)

The tracker scouts whales for you. Every wallet that trips a whale alert is screened against its overall track record (already fetched during enrichment, so screening is free); wallets that look profitable get the full resolved-history evaluation in the background, and those earning a **WATCH** verdict are persisted to **`watchlist.json`**:

```json
{
  "whales": {
    "0xa1b2…": {
      "wallet": "0xa1b2…",
      "verdict": "WATCH",
      "realizedPnl": 12480.55,
      "winRate": 0.61,
      "roi": 0.234,
      "resolvedPositions": 142,
      "triggeredBy": "Will X happen by Y?",
      "addedAt": "2026-07-03T18:00:00Z",
      "updatedAt": "2026-07-03T18:00:00Z"
    }
  },
  "sharps": {
    "0xc3d4…": {
      "wallet": "0xc3d4…",
      "status": "sharp",
      "score": 3,
      "metrics": { "entries": 64, "edge": 0.081, "pValue": 0.0004, "roi": 0.19, "maxDrawdown": 0.14, "…": "…" },
      "signals": ["positive_clv", "niche", "contested_prices"],
      "triggeredBy": "Will X happen by Y?",
      "addedAt": "2026-07-03T18:00:00Z",
      "checkedAt": "2026-07-03T18:00:00Z"
    }
  }
}
```

The file has two sections: **`whales`** (the WATCH verdicts above) and **`sharps`** (wallets that pass the [sharp filter](#sharp-wallet-filter)). A wallet can be in both. The pre-sharps layout (top-level `"wallets"`) is refused with an error instead of being overwritten: rename that key to `"whales"` or delete the file.

- `watchlist.json` is created automatically on first run (and is gitignored — it's your local research).
- New additions are announced on stdout: `[scout] added 0xa1b2… to watchlist.json — $+12480.55 P&L, 61% win rate, 142 resolved bets (…)`. With Discord notifications configured, each new addition is also pushed as a gold embed with the wallet's stats and a ready-to-copy `track --wallet=…` command.
- Wallets already on the list get their stats refreshed (at most once per 24h); a wallet whose verdict degrades stays listed with the new verdict so you can see it fading rather than have it vanish.
- Evaluations run serially in the background and never delay alerts. Disable with `"auto_scout": false` or `PT_AUTO_SCOUT=false`.

Workflow: leave `./polytracker track` running → review `watchlist.json` → deep-dive candidates with `compare` / `wallet-history` → follow the best live with `track --wallet=…`.

### Sharp wallet filter

Whales are found by trade size; **sharps** are found by evidence of skill. Every wallet that trips an alert, is profitable, and has at least `sharp.min_positions` positions is run through the filter in the background (same serial queue as the whale evaluation, so it never delays alerts). A wallet is saved to the `sharps` section **only if all of A pass and no B rule trips**. If any API call fails or a rule's data is unavailable, the wallet is **not** saved (it is retried later). Hitting a history cap is different: the wallet is judged on what could be fetched and the entry is marked `"truncated": true`. Positions are requested newest-activity-first (the API's default order is best realized P&L first, which would keep only a wallet's winners) with a separate 2,500-row cap per status pass, so a capped history is the wallet's most recent trades, losers included.

**A. Required — all must pass** (every threshold is in `settings.json` under `sharp`):

| Rule | Default |
|---|---|
| Resolved entries | ≥ 30 |
| Edge = mean(outcome − entry price) | > 0 |
| One-sided z-test p-value | < 0.01 |
| ROI | > 5% |
| Max drawdown | ≤ 25% |
| Profit, last 90 days | > 0 |
| Profit, all time (open losers included) | > 0 |
| Category record | ≥ 20 markets and ≥ $500 at risk in **one** category |

**B. Disqualifiers — any one rejects:** market maker (> 10 fills per market, or ≥ 50% resting fills and either both sides filled in ≥ `mm_both_sides_markets` markets or ≥ 100 fills/day), bot (> 200 fills/day, or ≥ 50% of fills in 5/15-minute crypto markets), hedger (both outcomes bought in ≥ 50% of markets), sniper (> 50% of entries within 60 min of close), concentration (one trade or one market ≥ 50% of profit), inactive (no trade for 14 days), rebate farmer (rebates > 0 and ≥ trading profit).

Entries priced ≥ $0.90 do not count toward the record (they are excluded, not disqualifying). Only entries in markets that have **resolved** count; resolution and the per-token outcome come from Gamma `outcomePrices`, not from a position's status.

**C. Supporting signals** (score 0–5, recorded as `score` / `signals`, never block a save): positive closing-line value (sampled from `/v2/prices-history`), limit orders, a niche, contested entry prices, profitable in most weeks.

**Interpretations** where the spec was silent (all configurable): the entry is one position per outcome token at its `avg_price`; ROI = Σ total P&L / Σ (avg price × shares); drawdown = peak-to-trough cumulative P&L ÷ (peak P&L + peak capital deployed at once); 90-day profit attributes each position's lifetime P&L to the day of its last activity; "resting fill share" = 1 − taker rows / all rows over the same window; fills/day divides by days with at least one trade. The z-test treats entries as independent, but entries in one event are correlated, so p is optimistic.

**Re-checks:** saved sharps are re-evaluated on startup and every `sharp.recheck_interval` (24h). A wallet that stops qualifying is **never deleted**: it stays with `"status": "failing"` and `failedRules` explaining why, is printed (`[sharp] … no longer qualifies`), and is pushed to Discord. Delete it yourself if you agree. An API error during a re-check changes nothing.

### Copy rules (section D)

Applied to alerts, not to saving. Each alert gets a `copy` block (printed, logged, and added to the Discord embed) with a verdict — **COPY** (all checks pass), **SKIP** (any fails), **UNKNOWN** (none fail but some can't be checked, e.g. the wallet was never sharp-evaluated; unknown is never shown as pass):

| Check | Rule |
|---|---|
| `sharp_wallet` | wallet is in `sharps` and not failing (this screens out hedgers, bots, makers and lucky streaks) |
| `niche_specialist` | the wallet's niche signal is on (copy specialists, not volume leaders) |
| `category_win_rate` | ≥ 60% win rate over ≥ 100 entries in one category |
| `market_liquidity` | market liquidity ≥ $50k (Gamma `liquidityNum`) |
| `not_hedging` | the wallet does not also hold the opposite outcome (early arb / hedge) |
| `signal_age` | the trade is ≤ 45 s old |

The alert also prints a suggested size — `copy.bankroll_usd × copy.copy_fraction`, a fixed share of **your** bankroll, never the whale's size — plus two manual reminders: hold to resolution by default (exit on your own signal), and ask what the wallet's information source is.

By default alerts are only annotated. Set `copy.gate: true` (or `PT_COPY_GATE=true`) to drop alerts whose verdict is not COPY.

**Known conflict — poll interval vs. the 45-second rule:** `poll_interval` is 60s by default and a poll sees trades up to a minute old, so many alerts will already fail `signal_age` (and the first cycle after startup replays older trades). The spec's suggested fix — a faster poll for saved sharps only — is **not built**; lower `poll_interval` or ask for it.

### `backfill`

Every alert is appended to `data/alerts.jsonl` (`alert_archive_file`), a durable record, because session logs are pruned daily. `backfill` joins each archived alert (plus any still in `logs/`) with:

- the alerted outcome's price **1m, 5m, 1h and 24h** after the trade, and the drift signed in the whale's direction (+ = the market moved the whale's way);
- once the market settles: settlement, whether the whale was right, **excess return** per share (`settlement − entry`, signed), and the same return if copied at the 1-minute price.

It writes `data/backfill.json` plus a flat `data/backfill.csv` (pandas/spreadsheet-ready) and prints the event study and resolved accuracy by signal-score band. It is incremental: settled rows with every horizon fetched are never refetched, so rerun it freely. Feature columns are the alert's own at-alert-time snapshot, so the table has no lookahead. See `docs/math-models-research.md` for what to build on it.

### `serve`

A local dashboard (stdlib `net/http`, one embedded page) with four tabs: **Overview** (KPIs, event study, accuracy by score and category), **Watchlist** (sharps and whales, with a copy button for `track --wallet=…`), **Alerts** (filterable) and **Backfill** (row-level outcomes). It reads the files live, so leave it running next to `track`.

```bash
./polytracker serve --addr=127.0.0.1:8787 --refresh=30m
```

- `--refresh` reruns the backfill in the background (0 = never); the **Run backfill** button triggers one on demand.
- It binds to loopback by default, so only the machine running it can open it.
- **Running on another box (e.g. a Jetson or Raspberry Pi) and viewing from your laptop:** either
  - bind to all interfaces: `./polytracker serve --addr=0.0.0.0:8787`, then open one of the `from another machine: http://<ip>:8787` URLs it prints (or `http://<hostname>.local:8787`); or
  - keep the default bind and tunnel over SSH from the laptop: `ssh -N -L 8787:127.0.0.1:8787 user@jetson.local`, then open `http://127.0.0.1:8787` (encrypted, nothing exposed on the network).
- Requests are rejected unless their `Host` is loopback, this machine's IP/hostname (when bound to `0.0.0.0`), or a name passed with `--allow-host=name1,name2` (e.g. a Tailscale name). This blocks DNS rebinding. A rejected request says which `--allow-host` to add.
- It has **no authentication**: bind to `0.0.0.0` only on a network you trust, and open the port in the firewall if one is on (`sudo ufw allow 8787/tcp`).

---

## Discord Notifications

Get every whale alert pushed to a Discord channel:

1. In Discord: channel → ⚙ Edit Channel → Integrations → Webhooks → **New Webhook** → Copy Webhook URL.
2. Paste it into `settings.json` (`"discord_webhook_url": "https://discord.com/api/webhooks/…"`), or export `PT_DISCORD_WEBHOOK` — handy for a systemd unit on a headless box.

Alerts arrive as rich embeds (green = BUY, red = SELL) mirroring the stdout summary: trade size, outcome, entry price + midpoint drift, signal score, whale track record, and a link to the market.

**Keeping the URL out of GitHub:** `settings.json` matches the `settings.*` pattern in `.gitignore` and is untracked, so the webhook lives only on your machine — no separate secrets file needed. The tool never logs or prints the URL (startup shows only `discord_notifications: on (webhook configured)`), and webhook errors omit it too. The URL is the entire credential — anyone holding it can post to your channel — so if it ever leaks, delete/regenerate the webhook in the channel's Integrations settings.

Delivery is asynchronous: alerts queue and post one at a time, 2s apart (well under Discord's webhook rate limit), with `Retry-After`-aware retries on 429. A slow or down webhook never delays market polling; if the queue overflows, the notification is dropped but the alert still reaches stdout and the session log.

---

## Configuration

All settings live in **`settings.json`** alongside the binary. Edit this file to tune the detector:

```json
{
  "alert_threshold": 0.05,
  "poll_interval": "60s",
  "market_refresh_interval": "5m",
  "max_concurrency": 10,
  "min_open_interest": 10000,
  "max_open_interest": 0,
  "max_markets_per_cycle": 500,
  "min_trade_usd": 1000,
  "max_signal_price": 0.60,
  "min_time_to_resolution": "0s",
  "score_weights": { "size": 0.40, "room": 0.25, "time": 0.15, "action": 0.20 },
  "score_ref_ratio": 0.25,
  "score_ref_days": 30,
  "min_score": 0,
  "gamma_base_url": "https://gamma-api.polymarket.com",
  "data_base_url": "https://data-api.polymarket.com",
  "clob_base_url": "https://clob.polymarket.com",
  "rate_limit_rps": 10,
  "log_level": "warn"
}
```

### Settings Reference

| Field | Default | Description |
|-------|---------|-------------|
| `alert_threshold` | `0.05` | Trade/OI ratio to trigger alert (0.05 = 5%) |
| `poll_interval` | `"60s"` | How often to check each market for new trades |
| `market_refresh_interval` | `"5m"` | How often to rebuild the active market list |
| `max_concurrency` | `10` | Max parallel in-flight API calls |
| `min_open_interest` | `10000` | Minimum open interest (USD) — markets below this are ignored |
| `max_open_interest` | `0` | Maximum open interest (USD) — `0` means no upper limit |
| `max_markets_per_cycle` | `500` | Cap on total markets to monitor |
| `min_trade_usd` | `1000` | Signal filter: drop flagged trades below this absolute USD value — an insider bet is a sizeable one. `0` disables. |
| `max_signal_price` | `0.60` | Signal filter: drop flagged trades executed above this price (0–1). Bets above ~0.60 are on likely outcomes with little profit potential — not the insider pattern. `0` disables. |
| `min_time_to_resolution` | `"0s"` | Signal filter: drop flagged trades in markets resolving sooner than this. `"0s"` disables. |
| `score_weights` | `{size:0.40, room:0.25, time:0.15, action:0.20}` | Relative weight of each sub-signal in the composite `signalScore`. Auto-normalized — need not sum to 1. |
| `score_ref_ratio` | `0.25` | Trade/OI ratio at which the size sub-score saturates to 1.0 (25% of OI = max). |
| `score_ref_days` | `30` | Imminence horizon: the time sub-score is 1.0 at 0 days to resolution and falls to 0 at this many days out. |
| `min_score` | `0` | Signal filter: drop flagged trades whose composite `signalScore` (0–100) is below this. `0` disables (alerts still annotated). |
| `auto_scout` | `true` | Background-evaluate whale wallets seen in `track` mode and persist WATCH verdicts to the watchlist. |
| `watchlist_file` | `"watchlist.json"` | Where auto-scout saves wallets (`whales` and `sharps` sections). Created automatically if missing. |
| `alert_archive_file` | `"data/alerts.jsonl"` | Append-only JSONL copy of every alert (session logs are pruned daily). Empty disables it. |
| `backfill_file` | `"data/backfill.json"` | Output of `backfill` (a `.csv` twin is written beside it); read by `serve`. |
| `sharp` | see below | Sharp-filter thresholds. Any key may be overridden individually; the rest keep their defaults. |
| `sharp.enabled` | `true` | Run the sharp filter inside auto-scout. `PT_SHARP_ENABLED` overrides. |
| `sharp.min_positions` | `30` | Prefilter: skip the full evaluation for wallets with fewer positions (or non-positive blended P&L). |
| `sharp.min_resolved` / `min_edge` / `max_p_value` / `min_roi` / `max_drawdown` | `30` / `0` / `0.01` / `0.05` / `0.25` | Section A thresholds. |
| `sharp.category_min_markets` / `category_min_at_risk` | `20` / `500` | One category needs this many markets and this many dollars at risk. |
| `sharp.max_entry_price` | `0.90` | Entries at or above this price do not count toward the record. |
| `sharp.mm_trades_per_bet` / `mm_resting_share` / `mm_both_sides_markets` / `mm_fills_per_day` | `10` / `0.5` / `1` / `100` | Market-maker rule. `mm_both_sides_markets` is the spec's missing "both sides" threshold. |
| `sharp.bot_fills_per_day` / `bot_short_crypto_share` | `200` / `0.5` | Bot rule. |
| `sharp.hedger_share` / `sniper_share` / `sniper_window_minutes` / `concentration_share` / `inactive_days` | `0.5` / `0.5` / `60` / `0.5` / `14` | Other disqualifiers. |
| `sharp.trade_lookback_days` / `max_trade_rows` / `profit_window_days` / `recheck_interval` | `30` / `3000` / `90` / `"24h"` | Data windows, per-variant fill row cap, recent-profit window, re-check cadence. |
| `sharp.clv_sample_size`, `limit_order_share`, `niche_share`, `contested_*`, `weekly_win_share`, `min_weeks` | see `sharp_config.go` | Section C signals. |
| `copy.gate` | `false` | Drop alerts whose copy verdict is not COPY. Off = annotate only. `PT_COPY_GATE` overrides. |
| `copy.bankroll_usd` / `copy_fraction` | `0` / `0.02` | Your bankroll and the fixed share to copy with. `PT_BANKROLL_USD` overrides. |
| `copy.min_win_rate` / `min_trades` / `min_liquidity` / `max_signal_age` | `0.60` / `100` / `50000` / `"45s"` | Section D thresholds. |
| `discord_webhook_url` | `""` | Discord webhook to push each whale alert to as a rich embed. Empty disables. **Secret** — safe in `settings.json` (gitignored), never logged or printed. |
| `gamma_base_url` | `"https://gamma-api.polymarket.com"` | Gamma API base URL |
| `data_base_url` | `"https://data-api.polymarket.com"` | Data API base URL |
| `clob_base_url` | `"https://clob.polymarket.com"` | CLOB API base URL |
| `rate_limit_rps` | `10` | Global cap on API requests per second. Polymarket's Data API rate-limits bursts, so `10` is the tested-stable default. Raising it speeds the startup OI sweep (one `/oi` call per market) but risks `429`s under the poll fan-out; `429`s are retried honoring the server's `Retry-After`. |
| `log_level` | `"warn"` | Operational-log verbosity on **stderr**: `debug`, `info`, `warn`, `error`. Default `warn` keeps the terminal quiet so the readable whale summaries on **stdout** stand out. Set `info` to watch the polling lifecycle. |

Duration fields accept Go duration strings: `"30s"`, `"2m"`, `"1h30m"`, etc.

### Environment Variable Overrides

For containerized deployments, every setting can be overridden via environment variables. Env vars take precedence over `settings.json`:

| Env Variable | Overrides |
|--------------|-----------|
| `PT_ALERT_THRESHOLD` | `alert_threshold` |
| `PT_POLL_INTERVAL` | `poll_interval` |
| `PT_MARKET_REFRESH` | `market_refresh_interval` |
| `PT_MAX_CONCURRENCY` | `max_concurrency` |
| `PT_MIN_OI` | `min_open_interest` |
| `PT_MAX_OI` | `max_open_interest` |
| `PT_MAX_MARKETS` | `max_markets_per_cycle` |
| `PT_MIN_TRADE_USD` | `min_trade_usd` |
| `PT_MAX_SIGNAL_PRICE` | `max_signal_price` |
| `PT_MIN_TIME_TO_RESOLUTION` | `min_time_to_resolution` |
| `PT_SCORE_WEIGHT_SIZE` | `score_weights.size` |
| `PT_SCORE_WEIGHT_ROOM` | `score_weights.room` |
| `PT_SCORE_WEIGHT_TIME` | `score_weights.time` |
| `PT_SCORE_WEIGHT_ACTION` | `score_weights.action` |
| `PT_SCORE_REF_RATIO` | `score_ref_ratio` |
| `PT_SCORE_REF_DAYS` | `score_ref_days` |
| `PT_MIN_SCORE` | `min_score` |
| `PT_AUTO_SCOUT` | `auto_scout` |
| `PT_WATCHLIST_FILE` | `watchlist_file` |
| `PT_ALERT_ARCHIVE` | `alert_archive_file` |
| `PT_BACKFILL_FILE` | `backfill_file` |
| `PT_SHARP_ENABLED` | `sharp.enabled` |
| `PT_BANKROLL_USD` | `copy.bankroll_usd` |
| `PT_COPY_GATE` | `copy.gate` |
| `PT_DISCORD_WEBHOOK` | `discord_webhook_url` |
| `PT_GAMMA_URL` | `gamma_base_url` |
| `PT_DATA_URL` | `data_base_url` |
| `PT_CLOB_URL` | `clob_base_url` |
| `PT_RATE_LIMIT_RPS` | `rate_limit_rps` |
| `PT_LOG_LEVEL` | `log_level` |
| `PT_SETTINGS_FILE` | Path to settings file (default: `settings.json`) |

### Example Configurations

```bash
# Use settings.json with all defaults
./polytracker

# Override the settings file path
PT_SETTINGS_FILE=/etc/polytracker/prod.json ./polytracker

# Quick override without editing the file
PT_ALERT_THRESHOLD=0.03 PT_MIN_OI=5000 ./polytracker
```

---

## How It Works

```
Every 5m: refresh active market list and capture each market's open interest (Data API)

Every 60s per market (reusing the OI from the last refresh):
  ┌─ Fetch recent trades (Data API)
  ├─ For each new trade: is trade_USD / OI ≥ threshold?
  │   └─ YES → Apply optional signal-quality filters (min_trade_usd,
  │           max_signal_price, min_time_to_resolution) → Enrich with:
  │       ├─ Current midpoint price (CLOB API)
  │       ├─ Order book depth — top 5 bid/ask levels (CLOB API)
  │       ├─ Top holder check — is this wallet already a major holder? (Data API)
  │       └─ Open/close classification — open, add, reduce, or close? (Data API /v2/positions)
  │       → Compute composite signalScore (size/room/time/action); drop if below min_score
  └─ Write structured JSON alert to the session log file + readable summary to stdout
```

**Key behaviors:**

- **Markets are refreshed every 5 minutes** — filtered by an OI floor and optional ceiling to skip illiquid or mega-markets
- **Trade deduplication** — timestamps are tracked per-market so the same trade is never flagged twice
- **Signal-quality filters & scoring** — flagged trades are annotated with `priceRoom`, `timeToResolutionDays`, `positionAction`, and a composite `signalScore`; hard filters (`min_trade_usd`, `max_signal_price`, `min_time_to_resolution`, `min_score`) drop weak signals. Defaults target the insider pattern: trades ≥ $1000 at price ≤ 0.60 — large bets on unlikely outcomes with real profit potential.
- **Graceful degradation** — if enrichment calls fail (midpoint, book, holders, positions), the alert still fires with partial context
- **Clean shutdown** — `Ctrl+C` / `SIGTERM` drains in-flight checks without noisy errors

---

## Alert Format

Each whale trade is recorded two ways: a single-line structured JSON object (one per trade) is written to the **session log file** under `logs/`, and a plain-English summary is printed to **stdout**. Operational logs go to **stderr**. The JSON below is the shape written to the log file.

```json
{
  "alert": "WHALE_TRADE_DETECTED",
  "timestamp": "2026-06-09T21:50:00Z",
  "market": {
    "question": "Will X happen by Y?",
    "conditionId": "0xabc...",
    "slug": "will-x-happen"
  },
  "trade": {
    "size": 50000,
    "price": 0.65,
    "usdValue": 32500.00,
    "side": "BUY",
    "outcome": "Yes",
    "wallet": "0x1234...",
    "txHash": "0xdef..."
  },
  "context": {
    "openInterest": 500000.00,
    "tradeToOiRatio": 0.065,
    "thresholdPct": 5.0,
    "currentMidpoint": 0.66,
    "priceRoom": 0.35,
    "timeToResolutionDays": 124.5,
    "orderBookDepth": {
      "bestBid": "0.65",
      "bestAsk": "0.67",
      "bidDepth5Levels": 12500.00,
      "askDepth5Levels": 8300.00
    },
    "walletIsTopHolder": true,
    "walletHolderRank": 3,
    "walletHolderAmount": 120000,
    "positionAction": "OPEN",
    "walletAvgPrice": 0.63,
    "walletRealizedPnl": 0,
    "walletPositionSize": 50000,
    "walletStats": {
      "totalPnl": 48210.33,
      "winRate": 0.61,
      "decidedPositions": 142,
      "totalPositions": 180
    },
    "signalScore": 73.5,
    "scoreBreakdown": {
      "size": 0.80,
      "room": 0.35,
      "time": 0.50,
      "action": 1.00
    }
  }
}
```

**Signal-quality annotations** (always present, used by the optional filters and the composite scorer):

- `priceRoom` — distance from the trade's entry price to certain resolution (`1 - price`). A 0.92 entry has `0.08` of room; lower = weaker signal.
- `timeToResolutionDays` — days until the market's resolution date (from Gamma `endDate`). Omitted when the date is unknown. Negative means already past resolution.
- `positionAction` — whether the trade `OPEN`ed, `INCREASE`d, `REDUCE`d, or `CLOSE`d the wallet's holding of that token (`UNKNOWN` if the positions lookup failed). Derived by comparing the trade against the wallet's current `/v2/positions` snapshot. `walletAvgPrice` / `walletRealizedPnl` / `walletPositionSize` give the wallet's standing in that token. **Note:** the snapshot is read at alert time, not trade time, so classification can be off for wallets trading the same token several times within one poll interval.
- `walletStats` — the trading wallet's overall track record: total P&L (realized + unrealized) and win rate across all its Polymarket positions (positions with ~zero P&L are excluded from the win-rate sample). Fetched best-effort per wallet and cached for 1 hour, so repeat alerts from the same whale are free. Omitted when the lookup fails. This is the fastest way to judge whether a whale is worth copying: a big bet from a 60%-win-rate, +$50k wallet means far more than the same bet from a chronic loser. The stdout summary shows it as `Whale track record`, alongside `Current midpoint` (with drift since the whale's entry) so you can see whether the price has already run away from the whale's entry before you copy.
- `signalScore` — composite 0–100 strength, a weighted blend of four normalized sub-signals (`scoreBreakdown`, each 0–1): **size** (`tradeToOiRatio`, saturating at `score_ref_ratio`), **room** (`priceRoom`), **time** (imminence: 1.0 when resolving now, 0 at `score_ref_days` or beyond — insider bets cluster near imminent events; unknown date → neutral 0.5, past resolution → 0), and **action** (`positionAction`: open 1.0 → close 0.1, unknown 0.5). Weights come from `score_weights` (auto-normalized). Tune the weights/refs to match what you consider a strong signal; set `min_score` to drop everything below a cutoff.

---

## Architecture

```
polytracker/
├── main.go          Orchestrator: polling loop, market refresh, graceful shutdown
├── config.go        Settings file loader with env var overrides
├── types.go         Data structures for API responses and alert payloads
├── api.go           HTTP client for Gamma, Data, and CLOB APIs (retry + backoff)
├── detector.go      Threshold detection, trade dedup, signal filters, scoring, enrichment
├── history.go       wallet-history + compare commands: realized P&L, win rate, ROI
├── scout.go         Auto-scout: background whale + sharp evaluation, watchlist.json (whales/sharps) persistence
├── sharp.go         Sharp filter rules A/B/C (pure, stdlib only)
├── sharp_config.go  Every sharp-filter and copy-rule threshold, with the spec's defaults
├── sharp_fetch.go   Gathers a wallet's v2 positions/fills/rebates/Gamma data for the filter
├── gamma.go         Batched Gamma lookups: resolution, outcome prices, close time, tags
├── copyrules.go     Section D copy rules applied to alerts
├── alerter.go       Structured JSON alert output via slog + durable alert archive
├── backfill.go      backfill command: post-alert prices, resolutions, event-study summary
├── serve.go         serve command: local dashboard + JSON API over the data files
├── web/index.html   Dashboard page (embedded into the binary)
├── docs/            Research notes (mathematical models)
├── ui.go            Terminal spinner for slow startup phases
├── settings.json    Configuration file (edit this)
└── go.mod           Module definition (stdlib only, no external deps)
```

### Polymarket APIs Used

| API | Base URL | Endpoints | Auth |
|-----|----------|-----------|------|
| **Gamma** (market discovery, resolution, tags) | `gamma-api.polymarket.com` | `GET /markets` | None |
| **Data v2** (trades & analytics) | `data-api.polymarket.com` | `GET /v2/trades`, `/v2/oi`, `/v2/holders`, `/v2/positions`, `/v2/activity`, `/v2/prices-history` | None |
| **CLOB** (pricing & order book) | `clob.polymarket.com` | `GET /midpoint`, `GET /book` | None |

All endpoints are public and require no authentication.

**Data API v1 is retired** (it answers `410`); everything uses `/v2`: responses are wrapped as `{data, pagination}`, fields are snake_case, paging is cursor-only (`offset` and `market` return 400; use `cursor` and `condition`), and `/v2/trades` defaults to `taker_only=true`.

### Rate Limiting

The service is designed to be API-friendly:

- **Concurrency is bounded** by a semaphore pool (`max_concurrency`, default 10)
- **Expensive calls** (midpoint, order book, holders, positions) only fire on flagged trades, not every market
- **Failed requests** retry with exponential backoff (500ms → 1s → 2s, max 3 attempts)
- **429/5xx responses** are retried automatically; on a `429` the server's `Retry-After` hint (capped at 10s) overrides the backoff. 4xx errors fail immediately

---

## Requirements

- **Go 1.22+** (uses `log/slog` and `min` builtin)
- **Network access** to `*.polymarket.com` — no authentication needed
- No external Go dependencies — stdlib only

---

## License

MIT
