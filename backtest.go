package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
)

// histBar is one 5-minute NIFTY candle plus the futures data the filters need.
// FutClose/FutVWAP are 0 when unknown.
type histBar struct {
	Bar
	Volume, FutClose, FutVWAP float64
}

var csvHeader = []string{"time", "open", "high", "low", "close", "volume", "fut_close", "fut_vwap"}

// loadCandlesCSV reads candles; volume, fut_close and fut_vwap columns are optional.
func loadCandlesCSV(r io.Reader) ([]histBar, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	rows, err := cr.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || len(rows[0]) < 5 || strings.ToLower(rows[0][0]) != "time" {
		return nil, errors.New("CSV must start with a header: " + strings.Join(csvHeader, ","))
	}
	var out []histBar
	for n, row := range rows[1:] {
		t, err := parseCandleTime(row[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n+2, err)
		}
		v := make([]float64, 7)
		for i := 1; i < len(row) && i <= 7; i++ {
			if s := strings.TrimSpace(row[i]); s != "" {
				if v[i-1], err = strconv.ParseFloat(s, 64); err != nil {
					return nil, fmt.Errorf("line %d column %s: %w", n+2, csvHeader[i], err)
				}
			}
		}
		if v[0] <= 0 || v[1] < v[2] {
			return nil, fmt.Errorf("line %d: bad OHLC", n+2)
		}
		b := t.Unix()
		out = append(out, histBar{Bar{b - b%span, v[0], v[1], v[2], v[3]}, v[4], v[5], v[6]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bucket < out[j].Bucket })
	return out, nil
}

func parseCandleTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, f := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(f, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

// ═══ Simulation ═════════════════════════════════════════════════

type btTrade struct {
	Setup     string    `json:"setup"`
	Side      string    `json:"side"`
	EntryTime time.Time `json:"entry_time"`
	ExitTime  time.Time `json:"exit_time"`
	Entry     float64   `json:"entry"`
	Exit      float64   `json:"exit"`
	SL        float64   `json:"sl"`
	Lots      int       `json:"lots"`
	Points    float64   `json:"points"` // NIFTY spot points, signed
	PNL       float64   `json:"pnl"`    // ₹ ≈ points × delta × qty
	ExitWhy   string    `json:"exit_reason"`
}

type btPos struct {
	btTrade
	level     float64
	t0        time.Time
	peakMove  float64 // best move so far, option points
	trailStop float64 // NaN until a trail tier is reached
	stage2    bool
	tgtOn     bool
}

// runBacktest replays candles through the live strategy code.
// Exits are simulated on candle OHLC in NIFTY spot points, converted to option
// points with optionDelta, because historical option premiums are not available.
//
// It drives the same package state as the live bot, so it is not safe to call
// concurrently; the sweep runs each parameter set in its own process instead.
func runBacktest(hist []histBar) []btTrade {
	oldClock := clock
	defer func() { clock = oldClock }()
	candles, position, botRunning = nil, nil, false
	futVolHist, futVolLive, futVolFirstBkt = map[int64]float64{}, map[int64]float64{}, 0
	for _, h := range hist {
		if h.Volume > 0 {
			futVolHist[h.Bucket] = h.Volume
		}
	}
	day = nil

	var trades []btTrade
	var pos *btPos
	var bars []Bar
	closeAt := func(px float64, at time.Time, why string) {
		dir := 1.0
		if pos.Side == "PE" {
			dir = -1
		}
		t := pos.btTrade
		t.Exit, t.ExitTime, t.ExitWhy = round2(px), at, why
		t.Points = round2(dir * (px - t.Entry))
		t.PNL = round2(t.Points * optionDelta * float64(t.Lots*lotSize))
		trades = append(trades, t)
		day.pnl += t.PNL
		if t.PNL < 0 {
			day.losses++
			day.consec++
		} else {
			day.consec = 0
		}
		pos = nil
		checkDailyLimits()
	}

	for k, h := range hist {
		end := bucketTime(h.Bucket + span)
		clock = func() time.Time { return end }
		if day == nil || day.date != todayStr() {
			if pos != nil {
				closeAt(hist[k-1].Close, bucketTime(hist[k-1].Bucket+span), "EOD")
			}
			day = newDayState()
		}
		bars = append(bars, h.Bar)
		if len(bars) > 800 {
			bars = bars[len(bars)-800:]
		}
		futLTP, futVWAP = h.FutClose, h.FutVWAP

		closes := closesOf(bars)
		f, s := maList(closes, emaFast), maList(closes, emaSlow)
		n := len(bars)
		if n < 3 || isN(f[n-1]) || isN(s[n-1]) || isN(f[n-2]) || isN(s[n-2]) {
			continue
		}
		atrs := atrList(bars)
		atrVal, adxVal = atrs[n-1], adxList(bars)[n-1]
		vrs := volRatios(bars)
		cross := crossAt(f, s, n-1)
		barEnd := tod(end)
		updateDayLevels(bars)

		if pos != nil {
			if px, why := manageSim(pos, h.Bar, f[n-1], s[n-1], cross, end); why != "" {
				closeAt(px, end, why)
			}
		}

		allow := pos == nil && !day.halted && barEnd >= firstEntry && barEnd < entryCutoff && atrVal > 0
		sig := levelSignals(bars, todayStart(bars), atrs, vrs, allow)
		if sig == nil && allow && stratOn("TREND") {
			sig = trendSignal(bars, f, s, atrs, vrs)
		}
		if sig == nil || !allow {
			continue
		}
		if p := openSim(sig, h.Close, end); p != nil {
			pos = p
			day.trades++
			if sig.key != "" {
				day.fired[sig.key] = true
				pos.level = sig.level
			} else if sig.setup == "TREND" {
				day.trendLast = sig.bucket
			}
		}
	}
	if pos != nil {
		last := hist[len(hist)-1]
		closeAt(last.Close, bucketTime(last.Bucket+span), "END OF DATA")
	}
	return trades
}

// openSim applies the live entry rules (limits, SL width, risk sizing) at the candle close.
func openSim(sig *entrySignal, spot float64, at time.Time) *btPos {
	switch {
	case day.trades >= maxTradesDay,
		maxLossesDay != 0 && day.losses >= maxLossesDay,
		consecHit(),
		day.pnl >= maxDailyProfit,
		day.pnl <= maxDailyLoss:
		return nil
	}
	slPts := sig.sl - spot
	if sig.side == "CE" {
		slPts = spot - sig.sl
	}
	if slPts <= 0 || slPts > maxSLPts() {
		return nil
	}
	lots := fixedLots
	if lots == 0 {
		lots = max(1, int(riskPerTrade/(slPts*optionDelta*lotSize)))
		if maxLots != 0 {
			lots = min(lots, maxLots)
		}
	}
	return &btPos{btTrade: btTrade{Setup: sig.setup, Side: sig.side, EntryTime: at,
		Entry: spot, SL: round2(sig.sl), Lots: lots}, level: nan, t0: at, trailStop: nan}
}

// manageSim checks one candle for an exit, in the live bot's order:
// spot SL → tiered trail → candle-close exits → time stop → EOD.
// It returns the exit price and reason, or "" to stay in.
func manageSim(p *btPos, b Bar, fast, slow float64, cross string, end time.Time) (float64, string) {
	ce := p.Side == "CE"
	dir := 1.0
	if !ce {
		dir = -1
	}
	if (ce && b.Low <= p.SL) || (!ce && b.High >= p.SL) { // SL first: the conservative assumption
		px := p.SL
		if (ce && b.Open < p.SL) || (!ce && b.Open > p.SL) {
			px = b.Open // gapped through the stop
		}
		return px, "SL"
	}

	best := b.High
	if !ce {
		best = b.Low
	}
	p.peakMove = math.Max(p.peakMove, dir*(best-p.Entry)*optionDelta)
	if p.peakMove >= stage2Trigger {
		p.stage2 = true
	}
	gap, tier := nan, ""
	switch {
	case p.peakMove >= targetPoints:
		gap, tier, p.tgtOn = targetTrail, "TARGET TRAIL", true
	case p.peakMove >= trail2Trigger:
		gap, tier = trail2Gap, "TRAIL +25"
	case p.peakMove >= beTrigger:
		gap, tier = beTrail, "TRAIL +15"
	}
	if !isN(gap) {
		if stop := p.peakMove - gap; isN(p.trailStop) || stop > p.trailStop {
			p.trailStop = stop
		}
		if dir*(b.Close-p.Entry)*optionDelta <= p.trailStop {
			return p.Entry + dir*p.trailStop/optionDelta, tier
		}
	}

	c := b.Close
	switch {
	case emaExitSetups[p.Setup] && cross != "" && cross != p.Side:
		return c, ma + " CROSS"
	case emaExitSetups[p.Setup] && exitOnCloseBeyondSlow && ((ce && c < slow) || (!ce && c > slow)):
		return c, fmt.Sprintf("CLOSE vs %s%d", ma, emaSlow)
	case levelFailExit && !isN(p.level) && ((ce && c < p.level) || (!ce && c > p.level)):
		return c, "BACK THROUGH LEVEL"
	case p.stage2 && !p.tgtOn && ((ce && c < fast) || (!ce && c > fast)):
		return c, fmt.Sprintf("%s%d TRAIL", ma, emaFast)
	case timeStopMin != 0 && !p.tgtOn && end.Sub(p.t0) >= timeStopMin*time.Minute:
		return c, "TIME STOP"
	case tod(end) >= eodExit:
		return c, "EOD"
	}
	return 0, ""
}

// ═══ Report ═════════════════════════════════════════════════════

type btStats struct {
	ADXMin       float64 `json:"adx_min"`
	VolMult      float64 `json:"vol_mult"`
	Trades       int     `json:"trades"`
	WinRate      float64 `json:"win_rate"`
	PNL          float64 `json:"pnl"`
	Points       float64 `json:"points"`
	ProfitFactor float64 `json:"profit_factor"`
	MaxDrawdown  float64 `json:"max_drawdown"`
	AvgWin       float64 `json:"avg_win"`
	AvgLoss      float64 `json:"avg_loss"`
}

func summarize(trades []btTrade) btStats {
	st := btStats{ADXMin: adxMin, VolMult: volMult, Trades: len(trades)}
	var wins, gross, loss, peak, equity float64
	for _, t := range trades {
		st.PNL += t.PNL
		st.Points += t.Points
		if t.PNL > 0 {
			wins++
			gross += t.PNL
		} else {
			loss -= t.PNL
		}
		equity += t.PNL
		peak = math.Max(peak, equity)
		st.MaxDrawdown = math.Max(st.MaxDrawdown, peak-equity)
	}
	if st.Trades > 0 {
		st.WinRate = round2(100 * wins / float64(st.Trades))
	}
	if wins > 0 {
		st.AvgWin = round2(gross / wins)
	}
	if n := float64(st.Trades) - wins; n > 0 {
		st.AvgLoss = round2(-loss / n)
	}
	if loss > 0 {
		st.ProfitFactor = round2(gross / loss)
	}
	st.PNL, st.Points, st.MaxDrawdown = round2(st.PNL), round2(st.Points), round2(st.MaxDrawdown)
	return st
}

// pfText shows ∞ when there were wins and no losses.
func pfText(st btStats) string {
	if st.AvgLoss == 0 && st.AvgWin > 0 {
		return "∞"
	}
	return fmt.Sprintf("%.2f", st.ProfitFactor)
}

func printReport(w io.Writer, trades []btTrade, showTrades bool) {
	st := summarize(trades)
	if showTrades {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ENTRY\tEXIT\tSETUP\tSIDE\tENTRY PX\tEXIT PX\tLOTS\tPOINTS\tP&L ₹\tEXIT REASON")
		for _, t := range trades {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.2f\t%.2f\t%d\t%+.1f\t%+.0f\t%s\n",
				t.EntryTime.Format("2006-01-02 15:04"), t.ExitTime.Format("15:04"), t.Setup, t.Side,
				t.Entry, t.Exit, t.Lots, t.Points, t.PNL, t.ExitWhy)
		}
		tw.Flush()
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "Trades %d | win rate %.1f%% | P&L ₹%.0f (%+.1f pts) | profit factor %s | max drawdown ₹%.0f | avg win ₹%.0f / avg loss ₹%.0f\n",
		st.Trades, st.WinRate, st.PNL, st.Points, pfText(st), st.MaxDrawdown, st.AvgWin, st.AvgLoss)

	by := map[string][]btTrade{}
	for _, t := range trades {
		by[t.Setup] = append(by[t.Setup], t)
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := summarize(by[k])
		fmt.Fprintf(w, "  %-6s trades %3d | win %5.1f%% | P&L ₹%.0f\n", k, s.Trades, s.WinRate, s.PNL)
	}
}

// ═══ Commands ═══════════════════════════════════════════════════

// applySwitches turns strategies/filters on or off from a comma list like "ORB,TREND".
func applySwitches(list string, on bool) error {
	for _, k := range strings.Split(list, ",") {
		if k = strings.TrimSpace(strings.ToUpper(k)); k == "" {
			continue
		}
		if _, ok := switchOn[k]; !ok {
			return fmt.Errorf("unknown switch %q", k)
		}
		switchOn[k] = on
	}
	return nil
}

func backtestCmd(args []string) int {
	fs := flag.NewFlagSet("backtest", flag.ContinueOnError)
	csvPath := fs.String("csv", "", "candle CSV (see `fetch`)")
	fs.Float64Var(&adxMin, "adx-min", adxMin, "ADX filter threshold")
	fs.Float64Var(&volMult, "vol-mult", volMult, "volume filter: × median volume")
	onList := fs.String("on", "", "switches to turn ON, e.g. ORB")
	offList := fs.String("off", "", "switches to turn OFF, e.g. TREND,F_VWAP")
	asJSON := fs.Bool("json", false, "print summary as JSON")
	showTrades := fs.Bool("trades", false, "list every trade")
	verbose := fs.Bool("v", false, "print the strategy log")
	sweep := fs.Bool("sweep", false, "run a parameter grid in parallel")
	adxList := fs.String("adx-list", "15,20,25,30", "sweep: ADX values")
	volList := fs.String("vol-list", "1.2,1.5,2.0", "sweep: volume multipliers")
	workers := fs.Int("workers", runtime.NumCPU(), "sweep: parallel runs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *csvPath == "" {
		fmt.Fprintln(os.Stderr, "backtest: -csv is required")
		return 2
	}
	if err := applySwitches(*onList, true); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := applySwitches(*offList, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *sweep {
		return runSweep(*csvPath, *onList, *offList, *adxList, *volList, *workers)
	}

	fh, err := os.Open(*csvPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	hist, err := loadCandlesCSV(fh)
	fh.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if !*verbose {
		logOut = io.Discard
	}
	if stratOn("F_VWAP") && !hasFutData(hist) {
		fmt.Fprintln(os.Stderr, "warning: CSV has no fut_vwap data, so the VWAP filter blocks every entry; add -off F_VWAP")
	}
	trades := runBacktest(hist)
	if *asJSON {
		json.NewEncoder(os.Stdout).Encode(summarize(trades))
		return 0
	}
	fmt.Printf("%d candles, %s → %s\n", len(hist), bucketTime(hist[0].Bucket).Format("2006-01-02"),
		bucketTime(hist[len(hist)-1].Bucket).Format("2006-01-02"))
	printReport(os.Stdout, trades, *showTrades)
	return 0
}

func hasFutData(hist []histBar) bool {
	for _, h := range hist {
		if h.FutVWAP > 0 {
			return true
		}
	}
	return false
}

func parseFloats(s string) ([]float64, error) {
	var out []float64
	for _, p := range strings.Split(s, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil, fmt.Errorf("bad number %q", p)
		}
		out = append(out, v)
	}
	return out, nil
}

// runSweep runs every (ADX, volume) pair as a child process — the strategy keeps
// package-level state, so process isolation is what makes the runs safe in parallel.
func runSweep(csvPath, onList, offList, adxs, vols string, workers int) int {
	aList, err := parseFloats(adxs)
	if err == nil {
		var vList []float64
		if vList, err = parseFloats(vols); err == nil {
			return sweepGrid(csvPath, onList, offList, aList, vList, max(1, workers))
		}
	}
	fmt.Fprintln(os.Stderr, err)
	return 2
}

func sweepGrid(csvPath, onList, offList string, aList, vList []float64, workers int) int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	type job struct{ adx, vol float64 }
	jobs := make(chan job)
	results := make(chan btStats)
	errs := make(chan error, len(aList)*len(vList))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				args := []string{"backtest", "-csv", csvPath, "-json",
					"-adx-min", fmt.Sprint(j.adx), "-vol-mult", fmt.Sprint(j.vol)}
				if onList != "" {
					args = append(args, "-on", onList)
				}
				if offList != "" {
					args = append(args, "-off", offList)
				}
				out, err := exec.CommandContext(ctx, self, args...).Output()
				var st btStats
				if err == nil {
					err = json.Unmarshal(out, &st)
				}
				if err != nil {
					errs <- fmt.Errorf("ADX %g / vol %g: %w", j.adx, j.vol, err)
					continue
				}
				results <- st
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, a := range aList {
			for _, v := range vList {
				select {
				case jobs <- job{a, v}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	go func() { wg.Wait(); close(results); close(errs) }()

	start := time.Now()
	var all []btStats
	for st := range results {
		all = append(all, st)
	}
	failed := 0
	for err := range errs {
		fmt.Fprintln(os.Stderr, "run failed:", err)
		failed++
	}
	if ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "sweep cancelled")
		return 130
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.PNL != b.PNL {
			return a.PNL > b.PNL
		}
		if a.ADXMin != b.ADXMin {
			return a.ADXMin < b.ADXMin
		}
		return a.VolMult < b.VolMult
	})

	fmt.Printf("%d runs on %d workers in %s\n\n", len(all), workers, time.Since(start).Round(time.Millisecond))
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "RANK\tADX MIN\tVOL ×\tTRADES\tWIN %\tP&L ₹\tPF\tMAX DD ₹\t")
	for i, st := range all {
		fmt.Fprintf(tw, "%d\t%g\t%g\t%d\t%.1f\t%.0f\t%s\t%.0f\t\n",
			i+1, st.ADXMin, st.VolMult, st.Trades, st.WinRate, st.PNL, pfText(st), st.MaxDrawdown)
	}
	tw.Flush()
	if failed > 0 {
		return 1
	}
	return 0
}

// fetchCmd downloads NIFTY spot candles plus front-month futures volume/VWAP into a CSV.
// Futures data only exists for the current contract's lifetime; older days get empty columns.
func fetchCmd(args []string) int {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	days := fs.Int("days", 60, "calendar days of history")
	outPath := fs.String("out", "nifty_5m.csv", "output CSV")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := loadCredentials(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := login(); err != nil {
		fmt.Fprintln(os.Stderr, "login failed:", err)
		return 1
	}
	if err := loadInstruments(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	now := time.Now()
	from := now.AddDate(0, 0, -*days)
	fetch := func(exch, token string) ([][]any, error) {
		var all [][]any
		for s := from; s.Before(now); s = s.AddDate(0, 0, 30) { // API caps 5-minute history per request
			e := s.AddDate(0, 0, 29)
			e = time.Date(e.Year(), e.Month(), e.Day(), 15, 30, 0, 0, time.Local)
			if e.After(now) {
				e = now
			}
			waitHistGap()
			histLastCall = nowSec()
			rows, err := getCandleRange(exch, token, s, e)
			if err != nil {
				return nil, fmt.Errorf("%s %s→%s: %w", exch, s.Format("2006-01-02"), e.Format("2006-01-02"), err)
			}
			all = append(all, rows...)
		}
		return all, nil
	}
	spot, err := fetch("NSE", spotToken)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fut := map[int64][]any{}
	if futToken != "" {
		rows, err := fetch("NFO", futToken)
		if err != nil {
			fmt.Fprintln(os.Stderr, "futures:", err, "— continuing without volume/VWAP")
		}
		for _, r := range rows {
			if b, ok := rowBucket(r); ok && len(r) >= 6 {
				fut[b] = r
			}
		}
	}

	type rec struct {
		b    int64
		cols []string
	}
	var recs []rec
	seen := map[int64]bool{}
	for _, r := range spot {
		b, ok := rowBucket(r)
		if !ok || seen[b] {
			continue
		}
		seen[b] = true
		recs = append(recs, rec{b, []string{bucketTime(b).Format("2006-01-02 15:04"),
			fmt.Sprint(num(r[1])), fmt.Sprint(num(r[2])), fmt.Sprint(num(r[3])), fmt.Sprint(num(r[4])), "", "", ""}})
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].b < recs[j].b })

	var pv, vol float64 // intraday futures VWAP, reset each day
	curDay := ""
	for _, r := range recs {
		if d := bucketDate(r.b); d != curDay {
			curDay, pv, vol = d, 0, 0
		}
		f, ok := fut[r.b]
		if !ok {
			continue
		}
		h, l, c, v := num(f[2]), num(f[3]), num(f[4]), num(f[5])
		pv += (h + l + c) / 3 * v
		vol += v
		r.cols[5], r.cols[6] = fmt.Sprint(v), fmt.Sprint(c)
		if vol > 0 {
			r.cols[7] = strconv.FormatFloat(pv/vol, 'f', 2, 64)
		}
	}

	fh, err := os.Create(*outPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	w := csv.NewWriter(fh)
	w.Write(csvHeader)
	for _, r := range recs {
		w.Write(r.cols)
	}
	w.Flush()
	if err := errors.Join(w.Error(), fh.Close()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("wrote %d candles to %s (%d with futures data)\n", len(recs), *outPath, len(fut))
	return 0
}
