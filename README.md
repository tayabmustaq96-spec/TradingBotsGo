# TradingBotsGoV1

[![CI](https://github.com/tayabmustaq96-spec/TradingBotsGo/actions/workflows/ci.yml/badge.svg)](https://github.com/tayabmustaq96-spec/TradingBotsGo/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.27-00ADD8?logo=go)

An intraday NIFTY options trading bot written in Go, with a backtester that replays
history through the **same strategy code** the live bot runs.

- Connects to Angel One SmartAPI over REST and its binary WebSocket feed
- Trades three setups on the 5-minute close: opening-range breakout, support/resistance
  break → retest → confirm, and a VWAP + EMA 9/21 pullback
- Manages risk with structure stop losses, a tiered trailing stop, a time stop, a per-trade
  ₹ backstop and daily loss / consecutive-loss limits
- Ships a PIN-locked web dashboard with **admin** and **view-only** roles
- Backtests and runs parameter sweeps in parallel

> ⚠️ This trades real money when switched to LIVE. It starts in PAPER mode. Nothing here is
> investment advice.

## Architecture

```mermaid
flowchart LR
    WS[SmartAPI WebSocket<br/>spot · futures · option ticks] -->|binary frames| FEED[parseTick / onData]
    FEED --> STATE[(market state<br/>candles · VWAP · volume)]
    LOOP[strategy loop<br/>every 0.5 s] --> STATE
    LOOP --> SIG[signals<br/>levelScan · trendSignal]
    SIG --> RISK[entry rules<br/>sizing · limits]
    RISK --> BROKER{{Broker interface}}
    BROKER --> ANGEL[Angel One REST<br/>orders · order book · LTP]
    BROKER -.tests.-> FAKE[fake broker]
    LOOP --> MGMT[trade management<br/>SL · trail · time stop · EOD]
    MGMT --> BROKER
    HTTP[dashboard<br/>PIN + roles] --> STATE
    BT[backtest] -->|replays CSV via clock| SIG
```

| File | Responsibility |
|---|---|
| `main.go` | config, shared state, startup, graceful shutdown |
| `broker.go` | SmartAPI REST client, `Broker` interface, TOTP login, history, WebSocket feed + watchdog |
| `strategy.go` | indicators (EMA/TEMA, ATR, ADX), the three strategies, filters, entry/exit, trade management |
| `web.go` | dashboard HTTP API, PIN sessions, admin/viewer roles |
| `backtest.go` | CSV loader, simulator, report, parallel sweep, `fetch` command |
| `rag.go` | news / filings ingest, chunking, Voyage embeddings, retrieval, Claude answers with citations |

### Design choices

- **One package, split by responsibility.** About 4,000 lines (tests included) with a single binary does not
  need `controller/service/repository` packages. Files play those roles instead.
- **Interfaces only where they earn their keep.** `Broker` exists so order handling, including
  partial fills and rejected exits, can be tested against a fake exchange. `clock` is a
  swappable `func() time.Time`, so the backtester can replay history through unchanged code.
- **One mutex for trading state.** Ticks, the strategy loop and HTTP handlers all lock `mu`.
  That is simpler to reason about than fine-grained locks, and the tests run under `-race`.
- **Process isolation for sweeps.** The strategy keeps package-level state like the live bot,
  so a sweep runs each parameter set as a child process, with a goroutine worker pool and
  `context` cancellation driving them.
- **Fail safe.** A sell that can't be confirmed halts new entries instead of retrying blindly.
  Crash restarts back off. Shutdown on `SIGTERM` warns about any open position.

## Getting started

Requires Go 1.27+.

```bash
cp .env.example .env    # fill in the 6 values
go run .                # dashboard on http://localhost:50000
```

`.env`:

| Variable | Meaning |
|---|---|
| `ADMIN_PIN` | 4-digit PIN with full control (start/stop, paper ↔ live, strategy switches) |
| `VIEWER_PIN` | 4-digit PIN that sees everything but can't change anything |
| `ANGEL_API_KEY`, `ANGEL_CLIENT_ID`, `ANGEL_MPIN`, `ANGEL_TOTP_SECRET` | SmartAPI credentials |

Real environment variables override `.env`.

## Backtesting

```bash
go build -o niftyalgo .

# 1. download history (needs the .env credentials; futures volume/VWAP exists only for the
#    current contract's lifetime)
./niftyalgo fetch -days 60 -out nifty_5m.csv

# 2. one run, listing every trade
./niftyalgo backtest -csv nifty_5m.csv -trades

# 3. grid search, run in parallel
./niftyalgo backtest -csv nifty_5m.csv -sweep -adx-list 15,20,25,30 -vol-list 1.2,1.5,2.0
```

Output from the synthetic breakout scenario in the tests (a 3.5× volume threshold filters out
its 3× breakout candle):

```text
4 runs on 4 workers in 31ms

  RANK  ADX MIN  VOL ×  TRADES  WIN %  P&L ₹    PF  MAX DD ₹
     1       15    1.5       1  100.0  14625     ∞         0
     2       25    1.5       1  100.0  14625     ∞         0
     3       15    3.5       0    0.0      0  0.00         0
     4       25    3.5       0    0.0      0  0.00         0
```

Other flags: `-on ORB`, `-off TREND,F_VWAP`, `-adx-min`, `-vol-mult`, `-json`, `-v` (strategy
log). CSV columns: `time,open,high,low,close[,volume,fut_close,fut_vwap]`.

**Assumptions.** Entries fill at the signal candle's close. Exits are simulated on candle OHLC
in NIFTY spot points and converted to option points with a fixed delta (0.5), because past
option premiums aren't available. When a candle touches both the stop and a new high, the stop
is assumed to hit first. Treat results as a way to compare settings, not as expected profit.

## News & research RAG

Ask questions over market news and your own filings or research reports, answered by Claude
with citations. This is read-only: it never places orders or changes strategy settings.

```bash
# put PDFs-converted-to-text, filings, broker notes etc. in rag_docs/ (.txt / .md)
./niftyalgo rag ingest                       # RSS feeds + rag_docs/ → chunk → embed → rag_index.json
./niftyalgo rag ask "What did the RBI say about inflation this week?"
```

The dashboard exposes the same thing as `POST /ask` with `{"q": "..."}` (admin and viewer).

- **Chunking:** ~800-char word-boundary chunks with ~100-char overlap; each chunk is keyed by
  a hash of its source + text, so re-running ingest only embeds new chunks.
- **Embeddings:** Voyage AI (`VOYAGE_MODEL`, default `voyage-3.5`), `document` vs `query` input types.
- **Retrieval:** cosine similarity over the in-memory index, top 6 chunks.
- **Answering:** `claude-opus-5-5` with the chunks passed as `search_result` blocks, so answers
  cite their sources. Server-side refusal fallback is enabled.

Needs `VOYAGE_API_KEY` and `ANTHROPIC_API_KEY` in `.env`; `RAG_FEEDS` overrides the default feeds.

## Tests

```bash
go test -race ./...
```

| Covered | How |
|---|---|
| TOTP, binary tick parsing, EMA/ATR, stop-loss selection | unit tests with known vectors |
| Break → retest → confirm state machine, volume filter | hand-built candle sequences |
| Live entry sizing, fills, failed exit → halt | fake `Broker` |
| PIN roles (viewer can't toggle mode or strategies) | `httptest` server with a cookie jar |
| Backtester end to end, gap-through-stop fills, stats | synthetic market scenario |

CI runs gofmt, vet, the race-enabled tests and a Docker build on every push.

## Deployment

**pm2** on a VPS:

```bash
go build -o niftyalgo .
pm2 start ./niftyalgo --name nifty-bot --cwd "$PWD" --exp-backoff-restart-delay 5000 --time
pm2 save && pm2 startup
```

**Docker:**

```bash
docker build -t niftyalgo .
docker run -d --name nifty-bot --env-file .env -p 50000:50000 --restart unless-stopped niftyalgo
```

Angel One only accepts API orders from a static IP registered on your SmartAPI app. Restrict
the dashboard port to your own IP, because the PIN travels over plain HTTP.
