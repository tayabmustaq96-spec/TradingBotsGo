// NIFTY VWAP-EMA TREND + ORB RETEST + S/R RETEST BOT v2.0
//
// STRATEGIES (each has an ON/OFF slide switch on the dashboard), all evaluated on the
// 5-minute candle close of NIFTY spot:
//  1. TREND – VWAP + EMA 9/21 pullback → bullish/bearish confirmation candle.
//  2. ORB   – 9:15–9:30 range; strong-volume close outside → retest → confirm.
//  3. S/R   – same break → retest → confirm engine on prev-day high/low and intraday swings.
//
// FILTERS: ADX, VWAP (NIFTY futures ATP), volume (futures), time, consecutive losses.
//
// WARNING: trades real capital via a live broker API. Run PAPER mode first.
// Nothing here is investment advice.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // embed tz database so Asia/Kolkata works on any server
)

const (
	pinMaxTries    = 5
	pinLockoutSec  = 300
	idleTimeoutSec = 300
)

var (
	adminPIN   string // full control: start/stop, paper ↔ live, strategy switches, …
	viewerPIN  string // sees everything, can change nothing
	apiKey     string
	clientID   string
	mpin       string
	totpSecret string
)

// loadDotEnv reads KEY=VALUE lines from path into the environment.
// Variables already set in the real environment win. A missing file is fine.
func loadDotEnv(path string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	return nil
}

func loadCredentials() error {
	if err := loadDotEnv(".env"); err != nil {
		return fmt.Errorf("reading .env: %w", err)
	}
	var missing []string
	get := func(name string) string {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	adminPIN = get("ADMIN_PIN")
	viewerPIN = get("VIEWER_PIN")
	apiKey = get("ANGEL_API_KEY")
	clientID = get("ANGEL_CLIENT_ID")
	mpin = get("ANGEL_MPIN")
	totpSecret = get("ANGEL_TOTP_SECRET")
	if len(missing) > 0 {
		return fmt.Errorf("set these environment variables: %s", strings.Join(missing, ", "))
	}
	return nil
}

const (
	candleMinutes = 5     // 1, 3, 5, 10 or 15
	maType        = "EMA" // "EMA" or "TEMA"
	ma            = maType
	emaFast       = 9
	emaSlow       = 21
	atrPeriod     = 14
	adxPeriod     = 14
	otmLevels     = 0 // -1 = 1 strike ITM, 0 = ATM, 1 = 1 strike OTM
	strikeStep    = 50

	// Entry button (manual)
	minEMAGap            = 5.0
	gapATRMult           = 0.0
	crossSLATR           = 1.0
	manualEntryNeedsVWAP = true

	// Filters
	adxForBreakouts = false
	volLookback     = 10
	volForTrend     = false

	// 1. TREND
	trendLookback      = 3
	trendTouchATR      = 0.15
	trendNeedSlowSlope = true
	trendSLBufATR      = 0.2

	// 2 + 3. Break → retest → confirm
	brkMinCloseATR        = 0.1
	retestTolATR          = 0.2
	retestMaxBars         = 6
	confirmMaxBars        = 3
	confirmOnRetestCandle = true
	maxChaseATR           = 1.0
	levelSLBufATR         = 0.15
	levelFailExit         = true

	// S/R levels
	srPivotK    = 3
	srMaxLevels = 3
	srMergeATR  = 0.3

	// Stop loss (NIFTY spot points)
	maxSLPoints = 20.0
	maxSLATR    = 1.5
	minSLATR    = 0.8

	// Target / trade management
	pointsBasis           = "OPTION" // "OPTION" or "SPOT"
	beTrigger             = 12.0
	beTrail               = 4.0
	trail2Trigger         = 25.0
	trail2Gap             = 3.0
	stage2Trigger         = 22.0
	targetPoints          = 30.0
	targetTrail           = 2.0
	timeStopMin           = 45
	exitOnCloseBeyondSlow = true
	autoStart             = true

	// Sizing / risk
	lotSize          = 65
	capital          = 60000.0
	capitalUse       = 0.95
	fixedLots        = 0 // 0 = off (risk sizing); e.g. 3 → always trade 3 lots
	riskPerTrade     = 3000.0
	maxLots          = 0
	optionDelta      = 0.5
	maxTradesDay     = 8
	maxLossesDay     = 3
	maxDailyLoss     = -12000.0
	backstopMult     = 1.75
	maxTradeLoss     = -6000.0
	maxLossExit      = -12000.0
	maxDailyProfit   = 400000.0
	profitExitTarget = maxDailyProfit

	// Feed health
	ltpMaxAgeSec   = 5.0
	spotStaleSec   = 10.0
	wsReconnectSec = 30.0

	histDays       = 5
	span           = candleMinutes * 60
	qtyFreezeLimit = (1800 / lotSize) * lotSize
	histMinGapSec  = 2.0
	settingsFile   = "bot_v2_settings.json" // in the working directory
)

var emaExitSetups = map[string]bool{"TREND": true, "MANUAL": true}

// Times of day, in seconds since midnight (IST).
func hm(h, m int) int { return h*3600 + m*60 }

var (
	firstEntry   = hm(9, 35)
	orStart      = hm(9, 15)
	orEnd        = hm(9, 30)
	orbLastEntry = hm(11, 30)
	marketOpen   = hm(9, 15)
	marketClose  = hm(15, 30)
	entryCutoff  = hm(15, 10)
	eodExit      = hm(15, 15)
)

var intervalMap = map[int]string{1: "ONE_MINUTE", 3: "THREE_MINUTE", 5: "FIVE_MINUTE",
	10: "TEN_MINUTE", 15: "FIFTEEN_MINUTE"}

var (
	adxMin          = 20.0
	volMult         = 1.5
	maxConsecLosses = 2.0
	paperMode       = true // keep true until 2–3 weeks of paper results
	expiryOverride  = ""   // "2006-01-02" when overridden, "" = auto
)

type switchDef struct {
	key, label, group string
	def               bool
}

// Strategy order = priority on the same candle.
var switchDefs = []switchDef{
	{"ORB", "ORB break → retest", "strategy", false},
	{"SR_PDHL", "S/R: prev-day high/low retest", "strategy", true},
	{"SR_INTRADAY", "S/R: intraday swing retest", "strategy", true},
	{"TREND", "VWAP + EMA 9/21 pullback", "strategy", true},
	{"F_ADX", "ADX filter", "filter", true},
	{"F_VWAP", "VWAP filter", "filter", true},
	{"F_VOLUME", "Volume filter (breakouts)", "filter", true},
	{"F_CONSEC", "Stop after consecutive losses", "filter", true},
}

type paramDef struct {
	key, label   string
	lo, hi, step float64
	ptr          *float64
}

var paramDefs = []paramDef{
	{"ADX_MIN", "ADX min", 5, 50, 1, &adxMin},
	{"VOL_MULT", "Volume × median", 1.0, 5.0, 0.1, &volMult},
	{"MAX_CONSEC_LOSSES", "Consecutive losses → stop", 1, 10, 1, &maxConsecLosses},
}

var (
	switchOn    = map[string]bool{}
	switchLabel = map[string]string{}
)

func init() {
	for _, s := range switchDefs {
		switchOn[s.key] = s.def
		switchLabel[s.key] = s.label
	}
}

func stratOn(k string) bool { return switchOn[k] }

func loadSettings() {
	b, err := os.ReadFile(settingsFile)
	if os.IsNotExist(err) {
		return
	}
	var js struct {
		Switches map[string]bool `json:"switches"`
		Params   map[string]any  `json:"params"`
	}
	if err == nil {
		err = json.Unmarshal(b, &js)
	}
	if err != nil {
		fmt.Printf("⚠️ Could not read %s: %v — using defaults\n", settingsFile, err)
		return
	}
	for k, v := range js.Switches {
		if _, ok := switchOn[k]; ok {
			switchOn[k] = v
		}
	}
	for _, p := range paramDefs {
		if v, ok := js.Params[p.key].(float64); ok && v >= p.lo && v <= p.hi {
			*p.ptr = v
		}
	}
}

func saveSettings() {
	params := map[string]float64{}
	for _, p := range paramDefs {
		params[p.key] = *p.ptr
	}
	b, _ := json.Marshal(map[string]any{"switches": switchOn, "params": params})
	if err := os.WriteFile(settingsFile, b, 0o644); err != nil {
		fmt.Printf("⚠️ Could not save %s: %v\n", settingsFile, err)
	}
}

type Bar struct {
	Bucket                 int64
	Open, High, Low, Close float64
}

type optKey struct {
	exp    string
	strike int
	typ    string
}
type inst struct{ symbol, token string }

type Trade struct {
	Symbol string  `json:"symbol"`
	Side   string  `json:"side"`
	Entry  float64 `json:"entry"`
	Exit   float64 `json:"exit"`
	Qty    int     `json:"qty"`
	PNL    float64 `json:"pnl"`
	Type   string  `json:"type"`
	In     string  `json:"in"`
	Out    string  `json:"out"`
}

type Position struct {
	PlannedLoss, Backstop float64
	Side, Symbol, Token   string
	Entry                 float64
	Qty                   int
	Reason, Setup, Time   string
	T0                    float64
	EntrySpot, SLSpot     float64
	SLPts                 float64
	Peak, PeakMove        float64
	BEOn, Stage2, TgtOn   bool
	TgtLogged             float64 // NaN = none
	TrailGap, TrailStop   float64 // NaN = none
	ExitFailed            bool
	Level                 float64 // NaN = none
}

type stageKey struct {
	stage, side string
	bi, ri      int
	note        string
}

type levelView struct {
	Name  string  `json:"name"`
	Level float64 `json:"level"`
	Stage string  `json:"stage"`
}

type Day struct {
	date                    string
	orHigh, orLow, pdh, pdl float64 // NaN = none
	orReady                 bool
	lvlStage                map[string]stageKey
	levelsView              []levelView
	fired                   map[string]bool
	trendLast               int64
	atrWarned               bool
	lastEvalBucket          int64
	trades, losses, consec  int
	pnl                     float64
	halted, autoStarted     bool
	phase                   string
}

var nan = math.NaN()

func newDayState() *Day {
	return &Day{date: todayStr(), orHigh: nan, orLow: nan, pdh: nan, pdl: nan,
		lvlStage: map[string]stageKey{}, levelsView: []levelView{}, fired: map[string]bool{},
		phase: fmt.Sprintf("Building opening range (%s–%s)", fmtHM(orStart), fmtHM(orEnd))}
}

var (
	mu           sync.Mutex
	tradeHistory = []Trade{}
	botRunning   bool
	candles      []Bar
	niftySpot    float64 // 0 = unknown
	futLTP       float64
	futVWAP      float64
	vwapCalc     struct {
		hasLast bool
		lastVol float64
		pv, v   float64
	}
	optLTP         = map[string]float64{}
	lastTick       = map[string]float64{} // token → unix seconds of last tick / REST quote
	futVolHist     = map[int64]float64{}
	futVolLive     = map[int64]float64{}
	futVolHasLast  bool
	futVolLast     float64
	futVolFirstBkt int64
	volRatioVal    = nan
	spotToken      string
	futToken       string
	futSymbol      string
	optionMap      = map[optKey]inst{}
	activeExpiry   string
	emaFastVal     = nan
	emaSlowVal     = nan
	atrVal         = nan
	adxVal         = nan
	relation       string
	lastCross      string
	position       *Position
	manualExitReq  bool
	manualEntryReq bool
	resetReq       bool
	histLastCall   float64
	histLastOK     float64
	futHistLastOK  float64
	day            *Day
)

var (
	logMu  sync.Mutex
	logs   []string
	logOut io.Writer = os.Stdout
)

// clock is swapped by the backtester to replay history; live it is the wall clock.
var clock = time.Now

func logf(format string, a ...any) {
	msg := clock().Format("15:04:05") + "  " + fmt.Sprintf(format, a...)
	fmt.Fprintln(logOut, msg)
	logMu.Lock()
	logs = append(logs, msg)
	if len(logs) > 500 {
		logs = logs[1:]
	}
	logMu.Unlock()
}

func nowSec() float64     { return float64(clock().UnixNano()) / 1e9 }
func todayStr() string    { return clock().Format("2006-01-02") }
func tod(t time.Time) int { return t.Hour()*3600 + t.Minute()*60 + t.Second() }
func fmtHM(s int) string  { return fmt.Sprintf("%02d:%02d", s/3600, s/60%60) }
func isN(x float64) bool  { return math.IsNaN(x) }
func or0(x float64) float64 {
	if isN(x) {
		return 0
	}
	return x
}
func round2(x float64) float64 { return math.Round(x*100) / 100 }
func weekday(t time.Time) bool { return t.Weekday() >= time.Monday && t.Weekday() <= time.Friday }

// opt turns NaN / 0-meaning-unknown into JSON null.
func opt(x float64) any {
	if isN(x) {
		return nil
	}
	return x
}
func optPx(x float64) any {
	if x == 0 {
		return nil
	}
	return x
}

func fmtExp(d string) string {
	t, err := time.Parse("2006-01-02", d)
	if err != nil {
		return "--"
	}
	return strings.ToUpper(t.Format("02Jan06"))
}

func onOff(b bool) string {
	if b {
		return "ON"
	}
	return "OFF"
}

func main() {
	loc, err := time.LoadLocation("Asia/Kolkata") // cloud servers often run in UTC
	if err != nil {
		log.Fatal(err)
	}
	time.Local = loc

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "backtest":
			os.Exit(backtestCmd(os.Args[2:]))
		case "fetch":
			os.Exit(fetchCmd(os.Args[2:]))
		case "rag":
			os.Exit(ragCmd(os.Args[2:]))
		}
	}

	if err := loadCredentials(); err != nil {
		log.Fatal(err)
	}
	for _, p := range []string{adminPIN, viewerPIN} {
		if len(p) != 4 || strings.Trim(p, "0123456789") != "" {
			log.Fatal("ADMIN_PIN and VIEWER_PIN must be exactly 4 digits")
		}
	}
	if adminPIN == viewerPIN {
		log.Fatal("ADMIN_PIN and VIEWER_PIN must be different")
	}
	loadSettings()
	if err := loadIndex(); err != nil {
		logf("⚠️ RAG index unreadable, /ask disabled until fixed: %v", err)
	}
	day = newDayState()

	if err := login(); err != nil {
		log.Fatalf("Login failed: %v", err)
	}
	logf("✅ Logged In")
	mode := "💰 LIVE — real orders"
	if paperMode {
		mode = "📋 PAPER — no real orders"
	}
	logf("Mode: %s", mode)
	logf("📐 NIFTY v2 | %s%d/%d + VWAP | candle=%dm | OTM=%d | capital ₹%.0f",
		ma, emaFast, emaSlow, candleMinutes, otmLevels, capital)
	var sw []string
	for _, s := range switchDefs {
		sw = append(sw, s.label+" "+onOff(switchOn[s.key]))
	}
	logf("🧭 Switches: %s", strings.Join(sw, ", "))
	brk := ""
	if adxForBreakouts {
		brk = " + breakouts"
	}
	logf("🧪 Filters: ADX ≥ %g (trend%s) | volume ≥ %g× median of %d | no entries before %s | stop after %g losses in a row",
		adxMin, brk, volMult, volLookback, fmtHM(firstEntry), maxConsecLosses)
	logf("✂️ SL: chart structure on NIFTY spot, min %v×ATR, max = max(%g pts, %v×ATR) (wider → skip) | risk ₹%g per trade | ₹ backstop = %v× planned SL loss",
		minSLATR, maxSLPoints, maxSLATR, riskPerTrade, backstopMult)
	basis := "option premium"
	if pointsBasis != "OPTION" {
		basis = "NIFTY spot"
	}
	logf("🎯 Trail: +%g → LTP−%g | +%g → LTP−%g | +%g → LTP−%g | time stop %dm | points = %s",
		beTrigger, beTrail, trail2Trigger, trail2Gap, targetPoints, targetTrail, timeStopMin, basis)
	logf("🛡 Max trades %d | max losses %d | day loss stop ₹%.0f | day loss exit ₹%.0f",
		maxTradesDay, maxLossesDay, maxDailyLoss, maxLossExit)

	mu.Lock()
	if err := loadInstruments(); err != nil {
		mu.Unlock()
		log.Fatalf("Loading instruments failed: %v", err)
	}
	seedHistory(false)
	seedFutVolume(false)
	mu.Unlock()

	startWS()
	go wsWatchdog()
	go strategyLoop()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: ":50000", Handler: newServer(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	mu.Lock()
	if position != nil {
		logf("⚠️ Shutting down with an OPEN position %s qty %d — manage it at the broker", position.Symbol, position.Qty)
	}
	mu.Unlock()
	logf("👋 Shutting down")
	closeWS()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
}
