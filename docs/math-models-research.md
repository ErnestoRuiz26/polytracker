# Mathematical Models for Polytracker — Research Notes

_Last updated: 2026-12-16_

Goal: find models that turn polytracker's data (whale trades, wallet histories,
order books, midpoints, resolution outcomes) into **positive-expected-value
positions**, sized sensibly, with evidence they work before money goes in.

Everything below reduces to one equation. For a binary share bought at price
`p` that pays $1 if it resolves YES:

```
EV per share = q − p − fee(p)            q = true probability
fee(p)       = feeRate × p × (1 − p)     (Polymarket taker fee, per share)
```

Makers pay no fee. Fee rates vary by category (roughly 0.01–0.07; geopolitics
fee-free) and changed again on 2026-11-20, so read them live from the fee
parameters rather than hard-coding them. Since `p(1−p)` peaks at 0.50, fees hurt
most on coin-flip markets and least on longshots and favorites.

**Making money = estimating `q` better than the market's `p`, by more than fees +
slippage, then sizing correctly.** Each model below is either a better `q`
estimator, a sizing rule, a cost model, or a way to validate the other three.

---

## Tier 1 — Fits the data we already collect

### 1. Wallet skill: replace win rate with calibrated excess return

**Problem with today's `walletVerdict`:** win rate ignores entry price. A wallet
that buys 0.90 favorites wins 90% of the time and can still lose money; a wallet
buying 0.10 longshots that wins 20% has a large edge. Thresholds like "≥55% win
rate, ≥20 positions" also say nothing about luck.

**Model.** For each resolved position *i* with entry price `pᵢ`, outcome
`yᵢ ∈ {0,1}`, and size `sᵢ`:

```
edgeᵢ   = yᵢ − pᵢ                       per-share excess return
EDGE    = Σ sᵢ·edgeᵢ / Σ sᵢ             size-weighted skill
SE      = sqrt( Σ sᵢ²·pᵢ(1−pᵢ) ) / Σ sᵢ  std. error under "no skill" (yᵢ ~ Bernoulli(pᵢ))
z       = EDGE / SE
```

Under the null hypothesis that the wallet has no skill, `E[edge] = 0` whatever
prices it buys at, so `z` is a proper skill test. Use `z > 2` (and higher, see
§8) instead of win rate.

**Shrinkage.** Wallets with few positions get extreme estimates. Use empirical
Bayes: fit a prior on EDGE across all scouted wallets (normal, mean μ₀,
variance τ²), then

```
EDGE_shrunk = (τ²·EDGE + SE²·μ₀) / (τ² + SE²)
```

This ranks wallets by *credible* skill, so one lucky longshot can't put a wallet
on the watchlist.

**Extras:**
- **Brier skill vs market:** `BS_wallet − BS_market` on the same positions,
  where the wallet's implied forecast is 1 if it bought YES and 0 if it bought
  NO. Same idea, different scale.
- **Segment skill by category** (politics vs sports vs crypto). Edge is usually
  domain-specific.
- **Recency weighting** with an exponential decay (half-life of about 90 days),
  because skill drifts.

**Where:** `history.go` (`aggregateHistory`, `walletVerdict`), `scout.go`
prefilter, and `sharp.go`.

### 2. Alert → probability: learn the score instead of hand-weighting it

`computeScore` blends size/room/time/action with fixed weights. That is a
reasonable prior, but its output is not a probability, so it can't feed EV or
Kelly.

**Model:** logistic regression (or gradient-boosted trees once there is enough
data). The label is whether the market resolved in the whale's direction, and
the target is `y − p_entry`.

Features we already compute:
- trade/OI ratio, price room, days to resolution, open vs close
- wallet EDGE_shrunk and z (§1), wallet top-holder rank
- book depth and spread at alert time
- market category and OI bucket
- **cluster features:** number of distinct sharp wallets on the same side in the
  last N hours (see §4)

Then **calibrate** with isotonic regression or Platt scaling so the output is a
real `q̂`. Judge it by log-loss and Brier score against the market price
baseline. If the model can't beat `p` on held-out data, there is no edge.

**Data:** the session logs already hold structured JSON for every alert. Add a
backfill job that joins each alert with its resolution outcome and with prices
at +5m, +1h, +24h, and resolution. That table is the training set for this
section and the next.

### 3. Event study: is copying profitable *after* the alert?

The key question for copy-trading: after we see the whale, how much of the move
is left?

```
CAR(h) = mid(t_alert + h) − mid(t_alert)        signed in whale's direction
```

Average CAR over alerts for h ∈ {1m, 5m, 1h, 24h, resolution}, split by score
bucket and wallet tier. Report means with bootstrap confidence intervals.

- CAR near +0.02 at 1m and flat after → the move happens instantly; copying
  only pays with sub-minute latency.
- CAR keeps climbing to resolution → slow diffusion of information; copy-and-hold
  works.
- CAR negative → the whales are noise, or we're giving liquidity back to them.

The alerter already shows midpoint drift. This turns it into a statistic.

### 4. Bayesian aggregation of whale signals

Treat each sharp-wallet trade as evidence and update the market price in
log-odds:

```
logit(q̂) = logit(p_market) + Σⱼ wⱼ · log LRⱼ
LRⱼ      = P(wallet j trades this side | YES) / P(… | NO)
```

`LRⱼ` comes from wallet *j*'s history. A wallet with EDGE `e` buying at `p` can be
read as believing `q ≈ p + e`, so `log LR ≈ logit(p+e) − logit(p)`. The weight
`wⱼ < 1` discounts correlated signals: wallets often copy each other, and
counting five copies of one signal as five is the classic naive-Bayes failure.
Fit `w` on the dataset from §2.

This gives an explicit `q̂` per market that updates live, which is exactly the
input sizing needs.

---

## Tier 1 — Sizing and costs (needed for any strategy)

### 5. Kelly criterion for binary contracts

Buying YES at `p` with belief `q` (ignoring fees):

```
f* = (q − p) / (1 − p)          fraction of bankroll
```

With fees, replace `p` with the effective cost `p + fee(p)`. For NO, use
`(1−q)` and `(1−p)`.

- **Use fractional Kelly (¼ to ½).** `q̂` is estimated with error, and full Kelly
  on an overestimated edge is ruinous. Half Kelly gives about 75% of the growth
  at much lower variance.
- **Shrink `q̂` toward `p`** by the model's out-of-sample reliability before
  plugging it in.
- **Correlated positions:** several markets on one election aren't independent.
  Use multi-asset Kelly (maximize `E[log W]` numerically over joint outcome
  scenarios) or at least cap exposure per event cluster.
- **Hard caps:** max % per market, max % per event, max open positions.

### 6. Execution and slippage model

Our order book snapshots are already enough to walk the book:

```
VWAP(size) = Σ price_level × qty_filled / size
impact     = VWAP(size) − best_ask
```

Trade only if `q̂ − VWAP − fee > margin`. Solve for the size where marginal edge
hits zero. That is usually smaller than Kelly in thin markets. Limit orders
(maker: no fee, possible rebate) beat market orders when the event study (§3)
shows the move isn't instant.

---

## Tier 2 — Separate strategies, more build effort

### 7. Arbitrage (closest thing to riskless; also the most competitive)

- **Market rebalancing (intra-market):** in a market with outcomes 1..n, if
  `Σ best_askᵢ < 1 − fees`, buy all outcomes for a guaranteed profit. If
  `Σ best_bidᵢ > 1`, mint a full set for $1 (split) and sell each outcome. Binary
  case: `ask_YES + ask_NO < 1`.
- **Combinatorial (cross-market):** logical relations impose constraints.
  - "A implies B" (e.g. "wins state X by 5+" ⇒ "wins state X") requires
    `P(A) ≤ P(B)`.
  - Mutually exclusive and exhaustive sets must sum to 1.
  - The general case projects prices onto the *marginal polytope* with an LP or
    the Frank-Wolfe / Bregman projection method. The distance to that set is the
    arbitrage available.
- **Evidence:** Saguillo et al. (AFT 2025) estimate about **$40M** in realized
  arbitrage profit on Polymarket from Apr 2024 to Apr 2025, across both types.
  They used LLMs plus embeddings to find related markets.
- **Reality:** simple rebalancing gaps close in seconds against bots. The edge is
  in the combinatorial relations that are hard to detect, where an LLM
  dependency extractor plus an LP checker is a real moat. Leg risk (one leg
  fills, the other doesn't) is the main risk.

### 8. Calibration / favorite-longshot bias

Build calibration curves from resolved markets: bucket by price, then compare
the average price with the realized frequency, split by **category** and
**time-to-resolution**. If 0.05 contracts resolve YES 2% of the time, selling
longshots has edge.

Published evidence on Polymarket is **mixed**:
- one large thesis finds classic favorite-longshot bias, worse at long horizons;
- a 766M-trade study finds the *reverse* bias at a one-week horizon;
- a weather-market paper shows the bias varies by category and horizon.

So this is not a known edge. It is a measurement to run on our own data. Note
that `max_signal_price = 0.60` already leans toward longshots.

### 9. Hazard models for "by date T" markets

Many markets ask "Will X happen by date T?". With a constant hazard rate λ:

```
P(by T | not yet at t) = 1 − exp(−λ·(T − t))
```

Back out the market's implied λ from the price, compare it to a base rate (past
frequency of similar events), and watch time decay. If nothing happens, a fair
price should fall along that curve. Markets that stay sticky above it (hope
premium) are short candidates. Pairs well with the `days to resolution` data we
already have.

### 10. Market making

- **Avellaneda–Stoikov:** reservation price
  `r = mid − γ·σ²·(T−t)·inventory`, plus an optimal spread from the order arrival
  rate. Adapt it to a bounded [0,1] price by working in logit space.
- **Glosten–Milgrom / adverse selection:** the spread must cover losses to
  informed traders. **Polytracker's whale detector is a toxicity signal.** Widen
  or pull quotes when a sharp wallet appears. That is a real advantage most MMs
  don't have.
- **Revenue:** spread plus maker rebates (funded by taker fees).
- **Risk:** jump risk at news and resolution, inventory stuck at 0 or 1. Needs
  always-on infrastructure and order placement, which is a bigger build than
  everything above.

### 11. Informed-flow microstructure (detector upgrades)

- **VPIN / PIN:** order-flow imbalance measures that estimate the probability of
  informed trading per market. They are a better "something is happening"
  trigger than single-trade size.
- **Kyle's λ:** price impact per $ of signed flow. High λ means thin and
  information-sensitive. Use it for slippage (§6) and for normalizing whale
  size (a $5k trade in a high-λ market matters more).
- **Hawkes processes:** self-exciting trade arrivals. Clusters of sharp-wallet
  trades raise the intensity, and the fitted branching ratio separates "herd
  following one whale" from "independent informed traders" (feeds `w` in §4).

---

## Validation: the step that decides whether any of this makes money

12. **No lookahead.** The current wallet track record uses the wallet's *full*
    position book, including positions that resolved *after* a given alert.
    Backtesting with it is contaminated. Every backtest feature must use only
    data available at `t_alert`, so wallet stats must be computed as-of.
13. **Walk-forward evaluation:** train on months 1..k, test on k+1, roll
    forward. Never shuffle across time.
14. **Multiple testing / survivorship:** scouting thousands of wallets
    guarantees some look brilliant by luck. With N wallets tested, require
    `z > Φ⁻¹(1 − 0.05/N)` (Bonferroni) or control the false discovery rate with
    Benjamini–Hochberg. Also apply the Deflated Sharpe Ratio (Bailey & López de
    Prado) to any strategy picked from many variants.
15. **Costs in the backtest:** fees from the formula above, slippage from book
    snapshots (§6), and latency (enter at the price N seconds *after* the
    alert, not at the whale's price).
16. **Paper trade first:** log hypothetical fills live for a few weeks and
    compare them with the backtest.

---

## Recommended roadmap

| # | Build | Why first | Effort |
|---|---|---|---|
| 1 | **Outcome backfill table** (alerts + prices at +h + resolution) | Every model below trains or validates on it | S |
| 2 | **Event study report** (§3) | Answers "does copying work at all, and at what latency" | S |
| 3 | **Excess-return wallet skill + shrinkage + FDR** (§1, §14) | Fixes the biggest modeling flaw (win rate) in scout/verdict | M |
| 4 | **Calibrated `q̂` model** (§2/§4) with as-of features (§12) | Turns alerts into probabilities | M |
| 5 | **Kelly + slippage sizer** (§5, §6) in `copyrules.go` | Turns `q̂` into position sizes | S |
| 6 | **Paper-trading mode** (§16) | Proof before money | M |
| 7 | Rebalancing arb scanner (§7), then combinatorial | Independent strategy; scanner is cheap, the moat is combinatorial | M→L |
| 8 | Calibration curves (§8) / hazard model (§9) | Cheap analyses on resolved-market data; may reveal structural edge | S |
| 9 | Market making with whale-aware quoting (§10) | Highest ceiling, highest build and risk | L |

Steps 1–2 decide whether the copy-trading thesis has legs. If the event study
shows no remaining drift after realistic latency, pivot effort to arbitrage (7)
or structural mispricing (8, 9) instead of further detector tuning.

---

## Sources

- Saguillo, Ghafouri, Kiffer, Suarez-Tangil — *Unravelling the Probabilistic
  Forest: Arbitrage in Prediction Markets*, AFT 2025 — https://arxiv.org/abs/2508.03474
- Algorithmic arbitrage in Polymarket NBA markets (preprint) — https://arxiv.org/html/2605.00864v1
- Polymarket fee docs — https://docs.polymarket.com/trading/fees
- Polymarket fee & rebate changes, Nov 2026 — https://docs.polymarket.com/programs/fee-and-rebate-changes-november-2026
- Polymarket maker rebates — https://docs.polymarket.com/programs/maker-rebates
- *How Efficient Are Prediction Markets? Evidence from 766 Million Polymarket Trades* — https://arxiv.org/pdf/2612.15568
- Time-varying favorite-longshot bias in Polymarket weather markets — https://arxiv.org/pdf/2610.13593
- Polymarket/Kalshi calibration (Le, 2026) — https://arxiv.org/html/2602.19520v1
- Princeton thesis on Polymarket calibration — https://theses-dissertations.princeton.edu/entities/publication/d5708372-5ea3-4252-b669-7f9cee07387c
- Classic references (not fetched): Kelly (1956); Avellaneda & Stoikov (2008);
  Glosten & Milgrom (1985); Kyle (1985); Easley, López de Prado & O'Hara (VPIN,
  2012); Bailey & López de Prado (Deflated Sharpe, 2014); Benjamini & Hochberg (1995).

_Not financial advice. Prediction-market positions can go to zero; size accordingly._
